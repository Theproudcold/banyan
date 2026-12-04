package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"banyan/internal/gitsync"
	"banyan/internal/logclean"
	"banyan/internal/procutil"
	"banyan/internal/protocol"
)

const maxInlineDiffBytes = 2 << 20

func (worker *Worker) execute(ctx context.Context, request protocol.JobRequest) (result protocol.JobResult) {
	start := time.Now()
	result = protocol.JobResult{JobID: request.JobID, Status: protocol.Failed, ExitCode: -1}
	defer func() {
		result.DurationMS = time.Since(start).Milliseconds()
		result.Summary = logclean.Limit(strings.ToValidUTF8(result.Summary, ""), worker.cfg.MaxOutputBytes)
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
	worker.mu.Unlock()
	if paused {
		return errors.New("worker is paused")
	}
	if worker.info.Role == protocol.Workstation || worker.info.Labels["gui"] == "protected" {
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
	workspace, err := worker.workspaces.Acquire(ctx, input.Snapshot, gitsync.TestOverlay, request.JobID)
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
	if request.Kind == protocol.Command && (request.TimeoutSec < 0 || request.TimeoutSec > 86400) {
		return errors.New("timeout_sec must be between 0 and 86400")
	}
	file, err := worker.artifacts.CreateText(request.JobID)
	if err != nil {
		return err
	}
	result.ArtifactID = request.JobID
	output := &jobOutput{file: file, jobID: request.JobID, offerLog: worker.offerLog}
	stopStreaming := output.startStreaming()
	commandName := request.Kind
	switch request.Kind {
	case protocol.Command:
		commandName = filepath.Base(request.Command) + " " + strings.Join(request.Args, " ")
		runCtx, cancel := withJobTimeout(ctx, request.TimeoutSec, "command")
		result.ExitCode, err = worker.runCommand(runCtx, protocol.PipelineStep{
			Command: request.Command, Args: request.Args, Dir: request.Dir, Env: request.Env,
			Shell: request.Shell, Stdin: request.Stdin,
		}, worker.cfg.WorkspaceRoot, false, output)
		if runCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			err = context.Cause(runCtx)
		}
		cancel()
	case protocol.Pipeline:
		err = worker.runPipeline(ctx, request, output, result)
	case protocol.RemoteCodex:
		err = worker.runCodex(ctx, request, output, result)
	default:
		err = fmt.Errorf("unsupported job kind %q", request.Kind)
	}
	var timeoutErr *jobTimeoutError
	timedOut := errors.As(err, &timeoutErr)
	if err != nil && (request.Kind != protocol.Command || result.ExitCode < 0 || timedOut) {
		_, _ = fmt.Fprintln(output, "error:", err)
	}
	stopStreaming()
	ioErr := errors.Join(output.err, file.Close())
	cleanErr := worker.summarize(commandName, output, result)
	if timedOut && !strings.Contains(result.Summary, timeoutErr.Error()) {
		budget := worker.cfg.MaxOutputBytes
		for _, line := range result.ErrorHighlights {
			budget -= len(line)
		}
		result.Summary = logclean.Limit(strings.TrimSpace(timeoutErr.Error()+"\n"+result.Summary), budget)
	}
	return errors.Join(err, ioErr, cleanErr)
}

func (worker *Worker) summarize(command string, output *jobOutput, result *protocol.JobResult) error {
	file, err := worker.artifacts.OpenText(result.ArtifactID)
	if err != nil {
		return err
	}
	defer file.Close()
	cleaned, err := logclean.CleanReader(command, file, worker.cfg.MaxOutputBytes)
	result.RawBytes, result.Summary, result.ErrorHighlights = cleaned.RawBytes, cleaned.Summary, cleaned.ErrorHighlights
	if len(result.ErrorHighlights) == 0 && output.stderr.Len() > 0 {
		stderr := logclean.CleanAndSummarize(command, output.stderr.Bytes(), worker.cfg.MaxOutputBytes).Summary
		remaining := worker.cfg.MaxOutputBytes - len(result.Summary)
		// Keep stderr diagnostics even when there is no conventional error prefix.
		if remaining < min(256, len(stderr)) {
			remaining = min(worker.cfg.MaxOutputBytes/4, len(stderr))
			result.Summary = logclean.Limit(result.Summary, worker.cfg.MaxOutputBytes-remaining)
		}
		for line := range strings.SplitSeq(stderr, "\n") {
			line = logclean.Limit(strings.TrimSpace(line), min(240, remaining))
			if line != "" {
				result.ErrorHighlights = append(result.ErrorHighlights, line)
				remaining -= len(line)
			}
			if remaining == 0 || len(result.ErrorHighlights) == 5 {
				break
			}
		}
	}
	return err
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
	root := worker.cfg.WorkspaceRoot
	if input.Snapshot != nil {
		workspace, err := worker.workspaces.Acquire(pipeCtx, input.Snapshot, gitsync.TestOverlay, request.JobID)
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
		cancelStep()
		status := protocol.Succeeded
		if err != nil {
			status = protocol.Failed
			if ctx.Err() != nil {
				status = protocol.Cancelled
			}
		}
		result.Steps = append(result.Steps, protocol.PipelineStepResult{Name: name, Status: status, ExitCode: code})
		result.ExitCode = code
		_, _ = fmt.Fprintf(output, "\n[banyan] %s %s (exit %d)\n", name, status, code)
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
	var input protocol.RemoteCodexRequest
	if err := json.Unmarshal(request.Payload, &input); err != nil {
		return err
	}
	if strings.TrimSpace(input.Prompt) == "" || input.TimeoutSec < 0 || input.TimeoutSec > 86400 {
		return errors.New("Codex requires a prompt and a timeout between 0 and 86400 seconds")
	}
	args, err := codexExecArgs(worker.cfg.CodexArgs, input)
	if err != nil {
		return err
	}
	workspace, err := worker.workspaces.Acquire(ctx, input.Snapshot, gitsync.WriteBranch, request.JobID)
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
	result.ExitCode, err = worker.runCommand(runCtx, protocol.PipelineStep{Command: worker.cfg.CodexBin, Args: args}, workspace.Dir, true, output)
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		err = errors.Join(err, fmt.Errorf("Codex timed out after %s", timeout))
	}
	cancel()

	diffCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer finish()
	diff, files, diffErr := workspace.CollectBranchDiff(diffCtx, input.Snapshot.HEAD)
	if diffErr != nil {
		return errors.Join(err, diffErr)
	}
	result.ChangedFiles = files
	switch {
	case len(diff) > maxInlineDiffBytes:
		id := request.JobID + "-diff"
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
	return err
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
		command, args := logclean.MaybeWrapRTK(worker.cfg.UseRTK, step.Command, step.Args)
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
	err = procutil.Run(ctx, cmd)
	if cmd.ProcessState == nil {
		return -1, err
	}
	return cmd.ProcessState.ExitCode(), err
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
	case "bash", "sh":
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
	mu     sync.Mutex
	file   *os.File
	stderr bytes.Buffer
	err    error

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
	n, err := output.file.Write(data)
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
	timeout := 12 * time.Second
	if envelope.Type == protocol.PluginDiscover {
		timeout = 120 * time.Second
	}
	operation, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	reply := rpcReply{id: envelope.RequestID}
	switch envelope.Type {
	case protocol.PluginDiscover:
		var request protocol.PluginDiscoverRequest
		result := protocol.PluginDiscoverResponse{}
		err := json.Unmarshal(envelope.Payload, &request)
		if err == nil {
			result, err = worker.plugins.DiscoverWithRefresh(operation, request.Plugin, request.Refresh)
		}
		result.NodeID = worker.info.NodeID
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
			result.HasHEAD, result.KnownCommits, err = worker.workspaces.ProbeHEAD(operation, request.RepoID, request.HEAD)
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
	}
	select {
	case replies <- reply:
	case <-ctx.Done():
	}
}
