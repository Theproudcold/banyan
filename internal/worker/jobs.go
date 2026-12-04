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
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"lanmesh/internal/gitsync"
	"lanmesh/internal/logclean"
	"lanmesh/internal/protocol"
)

const maxInlineDiffBytes = 2 << 20

func (worker *Worker) execute(ctx context.Context, request protocol.JobRequest) (result protocol.JobResult) {
	start := time.Now()
	result = protocol.JobResult{JobID: request.JobID, Status: protocol.Failed, ExitCode: -1}
	defer func() {
		result.DurationMS = time.Since(start).Milliseconds()
		result.Summary = logclean.Limit(strings.ToValidUTF8(result.Summary, ""), worker.cfg.MaxOutputBytes)
		result.ReturnedBytes = uint64(len(result.Summary))
		for _, line := range result.ErrorHighlights {
			result.ReturnedBytes += uint64(len(line))
		}
		result.SavedBytes = result.RawBytes - min(result.RawBytes, result.ReturnedBytes)
	}()
	if request.GUIExclusive {
		worker.GUIExclusive.Lock()
		defer worker.GUIExclusive.Unlock()
	}
	if ctx.Err() != nil {
		result.Status, result.Summary = protocol.Cancelled, "job cancelled before execution"
		return result
	}
	if request.GUIExclusive {
		if worker.info.Role == protocol.Workstation || worker.info.Labels["gui"] == "protected" {
			result.Summary = "GUI jobs are blocked by workstation desktop protection"
			return result
		}
		desktop := worker.collect()
		if !desktop.InteractiveDesktopOK {
			result.Summary = "no interactive desktop"
			if desktop.DesktopWarning != "" {
				result.Summary += ": " + desktop.DesktopWarning
			}
			return result
		}
		worker.mu.Lock()
		if worker.paused || ctx.Err() != nil {
			worker.mu.Unlock()
			result.Status, result.Summary = protocol.Cancelled, "job cancelled before execution"
			return result
		}
		worker.guiRunning = true
		worker.mu.Unlock()
		defer func() {
			worker.mu.Lock()
			worker.guiRunning = false
			worker.mu.Unlock()
		}()
	}
	var err error
	if request.Kind == protocol.SyncRepoJob {
		err = worker.syncRepo(ctx, request, &result)
	} else {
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
	file, err := worker.artifacts.CreateText(request.JobID)
	if err != nil {
		return err
	}
	result.ArtifactID = request.JobID
	output := &jobOutput{file: file}
	commandName := request.Kind
	switch request.Kind {
	case protocol.Command:
		commandName = filepath.Base(request.Command) + " " + strings.Join(request.Args, " ")
		result.ExitCode, err = worker.runCommand(ctx, protocol.PipelineStep{
			Command: request.Command, Args: request.Args, Dir: request.Dir, Env: request.Env,
		}, worker.cfg.WorkspaceRoot, false, output)
	case protocol.Pipeline:
		err = worker.runPipeline(ctx, request, output, result)
	case protocol.RemoteCodex:
		err = worker.runCodex(ctx, request, output, result)
	default:
		err = fmt.Errorf("unsupported job kind %q", request.Kind)
	}
	if err != nil && (request.Kind != protocol.Command || result.ExitCode < 0) {
		_, _ = fmt.Fprintln(output, "error:", err)
	}
	ioErr := errors.Join(output.err, file.Close())
	cleanErr := worker.summarize(commandName, output, result)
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

func (worker *Worker) runPipeline(ctx context.Context, request protocol.JobRequest, output *jobOutput, result *protocol.JobResult) error {
	var input protocol.PipelineRequest
	if err := json.Unmarshal(request.Payload, &input); err != nil {
		return err
	}
	if len(input.Steps) == 0 {
		return errors.New("pipeline requires at least one step")
	}
	root := worker.cfg.WorkspaceRoot
	if input.Snapshot != nil {
		workspace, err := worker.workspaces.Acquire(ctx, input.Snapshot, gitsync.TestOverlay, request.JobID)
		if err != nil {
			return err
		}
		defer workspace.Release()
		root = workspace.Dir
		result.Sync = syncResult(workspace, input.Snapshot)
	}
	for i, step := range input.Steps {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := logclean.Limit(strings.Join(strings.Fields(step.Name), " "), 120)
		if name == "" {
			name = fmt.Sprintf("step %d", i+1)
		}
		_, _ = fmt.Fprintf(output, "[lanmesh] %s started\n", name)
		code, err := worker.runCommand(ctx, step, root, input.Snapshot != nil, output)
		status := protocol.Succeeded
		if err != nil {
			status = protocol.Failed
			if ctx.Err() != nil {
				status = protocol.Cancelled
			}
		}
		result.Steps = append(result.Steps, protocol.PipelineStepResult{Name: name, Status: status, ExitCode: code})
		result.ExitCode = code
		_, _ = fmt.Fprintf(output, "\n[lanmesh] %s %s (exit %d)\n", name, status, code)
		if err != nil {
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
	workspace, err := worker.workspaces.Acquire(ctx, input.Snapshot, gitsync.WriteBranch, request.JobID)
	if err != nil {
		return err
	}
	defer workspace.Release()
	result.Sync = syncResult(workspace, input.Snapshot)
	args := append([]string{"exec"}, input.ExtraArgs...)
	if strings.HasPrefix(input.Prompt, "-") {
		args = append(args, "--")
	}
	args = append(args, input.Prompt)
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
		_, _ = fmt.Fprintf(output, "\n[lanmesh] Full Git diff saved as artifact %s\n", id)
	case utf8.ValidString(diff):
		result.DiffPatch = diff
	default:
		result.DiffPatch, result.DiffPatchEncoding = base64.StdEncoding.EncodeToString([]byte(diff)), "base64"
	}
	return err
}

func (worker *Worker) runCommand(ctx context.Context, step protocol.PipelineStep, root string, isolated bool, output *jobOutput) (int, error) {
	if strings.TrimSpace(step.Command) == "" {
		return -1, errors.New("command executable is required")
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
	command, args := logclean.MaybeWrapRTK(worker.cfg.UseRTK, step.Command, step.Args)
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Dir = dir
	if len(step.Env) > 0 {
		cmd.Env = cmd.Environ()
		for key, value := range step.Env {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	cmd.Stdout = output
	cmd.Stderr = stderrWriter{output: output}
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if cmd.ProcessState == nil {
		return -1, err
	}
	return cmd.ProcessState.ExitCode(), err
}

type jobOutput struct {
	mu     sync.Mutex
	file   *os.File
	stderr bytes.Buffer
	err    error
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
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	reply := rpcReply{id: envelope.RequestID}
	switch envelope.Type {
	case protocol.SyncRepo:
		var request protocol.SyncProbe
		result := protocol.SyncResponse{}
		err := json.Unmarshal(envelope.Payload, &request)
		if err == nil {
			result.RepoID, result.HEAD = request.RepoID, request.HEAD
			result.HasHEAD, err = worker.workspaces.HasHEAD(ctx, request.RepoID, request.HEAD)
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
			result, err = worker.artifacts.ReadSliceContext(ctx, request.ArtifactID, request.OffsetLine, request.LimitLines, request.Grep)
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
