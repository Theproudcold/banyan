package worker

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"banyan/internal/agent"
	"banyan/internal/gitsync"
	"banyan/internal/logclean"
	"banyan/internal/procutil"
	"banyan/internal/protocol"
)

const maxInlineDiffBytes = 2 << 20

func (worker *Worker) execute(ctx context.Context, request protocol.JobRequest) (result protocol.JobResult) {
	start := time.Now()
	maxOutputBytes := worker.runtimeConfig().cfg.MaxOutputBytes
	result = protocol.JobResult{JobID: request.JobID, Status: protocol.Failed, ExitCode: -1}
	defer func() {
		result.NormalizeOutcome()
		if result.Status != protocol.Failed {
			result.FailureKind = ""
		} else if result.FailureKind == "" {
			if result.ExitCode > 0 {
				result.FailureKind = protocol.FailureExitCode
			} else {
				result.FailureKind = protocol.FailureExecError
			}
		}
		result.DurationMS = time.Since(start).Milliseconds()
		result.Summary = logclean.Limit(strings.ToValidUTF8(result.Summary, ""), maxOutputBytes)
		if result.Plugin != nil {
			return
		}
		result.ReturnedBytes = uint64(len(result.Summary))
		for _, line := range result.ErrorHighlights {
			result.ReturnedBytes += uint64(len(line))
		}
		result.SavedBytes = result.RawBytes - min(result.RawBytes, result.ReturnedBytes)
	}()
	if ctx.Err() != nil {
		result.Status, result.Summary = protocol.Cancelled, "job cancelled before execution"
		return result
	}
	if request.GUIExclusive && request.Kind != protocol.PluginJob {
		release, err := worker.lockGUI(ctx)
		if err != nil {
			result.Summary = err.Error()
			if ctx.Err() != nil {
				result.Status = protocol.Cancelled
			}
			return result
		}
		defer release()
	}
	var err error
	switch request.Kind {
	case protocol.SyncRepoJob:
		err = worker.syncRepo(ctx, request, &result)
	case protocol.PluginJob:
		err = worker.callPlugin(ctx, request, &result)
	case protocol.TransferFilesJob:
		err = worker.transferFiles(ctx, request, &result)
	default:
		err = worker.runLogged(ctx, request, &result)
	}
	switch {
	case ctx.Err() != nil:
		result.Status = protocol.Cancelled
	case err == nil:
		result.Status = protocol.Succeeded
	}
	var timeout *jobTimeoutError
	switch {
	case errors.As(err, &timeout) || errors.Is(err, context.DeadlineExceeded):
		result.FailureReason = "timeout"
		result.FailureKind = protocol.FailureTimeout
	case errors.Is(err, exec.ErrWaitDelay):
		result.FailureReason = "dangling_stdio"
		result.RecoveryHint = "子进程仍占用标准输出/错误句柄导致退出清理；若需启动常驻后台服务，请使用 async:true + workload:\"service\"（配合 health_port），或彻底重定向并脱离父进程组"
	}
	if err != nil && result.Summary == "" {
		result.Summary = err.Error()
	}
	return result
}

func (worker *Worker) checkGUI(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	worker.mu.Lock()
	paused := worker.paused
	protected := worker.info.Role == protocol.Workstation || worker.info.Labels["gui"] == "protected"
	worker.mu.Unlock()
	if paused {
		return errors.New("worker is paused")
	}
	if protected {
		return errors.New("GUI jobs are blocked by workstation desktop protection")
	}
	desktop := worker.collect()
	if desktop.InteractiveDesktopOK {
		return nil
	}
	if desktop.DesktopWarning != "" {
		return fmt.Errorf("no interactive desktop: %s", desktop.DesktopWarning)
	}
	return errors.New("no interactive desktop")
}

func (worker *Worker) lockGUI(ctx context.Context) (func(), error) {
	if err := worker.checkGUI(ctx); err != nil {
		return nil, err
	}
	if !worker.GUIExclusive.TryLock() {
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-ticker.C:
			}
			if worker.GUIExclusive.TryLock() {
				break
			}
		}
		if err := worker.checkGUI(ctx); err != nil {
			worker.GUIExclusive.Unlock()
			return nil, err
		}
	}
	worker.mu.Lock()
	paused := worker.paused
	if !paused && ctx.Err() == nil {
		worker.guiRunning = true
		worker.mu.Unlock()
		return func() {
			worker.mu.Lock()
			worker.guiRunning = false
			worker.mu.Unlock()
			worker.GUIExclusive.Unlock()
		}, nil
	}
	worker.mu.Unlock()
	worker.GUIExclusive.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, errors.New("worker is paused")
}

func (worker *Worker) callPlugin(ctx context.Context, request protocol.JobRequest, result *protocol.JobResult) error {
	if request.GUIExclusive {
		if err := worker.checkGUI(ctx); err != nil {
			return err
		}
	}
	var input protocol.PluginCallRequest
	if err := json.Unmarshal(request.Payload, &input); err != nil {
		return err
	}
	output, err := worker.plugins.Call(ctx, input, request.JobID, request.GUIExclusive)
	if err != nil {
		return err
	}
	result.Plugin = &output.Output
	result.Summary, result.ErrorHighlights, result.ArtifactID = output.Summary, output.ErrorHighlights, output.ArtifactID
	result.RawBytes, result.ReturnedBytes, result.SavedBytes = output.RawBytes, output.ReturnedBytes, output.SavedBytes
	if output.Output.IsError {
		result.ExitCode = 1
		return errors.New("plugin reported a tool error")
	}
	result.ExitCode = 0
	return nil
}

func (worker *Worker) syncRepo(ctx context.Context, request protocol.JobRequest, result *protocol.JobResult) error {
	var input protocol.SyncRequest
	if err := json.Unmarshal(request.Payload, &input); err != nil {
		return err
	}
	workspace, err := worker.runtimeConfig().workspaces.Acquire(ctx, input.Snapshot, gitsync.TestOverlay, request.JobID)
	if err != nil {
		return err
	}
	defer workspace.Release()
	result.Sync = syncResult(workspace, input.Snapshot)
	result.ExitCode = 0
	result.Summary = "Synced " + input.Snapshot.RepoID + " at " + input.Snapshot.HEAD
	if workspace.Unchanged {
		result.Summary = "Workspace already matches " + input.Snapshot.RepoID + " at " + input.Snapshot.HEAD
	}
	return nil
}

func syncResult(workspace *gitsync.Workspace, snapshot *protocol.SyncPayload) *protocol.SyncResponse {
	return &protocol.SyncResponse{
		RepoID: snapshot.RepoID, HEAD: snapshot.HEAD, Branch: workspace.Branch,
		SourceBranch: snapshot.Branch, SnapshotHash: snapshot.SnapshotHash,
		HasHEAD: true, Unchanged: workspace.Unchanged, Warnings: snapshot.Warnings,
	}
}

func (worker *Worker) runLogged(ctx context.Context, request protocol.JobRequest, result *protocol.JobResult) error {
	cfg := worker.runtimeConfig().cfg
	if request.Kind == protocol.Command && (request.TimeoutSec < 0 || request.TimeoutSec > 86400) {
		return errors.New("timeout_sec must be between 0 and 86400")
	}
	file, err := worker.artifacts.CreateText(request.JobID)
	if err != nil {
		return err
	}
	result.ArtifactID = request.JobID
	commandName := request.Kind
	if request.Kind == protocol.Command {
		if request.Shell != "" {
			commandName = shellCommandLabel(request.Shell, request.Command)
		} else {
			commandName = filepath.Base(request.Command) + " " + strings.Join(request.Args, " ")
		}
	}
	fileLimit := int64(64 << 20)
	if cfg.ArtifactMaxBytes > 0 && cfg.ArtifactMaxBytes < fileLimit {
		fileLimit = cfg.ArtifactMaxBytes
	}
	output := &jobOutput{
		file: file, fileLimit: fileLimit, jobID: request.JobID, offerLog: worker.offerLog,
		commandName: commandName,
		cleaner:     logclean.NewStreamCleaner(commandName, cfg.MaxOutputBytes),
	}
	stopStreaming := output.startStreaming()
	switch request.Kind {
	case protocol.Command:
		runCtx, cancel := withJobTimeout(ctx, request.TimeoutSec, "command")
		result.ExitCode, err = worker.runCommand(runCtx, protocol.PipelineStep{
			Command: request.Command, Args: request.Args, Dir: request.Dir, Env: request.Env,
			Shell: request.Shell, Stdin: request.Stdin,
		}, cfg.WorkspaceRoot, false, output)
		if runCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			err = context.Cause(runCtx)
		}
		cancel()
	case protocol.Pipeline:
		err = worker.runPipeline(ctx, request, output, result)
	case protocol.RemoteCodex:
		err = worker.runCodex(ctx, request, output, result)
	case protocol.RemoteAgent:
		err = worker.runAgent(ctx, request, output, result)
	default:
		err = fmt.Errorf("unsupported job kind %q", request.Kind)
	}
	var timeoutErr *jobTimeoutError
	timedOut := errors.As(err, &timeoutErr)
	if timedOut || errors.Is(err, context.DeadlineExceeded) {
		result.ExitCode = -1
		result.FailureKind = protocol.FailureTimeout
	}
	if err != nil && (request.Kind != protocol.Command || result.ExitCode <= 0 || timedOut) {
		_, _ = fmt.Fprintln(output, "error:", err)
	}
	stopStreaming()
	ioErr := errors.Join(output.err, file.Close())
	if ioErr != nil && err == nil {
		result.ExitCode = -1
	}
	worker.summarize(output, result)
	if result.Agent != "" && result.ExitCode > 0 && err != nil && ctx.Err() == nil &&
		agentAuthError(output.stderr.String()+"\n"+result.Summary+"\n"+strings.Join(result.ErrorHighlights, "\n")) {
		worker.requestAgentProbe(request.JobID)
	}
	if timedOut && !strings.Contains(result.Summary, timeoutErr.Error()) {
		budget := cfg.MaxOutputBytes
		for _, line := range result.ErrorHighlights {
			budget -= len(line)
		}
		result.Summary = logclean.Limit(strings.TrimSpace(timeoutErr.Error()+"\n"+result.Summary), budget)
	}
	return errors.Join(err, ioErr)
}

func (worker *Worker) summarize(output *jobOutput, result *protocol.JobResult) {
	cleaned := output.cleaner.Finish()
	result.RawBytes, result.Summary, result.ErrorHighlights = cleaned.RawBytes, cleaned.Summary, cleaned.ErrorHighlights
	if len(result.ErrorHighlights) == 0 && output.stderr.Len() > 0 {
		maxOutputBytes := worker.runtimeConfig().cfg.MaxOutputBytes
		stderr := logclean.CleanAndSummarize(output.commandName, output.stderr.Bytes(), maxOutputBytes).Summary
		remaining := maxOutputBytes - len(result.Summary)
		// Keep stderr diagnostics even when there is no conventional error prefix.
		if remaining < min(256, len(stderr)) {
			remaining = min(maxOutputBytes/4, len(stderr))
			result.Summary = logclean.Limit(result.Summary, maxOutputBytes-remaining)
		}
		var fallback []string
		for line := range strings.SplitSeq(stderr, "\n") {
			line = logclean.Limit(strings.TrimSpace(line), min(240, remaining))
			if line == "" {
				continue
			}
			if isContainerProgressLine(line) {
				fallback = append(fallback, line)
				continue
			}
			result.ErrorHighlights = append(result.ErrorHighlights, line)
			remaining -= len(line)
			if remaining == 0 || len(result.ErrorHighlights) == 5 {
				break
			}
		}
		if len(result.ErrorHighlights) == 0 && len(fallback) > 0 {
			for _, line := range fallback {
				if remaining <= 0 || len(result.ErrorHighlights) == 5 {
					break
				}
				line = logclean.Limit(line, remaining)
				result.ErrorHighlights = append(result.ErrorHighlights, line)
				remaining -= len(line)
			}
		}
	}
}

type jobTimeoutError struct {
	operation string
	limit     time.Duration
}

func (err *jobTimeoutError) Error() string {
	return fmt.Sprintf("%s timed out after %s", err.operation, err.limit)
}

func withJobTimeout(ctx context.Context, seconds int, operation string) (context.Context, context.CancelFunc) {
	if seconds == 0 {
		return ctx, func() {}
	}
	limit := time.Duration(seconds) * time.Second
	return context.WithTimeoutCause(ctx, limit, &jobTimeoutError{operation: operation, limit: limit})
}

func (worker *Worker) runPipeline(ctx context.Context, request protocol.JobRequest, output *jobOutput, result *protocol.JobResult) (runErr error) {
	var input protocol.PipelineRequest
	if err := json.Unmarshal(request.Payload, &input); err != nil {
		return err
	}
	if len(input.Steps) == 0 {
		return errors.New("pipeline requires at least one step")
	}
	if input.TimeoutSec < 0 || input.TimeoutSec > 86400 {
		return errors.New("pipeline timeout_sec must be between 0 and 86400")
	}
	for i, step := range input.Steps {
		if step.TimeoutSec < 0 || step.TimeoutSec > 86400 {
			return fmt.Errorf("pipeline step %d timeout_sec must be between 0 and 86400", i+1)
		}
	}
	pipeCtx, cancel := withJobTimeout(ctx, input.TimeoutSec, "pipeline")
	defer func() {
		_, alreadyTimedOut := runErr.(*jobTimeoutError)
		if !alreadyTimedOut && pipeCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			runErr = context.Cause(pipeCtx)
		}
		cancel()
	}()
	state := worker.runtimeConfig()
	root := state.cfg.WorkspaceRoot
	if input.Snapshot != nil {
		workspace, err := state.workspaces.Acquire(pipeCtx, input.Snapshot, gitsync.TestOverlay, request.JobID)
		if err != nil {
			return err
		}
		defer workspace.Release()
		root = workspace.Dir
		result.Sync = syncResult(workspace, input.Snapshot)
	}
	for i, step := range input.Steps {
		if err := pipeCtx.Err(); err != nil {
			return err
		}
		name := logclean.Limit(strings.Join(strings.Fields(step.Name), " "), 120)
		operation := fmt.Sprintf("step %q", name)
		if name == "" {
			name = fmt.Sprintf("step %d", i+1)
			operation = name
		}
		_, _ = fmt.Fprintf(output, "[banyan] %s started\n", name)
		stepCtx, cancelStep := withJobTimeout(pipeCtx, step.TimeoutSec, operation)
		code, err := worker.runCommand(stepCtx, step, root, input.Snapshot != nil, output)
		if stepCtx.Err() != nil {
			err = context.Cause(stepCtx)
		}
		var stepTimeout *jobTimeoutError
		if errors.As(err, &stepTimeout) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			code = -1
		}
		cancelStep()
		status := protocol.Succeeded
		if err != nil {
			status = protocol.Failed
			if ctx.Err() != nil {
				status = protocol.Cancelled
			}
		}
		stepResult := protocol.PipelineStepResult{Name: name, Status: status, ExitCode: code}
		if _, ok := err.(*jobTimeoutError); ok {
			stepResult.FailureReason = "timeout"
		} else if errors.Is(err, exec.ErrWaitDelay) {
			stepResult.FailureReason = "dangling_stdio"
		}
		stepResult.NormalizeOutcome()
		result.Steps = append(result.Steps, stepResult)
		result.ExitCode = code
		_, _ = fmt.Fprintf(output, "\n[banyan] %s %s (exit %d)\n", name, status, stepResult.ExitCode)
		if err != nil {
			if _, timedOut := err.(*jobTimeoutError); timedOut {
				return err
			}
			return fmt.Errorf("%s failed (%w)", name, err)
		}
	}
	return nil
}

func (worker *Worker) runCodex(ctx context.Context, request protocol.JobRequest, output *jobOutput, result *protocol.JobResult) error {
	result.Agent = "codex"
	var input protocol.RemoteCodexRequest
	if err := json.Unmarshal(request.Payload, &input); err != nil {
		return err
	}
	if strings.TrimSpace(input.Prompt) == "" || input.TimeoutSec < 0 || input.TimeoutSec > 86400 {
		return errors.New("Codex requires a prompt and a timeout between 0 and 86400 seconds")
	}
	state := worker.runtimeConfig()
	codex := state.agents["codex"]
	if codex.Enabled != nil && !*codex.Enabled {
		return errors.New("agent \"codex\" is disabled")
	}
	args, err := codexExecArgs(codex.Args, input)
	if err != nil {
		return err
	}
	workspace, err := state.workspaces.Acquire(ctx, input.Snapshot, gitsync.WriteBranch, request.JobID)
	if err != nil {
		return err
	}
	defer workspace.Release()
	result.Sync = syncResult(workspace, input.Snapshot)
	timeout := 15 * time.Minute
	if input.TimeoutSec > 0 {
		timeout = time.Duration(input.TimeoutSec) * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	bin := cmp.Or(codex.Bin, "codex")
	if filepath.Base(bin) == bin {
		if path, found := worker.discovery.resolveBin(bin); found {
			bin = path
		}
	}
	result.ExitCode, err = worker.runCommand(runCtx, protocol.PipelineStep{Command: bin, Args: args}, workspace.Dir, true, output)
	worker.probeMissingAgent(request.JobID, err)
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		result.ExitCode = -1
		result.FailureKind = protocol.FailureTimeout
		err = errors.Join(err, fmt.Errorf("Codex timed out after %s", timeout))
	}
	cancel()

	return errors.Join(err, worker.collectAgentDiff(ctx, workspace, input.Snapshot.HEAD, request.JobID, output, result))
}

func (worker *Worker) runAgent(ctx context.Context, request protocol.JobRequest, output *jobOutput, result *protocol.JobResult) error {
	var input protocol.RemoteAgentRequest
	if err := json.Unmarshal(request.Payload, &input); err != nil {
		return err
	}
	input.Agent = strings.TrimSpace(input.Agent)
	result.Agent, result.Model = input.Agent, input.Model
	if input.Agent == "" || strings.TrimSpace(input.Prompt) == "" || input.TimeoutSec < 0 || input.TimeoutSec > 86400 {
		return errors.New("remote agent requires an agent name, a prompt and a timeout between 0 and 86400 seconds")
	}
	if input.ContinueJobID != "" && input.BaseBranch == "" {
		return errors.New("remote agent continuation requires a base branch")
	}
	state := worker.runtimeConfig()
	cfg, ok := state.agents[input.Agent]
	if !ok {
		return fmt.Errorf("unknown agent %q", input.Agent)
	}
	if cfg.Enabled != nil && !*cfg.Enabled {
		return fmt.Errorf("agent %q is disabled", input.Agent)
	}
	adapter, ok := agent.Lookup(cfg.Adapter)
	if !ok {
		return fmt.Errorf("unknown adapter %q for agent %q", cfg.Adapter, input.Agent)
	}
	spec, err := adapter.BuildCommand(cfg, input)
	if err != nil {
		return err
	}
	if err := protocol.ValidateCommandOptions("", spec.Args, spec.Stdin); err != nil {
		return err
	}
	for key, value := range spec.Env {
		if key == "" || strings.ContainsAny(key, "=\x00") || strings.ContainsRune(value, 0) {
			return errors.New("invalid agent environment variable")
		}
	}
	bin, found := worker.discovery.resolveBin(spec.Bin)
	if !found {
		worker.requestAgentProbe(request.JobID)
		return fmt.Errorf("agent %q: %w", input.Agent, exec.ErrNotFound)
	}

	seconds := input.TimeoutSec
	if seconds == 0 {
		seconds = 15 * 60
	}
	runCtx, cancel := withJobTimeout(ctx, seconds, "agent "+input.Agent)
	defer cancel()
	workspace, err := state.workspaces.AcquireWriteBranch(runCtx, input.Snapshot, request.JobID, gitsync.WriteBranchOptions{
		BaseBranch: input.BaseBranch, AllowOverlay: input.IncludeOverlay,
	})
	if err != nil {
		if runCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			return context.Cause(runCtx)
		}
		return err
	}
	defer workspace.Release()
	result.Sync = syncResult(workspace, input.Snapshot)
	result.ExitCode, err = worker.runCommand(runCtx, protocol.PipelineStep{
		Command: bin, Args: spec.Args, Stdin: spec.Stdin, Env: spec.Env,
	}, workspace.Dir, true, output)
	worker.probeMissingAgent(request.JobID, err)
	if runCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		result.ExitCode = -1
		result.FailureKind = protocol.FailureTimeout
		err = context.Cause(runCtx)
	}
	cancel()
	diffErr := worker.collectAgentDiff(ctx, workspace, workspace.BaseCommit, request.JobID, output, result)
	snapshotCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer finish()
	_, snapshotErr := workspace.CommitBranchSnapshot(snapshotCtx)
	if snapshotErr != nil {
		snapshotErr = fmt.Errorf("save agent branch snapshot: %w", snapshotErr)
	}
	return errors.Join(err, diffErr, snapshotErr)
}

func jobAgentName(request protocol.JobRequest) string {
	switch request.Kind {
	case protocol.RemoteCodex:
		return "codex"
	case protocol.RemoteAgent:
		var input struct {
			Agent string `json:"agent"`
		}
		if json.Unmarshal(request.Payload, &input) == nil {
			return strings.TrimSpace(input.Agent)
		}
	}
	return ""
}

func (worker *Worker) probeMissingAgent(jobID string, err error) {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		worker.requestAgentProbe(jobID)
	}
}

func (worker *Worker) requestAgentProbe(jobID string) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if active, ok := worker.active[jobID]; ok {
		// Publish after the job leaves the active set so a failed launch can be downgraded.
		active.probe = true
		worker.active[jobID] = active
	} else {
		signalDiscovery(worker.discovery.probeNow)
	}
}

func agentAuthError(diagnostic string) bool {
	diagnostic = strings.ToLower(diagnostic)
	for _, hint := range []string{
		"unauthorized", "not authenticated", "authentication failed", "authentication required",
		"invalid api key", "missing api key", "incorrect api key", "invalid_api_key",
		"not logged in", "please log in", "please login", "token expired", "expired token",
		"status code 401", "status 401", `"status":401`, `"status": 401`,
	} {
		if strings.Contains(diagnostic, hint) {
			return true
		}
	}
	return false
}

func (worker *Worker) collectAgentDiff(ctx context.Context, workspace *gitsync.Workspace, head, jobID string, output *jobOutput, result *protocol.JobResult) error {
	diffCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer finish()
	diff, files, err := workspace.CollectBranchDiff(diffCtx, head)
	if err != nil {
		return err
	}
	result.ChangedFiles = files
	result.DiffBytes = len(diff)
	switch {
	case len(diff) > maxInlineDiffBytes:
		id := jobID + "-diff"
		if err := worker.artifacts.SaveText(id, []byte(diff)); err != nil {
			return err
		}
		result.DiffArtifactID = id
		_, _ = fmt.Fprintf(output, "\n[banyan] Full Git diff saved as artifact %s\n", id)
	case utf8.ValidString(diff):
		result.DiffPatch = diff
	default:
		result.DiffPatch, result.DiffPatchEncoding = base64.StdEncoding.EncodeToString([]byte(diff)), "base64"
	}
	return nil
}

func codexExecArgs(defaults []string, input protocol.RemoteCodexRequest) ([]string, error) {
	sandbox, err := input.SandboxMode()
	if err != nil {
		return nil, err
	}
	flags := slices.Concat(defaults, input.ExtraArgs)
	explicit, terminated := false, false
	for _, arg := range flags {
		if arg == "--" {
			terminated = true
			break
		}
		switch arg {
		case "-s", "--sandbox", "--approve-for-me", "--dangerously-bypass-approvals-and-sandbox":
			explicit = true
		default:
			explicit = explicit || strings.HasPrefix(arg, "--sandbox=") || strings.HasPrefix(arg, "-s=")
		}
	}
	args := []string{"exec"}
	if !explicit {
		args = append(args, "-s", sandbox)
	}
	args = append(args, flags...)
	if !terminated && strings.HasPrefix(input.Prompt, "-") {
		args = append(args, "--")
	}
	return append(args, input.Prompt), nil
}

func (worker *Worker) runCommand(ctx context.Context, step protocol.PipelineStep, root string, isolated bool, output *jobOutput) (int, error) {
	if strings.TrimSpace(step.Command) == "" {
		return -1, errors.New("command executable is required")
	}
	if err := protocol.ValidateCommandOptions(step.Shell, step.Args, step.Stdin); err != nil {
		return -1, err
	}
	dir := step.Dir
	if isolated {
		if dir == "" {
			dir = "."
		}
		if !filepath.IsLocal(dir) {
			return -1, errors.New("step directory must stay within the synchronized repository")
		}
		actual, err := filepath.EvalSymlinks(filepath.Join(root, dir))
		if err != nil {
			return -1, err
		}
		base, err := filepath.EvalSymlinks(root)
		if err != nil {
			return -1, err
		}
		rel, err := filepath.Rel(base, actual)
		if err != nil || !filepath.IsLocal(rel) {
			return -1, errors.New("step directory must stay within the synchronized repository")
		}
		dir = actual
	} else if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	var cmd *exec.Cmd
	var err error
	if step.Shell != "" {
		var script string
		cmd, script, err = shellCommand(step.Shell, step.Command)
		if script != "" {
			defer os.Remove(script)
		}
		if err != nil {
			return -1, err
		}
	} else {
		command, args := logclean.MaybeWrapRTK(worker.runtimeConfig().cfg.UseRTK, step.Command, step.Args)
		if !filepath.IsAbs(command) && filepath.VolumeName(command) == "" && filepath.Base(command) != command {
			command, err = filepath.Abs(filepath.Join(dir, command))
			if err != nil {
				return -1, err
			}
		}
		cmd, err = procutil.Command(command, args...)
		if err != nil {
			return -1, err
		}
	}
	cmd.Dir = dir
	if len(step.Env) > 0 {
		cmd.Env = cmd.Environ()
		for key, value := range step.Env {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	if step.Stdin != "" {
		cmd.Stdin = strings.NewReader(step.Stdin)
	}
	cmd.Stdout = output
	cmd.Stderr = stderrWriter{output: output}
	cmd.WaitDelay = 2 * time.Second
	err = procutil.RunObserved(ctx, cmd, func(p *procutil.Process) func() {
		return worker.observeProcessWithCPU(output.jobID, p.PID(), p.CPUTime)
	})
	if cmd.ProcessState == nil {
		return -1, err
	}
	return cmd.ProcessState.ExitCode(), err
}

func shellCommandLabel(shell, script string) string {
	known := []string{"vitest", "jest", "pytest", "pnpm", "npm", "go", "cargo", "tsc", "docker", "gradlew", "gradle", "python3", "python", "node"}
	found := []string{strings.ToLower(strings.TrimSpace(shell))}
	lower := strings.ToLower(script)
	for _, field := range strings.FieldsFunc(lower, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-')
	}) {
		if slices.Contains(known, field) && !slices.Contains(found, field) {
			found = append(found, field)
			if len(found) == 5 {
				break
			}
		}
	}
	return strings.Join(found, " ")
}

func isContainerProgressLine(line string) bool {
	if !strings.HasPrefix(line, "Container ") {
		return false
	}
	for _, suffix := range []string{" Creating", " Created", " Starting", " Started", " Waiting", " Running", " Healthy", " Stopping", " Stopped", " Restarting", " Removing", " Removed"} {
		if strings.HasSuffix(line, suffix) {
			return true
		}
	}
	return false
}

// shellCommand returns any temporary script path for the caller to remove.
func shellCommand(shell, source string) (*exec.Cmd, string, error) {
	if shell == "auto" {
		for _, candidate := range preferredShells() {
			if _, err := exec.LookPath(candidate); err == nil {
				shell = candidate
				break
			}
		}
		if shell == "auto" {
			return nil, "", errors.New("no preferred shell found on PATH for shell auto")
		}
	}

	var ext string
	var args []string
	switch shell {
	case "pwsh", "powershell":
		ext = ".ps1"
		source = "\xef\xbb\xbf[Console]::InputEncoding = [Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false); $OutputEncoding = [System.Text.UTF8Encoding]::new($false)\r\n" + source
		args = []string{"-NoProfile", "-NonInteractive"}
		if runtime.GOOS == "windows" {
			args = append(args, "-ExecutionPolicy", "Bypass")
		}
		args = append(args, "-File")
	case "cmd":
		if runtime.GOOS != "windows" {
			return nil, "", errors.New("cmd shell is only supported on Windows")
		}
		shell, ext = "cmd.exe", ".cmd"
		source = "@echo off\r\nchcp 65001 >nul\r\n" + source + "\r\n"
		args = []string{"/d", "/s", "/c"}
	case "bash", "sh", "zsh":
		if len(source) <= 32<<10 {
			cmd, err := procutil.Command(shell, "-c", source)
			return cmd, "", err
		}
		ext = ".sh"
	}

	tempDir, err := filepath.Abs(os.TempDir())
	if err != nil {
		return nil, "", err
	}
	file, err := os.CreateTemp(tempDir, "banyan-*"+ext)
	if err != nil {
		return nil, "", err
	}
	_, writeErr := file.WriteString(source)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return nil, file.Name(), err
	}
	cmd, err := procutil.Command(shell, append(args, file.Name())...)
	return cmd, file.Name(), err
}

type jobOutput struct {
	mu            sync.Mutex
	file          *os.File
	fileBytes     int64
	fileLimit     int64
	fileTruncated bool
	stderr        bytes.Buffer
	err           error

	commandName string
	cleaner     *logclean.StreamCleaner

	jobID    string
	offerLog func(protocol.JobLogPayload)
	live     []byte
	stream   string
	seq      uint64
}

const liveLogBatchBytes = protocol.MaxJobLogChunkBytes / 2

func (output *jobOutput) startStreaming() func() {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		defer close(done)
		for {
			select {
			case <-stop:
				output.mu.Lock()
				output.flushLive(true)
				output.mu.Unlock()
				return
			case <-ticker.C:
				output.mu.Lock()
				output.flushLive(false)
				output.mu.Unlock()
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

// A batch can contain both streams. The optional stream label is empty for
// mixed batches so their bytes can stay in the same order as the disk log.
func (output *jobOutput) appendLive(data []byte, stream string) {
	for len(data) > 0 {
		if len(output.live) == 0 {
			output.stream = stream
		} else if output.stream != stream {
			output.stream = ""
		}
		n := min(len(data), liveLogBatchBytes-len(output.live))
		output.live = append(output.live, data[:n]...)
		data = data[n:]
		if len(output.live) == liveLogBatchBytes {
			output.flushLive(false)
		}
	}
}

func (output *jobOutput) flushLive(final bool) {
	n := len(output.live)
	if n == 0 {
		return
	}
	if !final {
		// A pipe read or batch boundary can land inside a UTF-8 rune.
		for i := n - 1; i >= max(0, n-utf8.UTFMax+1); i-- {
			if utf8.RuneStart(output.live[i]) {
				if !utf8.FullRune(output.live[i:n]) {
					n = i
				}
				break
			}
		}
	}
	if chunk := strings.ToValidUTF8(string(output.live[:n]), "\uFFFD"); chunk != "" {
		output.seq++
		output.offerLog(protocol.JobLogPayload{JobID: output.jobID, Stream: output.stream, Chunk: chunk, Seq: output.seq})
	}
	output.live = output.live[:copy(output.live, output.live[n:])]
}

func (output *jobOutput) Write(data []byte) (int, error) {
	return output.write(data, false)
}

func (output *jobOutput) write(data []byte, stderr bool) (int, error) {
	output.mu.Lock()
	defer output.mu.Unlock()
	n := len(data)
	var err error
	if output.fileLimit <= 0 || output.fileBytes < output.fileLimit {
		toWrite := data
		overflow := false
		if output.fileLimit > 0 && output.fileBytes+int64(len(data)) > output.fileLimit {
			keep := max(int64(0), output.fileLimit-output.fileBytes)
			toWrite = data[:keep]
			overflow = true
		}
		if len(toWrite) > 0 {
			written, writeErr := output.file.Write(toWrite)
			output.fileBytes += int64(written)
			if writeErr != nil {
				err = writeErr
				n = written
			}
		}
		if overflow && err == nil && !output.fileTruncated {
			output.fileTruncated = true
			_, _ = output.file.Write([]byte("\n[banyan: artifact log truncated at limit]\n"))
		}
	} else if !output.fileTruncated {
		output.fileTruncated = true
		_, _ = output.file.Write([]byte("\n[banyan: artifact log truncated at limit]\n"))
	}
	if output.cleaner != nil && n > 0 {
		_, _ = output.cleaner.Write(data[:n])
	}
	if err != nil {
		output.err = err
	}
	if stderr {
		output.stderr.Write(data[:min(n, 4096-output.stderr.Len())])
	}
	if output.offerLog != nil && n != 0 {
		stream := "stdout"
		if stderr {
			stream = "stderr"
		}
		output.appendLive(data[:n], stream)
	}
	return n, err
}

type stderrWriter struct {
	output *jobOutput
}

func (writer stderrWriter) Write(data []byte) (int, error) {
	return writer.output.write(data, true)
}

type rpcReply struct {
	kind    protocol.MessageType
	id      string
	payload any
}

func (worker *Worker) reply(ctx context.Context, envelope protocol.Envelope, replies chan<- rpcReply) {
	reply := rpcReply{id: envelope.RequestID}
	if envelope.Type == protocol.ProbeReady {
		var request protocol.ProbeReadyRequest
		var result protocol.ProbeReadyResponse
		if err := json.Unmarshal(envelope.Payload, &request); err != nil {
			result.Error = err.Error()
		} else {
			result = worker.probeReady(ctx, request)
		}
		reply.kind, reply.payload = protocol.ProbeReadyResult, result
		select {
		case replies <- reply:
		case <-ctx.Done():
		}
		return
	}
	timeout := 12 * time.Second
	if envelope.Type == protocol.PluginDiscover {
		timeout = 120 * time.Second
	} else if envelope.Type == protocol.FetchFiles {
		timeout = 60 * time.Second
	} else if envelope.Type == protocol.GetNodeConfig || envelope.Type == protocol.UpdateNodeConfig {
		timeout = 25 * time.Second
	}
	operation, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	switch envelope.Type {
	case protocol.FetchFiles, protocol.ReadArtifact, protocol.SyncRepo:
		if worker.heavyRPC != nil {
			select {
			case worker.heavyRPC <- struct{}{}:
				defer func() { <-worker.heavyRPC }()
			case <-operation.Done():
				return
			}
		}
	}
	switch envelope.Type {
	case protocol.GetNodeConfig:
		var request *protocol.GetNodeConfigRequest
		result := protocol.NodeConfigSnapshot{NodeID: worker.runtimeConfig().cfg.NodeID}
		if err := json.Unmarshal(envelope.Payload, &request); err != nil {
			result.Error = err.Error()
		} else if request == nil {
			result.Error = "node configuration request requires a JSON object"
		} else {
			result = worker.GetNodeConfig(operation, *request)
		}
		reply.kind, reply.payload = protocol.NodeConfigResult, result
	case protocol.UpdateNodeConfig:
		var request *protocol.UpdateNodeConfigRequest
		result := protocol.UpdateNodeConfigResponse{NodeID: worker.runtimeConfig().cfg.NodeID}
		if err := json.Unmarshal(envelope.Payload, &request); err != nil {
			result.Error = err.Error()
		} else if request == nil {
			result.Error = "node configuration request requires a JSON object"
		} else {
			result = worker.UpdateNodeConfig(operation, *request)
		}
		reply.kind, reply.payload = protocol.UpdateNodeConfigResult, result
	case protocol.RefreshNode:
		var request protocol.RefreshNodeRequest
		err := json.Unmarshal(envelope.Payload, &request)
		if err == nil {
			err = worker.discovery.refresh(operation, request.Deep)
		}
		snapshot := worker.discovery.current()
		result := protocol.RefreshNodeResponse{
			NodeID: worker.runtimeConfig().cfg.NodeID, Capabilities: snapshot.Capabilities,
			Agents: snapshot.Agents, Env: snapshot.Env, CapabilityRev: snapshot.CapabilityRev,
		}
		if err != nil {
			result.Error = err.Error()
		}
		reply.kind, reply.payload = protocol.RefreshNodeResult, result
	case protocol.PluginDiscover:
		var request protocol.PluginDiscoverRequest
		result := protocol.PluginDiscoverResponse{}
		err := json.Unmarshal(envelope.Payload, &request)
		if err == nil {
			result, err = worker.plugins.DiscoverWithRefresh(operation, request.Plugin, request.Refresh)
		}
		result.NodeID = worker.runtimeConfig().cfg.NodeID
		if err != nil {
			result.Error = err.Error()
		}
		reply.kind, reply.payload = protocol.PluginResult, result
	case protocol.SyncRepo:
		var request protocol.SyncProbe
		result := protocol.SyncResponse{}
		err := json.Unmarshal(envelope.Payload, &request)
		if err == nil {
			result.RepoID, result.HEAD = request.RepoID, request.HEAD
			result.HasHEAD, result.KnownCommits, err = worker.runtimeConfig().workspaces.ProbeHEAD(operation, request.RepoID, request.HEAD)
		}
		if err != nil {
			result.Error = err.Error()
		}
		reply.kind, reply.payload = protocol.SyncResult, result
	case protocol.ReadArtifact:
		var request protocol.ReadArtifactRequest
		result := protocol.ReadArtifactResponse{}
		err := json.Unmarshal(envelope.Payload, &request)
		if err == nil {
			result.ArtifactID = request.ArtifactID
			switch request.Kind {
			case "", "text":
				if request.Tail {
					result, err = worker.artifacts.ReadTailContext(operation, request.ArtifactID, request.LimitLines, request.Grep)
				} else {
					result, err = worker.artifacts.ReadSliceContext(operation, request.ArtifactID, request.OffsetLine, request.LimitLines, request.Grep)
				}
			case "image":
				var data []byte
				data, result.MIMEType, err = worker.artifacts.ReadRaw(operation, request.ArtifactID)
				if err == nil {
					result.Data, result.SizeBytes = base64.StdEncoding.EncodeToString(data), len(data)
				}
			default:
				err = fmt.Errorf("unknown artifact kind %q", request.Kind)
			}
		}
		if err != nil {
			result.Error, result.NotFound = err.Error(), errors.Is(err, fs.ErrNotExist)
		}
		reply.kind, reply.payload = protocol.ArtifactResult, result
	case protocol.FetchFiles:
		var request protocol.FetchFilesRequest
		var result protocol.FetchFilesResponse
		err := json.Unmarshal(envelope.Payload, &request)
		if err == nil {
			err = worker.fetchFiles(operation, request, &result)
		}
		if err != nil {
			result = protocol.FetchFilesResponse{Error: err.Error(), NotFound: errors.Is(err, fs.ErrNotExist)}
		}
		reply.kind, reply.payload = protocol.FetchFilesResult, result
	}
	select {
	case replies <- reply:
	case <-ctx.Done():
	}
}

func (worker *Worker) probeReady(ctx context.Context, request protocol.ProbeReadyRequest) protocol.ProbeReadyResponse {
	result := protocol.ProbeReadyResponse{JobID: request.JobID}
	switch {
	case !protocol.ValidJobID(request.JobID):
		result.Error = "invalid job_id"
	case request.Port < 1 || request.Port > 65535:
		result.Error = "port must be between 1 and 65535"
	case request.TimeoutSec < 1 || request.TimeoutSec > 120:
		result.Error = "timeout_sec must be between 1 and 120"
	}
	if result.Error != "" {
		return result
	}

	operation, cancel := context.WithTimeout(ctx, time.Duration(request.TimeoutSec)*time.Second+2*time.Second)
	defer cancel()
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	port := strconv.Itoa(request.Port)
	addresses := []string{net.JoinHostPort("127.0.0.1", port), net.JoinHostPort("::1", port)}
	for operation.Err() == nil {
		worker.mu.Lock()
		_, active := worker.active[request.JobID]
		worker.mu.Unlock()
		if !active {
			result.JobEnded = true
			return result
		}
		for _, address := range addresses {
			if operation.Err() != nil {
				return result
			}
			conn, err := net.DialTimeout("tcp", address, 200*time.Millisecond)
			if err == nil {
				_ = conn.Close()
				result.Ready, result.ReadyAddress = true, address
				return result
			}
		}
		select {
		case <-ticker.C:
		case <-operation.Done():
			return result
		}
	}
	return result
}
