package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"banyan/internal/config"
	"banyan/internal/gitsync"
	"banyan/internal/hub"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
)

func TestCodexSandboxArguments(t *testing.T) {
	for _, tc := range []struct {
		name, sandbox string
		extra, want   []string
	}{
		{"default", "", nil, []string{"-s", "workspace-write"}},
		{"read-only", "read-only", nil, []string{"-s", "read-only"}},
		{"full-access", "danger-full-access", nil, []string{"-s", "danger-full-access"}},
		{"short flag", "", []string{"-s", "read-only"}, []string{"-s", "read-only"}},
		{"equal flag", "", []string{"--sandbox=read-only"}, []string{"--sandbox=read-only"}},
		{"approval shortcut", "", []string{"--approve-for-me"}, []string{"--approve-for-me"}},
		{"bypass shortcut", "", []string{"--dangerously-bypass-approvals-and-sandbox"}, []string{"--dangerously-bypass-approvals-and-sandbox"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := codexExecArgs(nil, protocol.RemoteCodexRequest{Sandbox: tc.sandbox, ExtraArgs: tc.extra, Prompt: "fixture"})
			want := append(append([]string{"exec"}, tc.want...), "fixture")
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("argv = %v, want %v (%v)", got, want, err)
			}
		})
	}
	if _, err := codexExecArgs(nil, protocol.RemoteCodexRequest{Sandbox: "unknown"}); err == nil {
		t.Fatal("unknown sandbox accepted")
	}
}

func TestRemoteAgentJob(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := integrationConfig(t)
	cfg.Agents = disabledBuiltinAgents()
	cfg.Agents["fixture"] = config.AgentConfig{
		Adapter: "custom", Bin: exe, PromptMode: "stdin",
		Args: []string{"-test.run=^TestRemoteAgentProcess$", "--", "{{model}}", "{{sandbox}}"},
		Env:  map[string]string{"BANYAN_REMOTE_AGENT_FIXTURE": "configured"},
	}
	t.Setenv("BANYAN_REMOTE_AGENT_FIXTURE", "ambient")
	t.Setenv("BANYAN_REMOTE_AGENT_INHERITED", "preserved")
	node, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.plugins.Close)
	source := integrationRepo(t)
	snapshot, err := gitsync.PrepareSnapshot(source, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := gitsync.AddBundle(t.Context(), source, snapshot); err != nil {
		t.Fatal(err)
	}
	for i, action := range []string{"inline", "large", "auth-fail"} {
		t.Run(action, func(t *testing.T) {
			raw, err := json.Marshal(protocol.RemoteAgentRequest{
				Agent: "fixture", Prompt: "line one\nline two", Model: "fixture-model",
				Sandbox: "read-only", Snapshot: snapshot, ExtraArgs: []string{action},
			})
			if err != nil {
				t.Fatal(err)
			}
			id := fmt.Sprintf("%032x", i+1)
			node.start(t.Context(), protocol.JobRequest{JobID: id, Kind: protocol.RemoteAgent, Payload: raw})
			node.jobs.Wait()
			result := node.pending[id]
			if result.Agent != "fixture" || result.Model != "fixture-model" || result.ArtifactID != id ||
				result.Sync == nil || result.Sync.Branch != "banyan/"+id {
				t.Fatalf("unexpected result metadata: %+v", result)
			}
			if action == "auth-fail" {
				if result.Status != protocol.Failed || result.ExitCode != 12 {
					t.Fatalf("failed agent result: %+v", result)
				}
				select {
				case <-node.discovery.probeNow:
				default:
					t.Fatal("auth failure did not schedule discovery")
				}
				return
			}
			if result.Status != protocol.Succeeded || result.ExitCode != 0 ||
				!slices.Equal(result.ChangedFiles, []string{"change.txt"}) || !strings.Contains(result.Summary, "fixture finished") {
				t.Fatalf("remote agent result: %+v", result)
			}
			if action == "inline" {
				if !strings.Contains(result.DiffPatch, "+changed by agent") || result.DiffArtifactID != "" {
					t.Fatalf("inline result: %+v", result)
				}
				dir := filepath.Join(cfg.WorkspaceRoot, result.Sync.RepoID)
				if saved, err := fixtureGit(dir, "show", result.Sync.Branch+":change.txt"); err != nil || saved != "changed by agent" {
					t.Fatalf("agent edit was not saved on the job branch: %q (%v)", saved, err)
				}
				return
			}
			if result.DiffPatch != "" || result.DiffArtifactID != id+"-diff" {
				t.Fatalf("expected diff artifact: %+v", result)
			}
			diff, err := node.artifacts.OpenText(result.DiffArtifactID)
			if err != nil {
				t.Fatal(err)
			}
			defer diff.Close()
			info, err := diff.Stat()
			if err != nil || info.Size() <= maxInlineDiffBytes {
				t.Fatalf("diff artifact has wrong size: %v, %v", info, err)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(source, "change.txt")); !os.IsNotExist(err) {
		t.Fatalf("agent modified the source checkout: %v", err)
	}
}

func TestCommandTimeoutAndNonZeroExitClassification(t *testing.T) {
	cfg := integrationConfig(t)
	node, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.plugins.Close)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Run("timeout", func(t *testing.T) {
		id := fmt.Sprintf("%032x", 101)
		node.start(t.Context(), protocol.JobRequest{
			JobID: id, Kind: protocol.Command, Command: exe,
			Args:       []string{"-test.run=^TestWorkerExitCodeHelper$"},
			Env:        map[string]string{"BANYAN_TEST_EXIT_MODE": "sleep"},
			TimeoutSec: 1,
		})
		node.jobs.Wait()
		result := node.pending[id]
		if result.Status != protocol.Failed || result.ExitCode != -1 || result.FailureKind != protocol.FailureTimeout || result.TransportFailed() || result.ExitedNonZero() {
			t.Fatalf("timeout result = %+v, want Failed/FailureTimeout with ExitCode -1", result)
		}
	})
	t.Run("non-zero", func(t *testing.T) {
		id := fmt.Sprintf("%032x", 102)
		node.start(t.Context(), protocol.JobRequest{
			JobID: id, Kind: protocol.Command, Command: exe,
			Args: []string{"-test.run=^TestWorkerExitCodeHelper$"},
			Env:  map[string]string{"BANYAN_TEST_EXIT_MODE": "exit3"},
		})
		node.jobs.Wait()
		result := node.pending[id]
		if result.Status != protocol.Failed || result.ExitCode != 3 || result.FailureKind != protocol.FailureExitCode || !result.ExitedNonZero() || result.TransportFailed() {
			t.Fatalf("non-zero result = %+v, want Failed/FailureExitCode with ExitCode 3", result)
		}
	})
	t.Run("exec-error", func(t *testing.T) {
		id := fmt.Sprintf("%032x", 103)
		node.start(t.Context(), protocol.JobRequest{
			JobID: id, Kind: protocol.Command, Command: "banyan-nonexistent-binary-xyz-12345",
		})
		node.jobs.Wait()
		result := node.pending[id]
		if result.Status != protocol.Failed || result.ExitCode != -1 || result.FailureKind != protocol.FailureExecError || result.TransportFailed() || result.ExitedNonZero() {
			t.Fatalf("exec-error result = %+v, want Failed/FailureExecError with ExitCode -1", result)
		}
	})
}

func TestWorkerExitCodeHelper(t *testing.T) {
	switch os.Getenv("BANYAN_TEST_EXIT_MODE") {
	case "sleep":
		time.Sleep(10 * time.Second)
	case "exit3":
		os.Exit(3)
	}
}

func TestRemoteAgentProcess(t *testing.T) {
	if os.Getenv("BANYAN_REMOTE_AGENT_FIXTURE") != "configured" {
		return
	}
	if len(os.Args) != 6 || !slices.Equal(os.Args[3:5], []string{"fixture-model", "read-only"}) ||
		os.Getenv("BANYAN_REMOTE_AGENT_INHERITED") != "preserved" {
		t.Fatalf("unexpected fixture input: %v", os.Args)
	}
	prompt, err := io.ReadAll(os.Stdin)
	if err != nil || string(prompt) != "line one\nline two" {
		t.Fatalf("stdin = %q, %v", prompt, err)
	}
	content := "changed by agent\n"
	switch os.Args[5] {
	case "large":
		content = strings.Repeat(content, (maxInlineDiffBytes/len(content))+1)
	case "auth-fail":
		fmt.Fprintln(os.Stderr, "authentication failed: please log in")
		os.Exit(12)
	}
	if err := os.WriteFile("change.txt", []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	fmt.Println("fixture finished")
}

func TestMissingRemoteAgentSchedulesRefresh(t *testing.T) {
	cfg := integrationConfig(t)
	cfg.Agents = disabledBuiltinAgents()
	bin := filepath.Join(t.TempDir(), "fixture")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if err := os.WriteFile(bin, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.Agents["fixture"] = config.AgentConfig{Adapter: "custom", Bin: bin}
	node, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.plugins.Close)
	if !slices.Contains(node.sampleRegistration().Capabilities, "agent:fixture") {
		t.Fatal("fixture was not discovered")
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	node.start(t.Context(), protocol.JobRequest{
		JobID: id, Kind: protocol.RemoteAgent, Payload: json.RawMessage(`{"agent":"fixture","prompt":"hello"}`),
	})
	node.jobs.Wait()
	if got := node.pending[id]; got.Status != protocol.Failed || got.Agent != "fixture" {
		t.Fatalf("missing executable result: %+v", got)
	}
	select {
	case <-node.discovery.probeNow:
	default:
		t.Fatal("missing executable did not schedule discovery")
	}
}

func TestJobTimeoutsOverHTTP(t *testing.T) {
	cfg := integrationConfig(t)
	server := startMesh(t, cfg)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	slow := protocol.PipelineStep{
		Name: "slow", Command: exe, Args: []string{"-test.run=^TestMilestoneTwoStepProcess$"},
		Env: map[string]string{"BANYAN_M2_STEP": "slow"},
	}
	command := protocol.JobRequest{Command: slow.Command, Args: slow.Args, Env: slow.Env}
	for _, seconds := range []int{-1, 86401} {
		command.TimeoutSec = seconds
		request(t, server, cfg.Token, http.MethodPost, "/api/jobs/run", command, http.StatusBadRequest, nil)
		request(t, server, cfg.Token, http.MethodPost, "/api/jobs/pipeline", protocol.PipelineRequest{
			TimeoutSec: seconds, Steps: []protocol.PipelineStep{slow},
		}, http.StatusBadRequest, nil)
		invalidStep := slow
		invalidStep.TimeoutSec = seconds
		request(t, server, cfg.Token, http.MethodPost, "/api/jobs/pipeline", protocol.PipelineRequest{
			Steps: []protocol.PipelineStep{slow, invalidStep},
		}, http.StatusBadRequest, nil)
	}

	command.TimeoutSec = 1
	stepTimeout := slow
	stepTimeout.TimeoutSec = 1
	for _, test := range []struct {
		name, path, message string
		input               any
	}{
		{"command", "/api/jobs/run", "command timed out after 1s", command},
		{"pipeline", "/api/jobs/pipeline", "pipeline timed out after 1s", protocol.PipelineRequest{
			TimeoutSec: 1, Steps: []protocol.PipelineStep{slow, slow},
		}},
		{"step", "/api/jobs/pipeline", `step "slow" timed out after 1s`, protocol.PipelineRequest{
			TimeoutSec: 10, Steps: []protocol.PipelineStep{stepTimeout, slow},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var accepted protocol.JobRecord
			request(t, server, cfg.Token, http.MethodPost, test.path, test.input, http.StatusAccepted, &accepted)
			result := waitResult(t, server, cfg.Token, accepted.JobID)
			if result.Status != protocol.Failed || !strings.Contains(result.Summary, test.message) {
				t.Fatalf("timeout result: %+v", result.JobResult)
			}
			if test.path == "/api/jobs/pipeline" && (len(result.Steps) != 1 || result.Steps[0].Status != protocol.Failed) {
				t.Fatalf("pipeline should stop with one failed step: %+v", result.Steps)
			}
		})
	}
}

func TestWorkerRejectsNegativePluginIdleTimeout(t *testing.T) {
	cfg := integrationConfig(t)
	cfg.HubURL = "http://localhost:7788"
	cfg.Plugins = []config.PluginConfig{{Name: "invalid-ttl", IdleTimeoutSec: -1}}
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "idle_timeout_sec") {
		t.Fatalf("New with negative idle timeout returned %v", err)
	}
}

func TestWorkerRunsRelativeWindowsBatchScript(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows batch script")
	}
	cfg := integrationConfig(t)
	writeFixture(t, cfg.WorkspaceRoot, "scripts/worker command.cmd", "@echo off\r\necho %1\r\n")
	node, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer node.plugins.Close()
	result := node.execute(t.Context(), protocol.JobRequest{
		JobID: strings.Repeat("a", 32), Kind: protocol.Command, Dir: "scripts",
		Command: `.\worker command.cmd`, Args: []string{"hello worker"},
	})
	if result.Status != protocol.Succeeded || !strings.Contains(result.Summary, "hello worker") {
		t.Fatalf("batch command did not run: %+v", result)
	}
}

func TestSyncPipelineStopsOnFailureAndReadsArtifactOverWS(t *testing.T) {
	source := integrationRepo(t)
	writeFixture(t, source, "base.txt", "dirty source\n")
	writeFixture(t, source, "overlay.txt", "untracked input\n")
	cfg := integrationConfig(t)
	cfg.Capabilities = []string{"shell", "shell", "codex"}
	cfg.Agents = disabledBuiltinAgents()
	cfg.Plugins = []config.PluginConfig{
		{Name: "playwright", Enabled: true, Capabilities: []string{"browser", "shell", "browser"}, GUIExclusive: true},
		{Name: "extra", Enabled: true, Capabilities: []string{"browser"}},
		{Name: "disabled", Capabilities: []string{"mobile"}},
	}
	server := startMesh(t, cfg, WithCapabilityProbes(nil, func(context.Context) protocol.DeviceCapabilities {
		return protocol.DeviceCapabilities{}
	}))
	snapshot, err := gitsync.PrepareSnapshot(source, true)
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(cfg.WorkspaceRoot, snapshot.RepoID)
	writeFixture(t, workspace, "node_modules/keep.txt", "cached dependency")

	var status hub.Status
	request(t, server, cfg.Token, http.MethodGet, "/api/status", nil, http.StatusOK, &status)
	if !slices.Equal(status.Nodes[0].Capabilities, []string{"shell", "codex", "browser"}) || len(status.Nodes[0].Plugins) != 2 {
		t.Fatalf("capabilities or plugin list: %+v", status.Nodes[0])
	}

	input := protocol.SyncRequest{RepoPath: source, IncludeOverlay: true, Selector: protocol.ScheduleSelector{TargetNode: cfg.NodeID}}
	var synced [2]protocol.JobRecord
	for i := range synced {
		request(t, server, cfg.Token, http.MethodPost, "/api/sync", input, http.StatusAccepted, &synced[i])
		synced[i] = waitResult(t, server, cfg.Token, synced[i].JobID)
		result := synced[i]
		if result.Status != protocol.Succeeded || result.Sync == nil || result.Sync.HEAD != snapshot.HEAD ||
			result.Sync.SnapshotHash != snapshot.SnapshotHash || result.Sync.Unchanged != (i == 1) {
			t.Fatalf("unexpected sync result: %+v, sync %+v", result, result.Sync)
		}
	}

	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	step := func(name, action string) protocol.PipelineStep {
		return protocol.PipelineStep{
			Name: name, Command: bin, Args: []string{"-test.run=^TestMilestoneTwoStepProcess$"},
			Env: map[string]string{"BANYAN_M2_STEP": action},
		}
	}
	var dispatched protocol.JobRecord
	request(t, server, cfg.Token, http.MethodPost, "/api/jobs/pipeline", protocol.PipelineRequest{
		RepoPath: source, IncludeOverlay: true, Selector: protocol.ScheduleSelector{RequireCaps: []string{"browser"}},
		Steps: []protocol.PipelineStep{step("verify overlay", "verify"), step("failing test", "fail"), step("must not run", "forbidden")},
	}, http.StatusAccepted, &dispatched)
	result := waitResult(t, server, cfg.Token, dispatched.JobID)
	if result.Status != protocol.Failed || result.ExitCode != 7 || result.NodeID != cfg.NodeID || !result.Request.GUIExclusive ||
		result.Sync == nil || !result.Sync.Unchanged ||
		len(result.Steps) != 2 || result.Steps[0].Status != protocol.Succeeded || result.Steps[1].Status != protocol.Failed ||
		!slices.Contains(result.ErrorHighlights, "error: pipeline fixture failed") ||
		strings.Contains(result.Summary, "\x1b") || result.ReturnedBytes > 4096 || result.SavedBytes == 0 {
		t.Fatalf("unexpected pipeline result: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(workspace, "third-step.txt")); !os.IsNotExist(err) {
		t.Fatalf("third step executed: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(workspace, "node_modules", "keep.txt")); err != nil || string(got) != "cached dependency" {
		t.Fatalf("ignored cache changed: %q %v", got, err)
	}
	path := "/api/artifacts/" + cfg.NodeID + "/" + result.ArtifactID
	var artifact protocol.ReadArtifactResponse
	request(t, server, cfg.Token, http.MethodGet, path+"?offset=2&limit=1&grep="+url.QueryEscape("pipeline fixture failed|last diagnostic"), nil, http.StatusOK, &artifact)
	if artifact.TotalLines < 200 || !artifact.Truncated || len(artifact.Lines) != 1 ||
		!strings.Contains(artifact.Lines[0], "\x1b[31merror: pipeline fixture failed\x1b[0m") {
		t.Fatalf("unexpected raw artifact slice: %+v", artifact)
	}
	request(t, server, cfg.Token, http.MethodGet, path+"?offset=0", nil, http.StatusBadRequest, nil)
	request(t, server, cfg.Token, http.MethodGet, "/api/artifacts/"+cfg.NodeID+"/missing", nil, http.StatusNotFound, nil)

	var jobs []protocol.JobRecord
	request(t, server, cfg.Token, http.MethodGet, "/api/jobs", nil, http.StatusOK, &jobs)
	if len(jobs) != 3 || jobs[0].Request.Kind != protocol.Pipeline {
		t.Fatalf("pipeline should create one job: %+v", jobs)
	}
	raw, err := os.Stat(filepath.Join(cfg.DataDir, "artifacts", result.ArtifactID+".log"))
	if err != nil || uint64(raw.Size()) != result.RawBytes {
		t.Fatalf("persisted raw log size differs from result: %v", err)
	}
	request(t, server, cfg.Token, http.MethodGet, "/api/status", nil, http.StatusOK, &status)
	var stats hub.JobStats
	for _, job := range jobs {
		stats.TotalRawBytes += job.RawBytes
		stats.TotalReturnedBytes += job.ReturnedBytes
		stats.TotalSavedBytes += job.SavedBytes
	}
	if status.Stats != stats || stats.TotalSavedBytes == 0 {
		t.Fatalf("aggregate byte accounting differs: got %+v, want %+v", status.Stats, stats)
	}
}

func TestConcurrentSameRepoJobsUseIsolatedWorktrees(t *testing.T) {
	source := integrationRepo(t)
	writeFixture(t, source, "base.txt", "dirty source should not transfer\n")
	writeFixture(t, source, "source-only.txt", "not part of clean HEAD")
	cfg := integrationConfig(t)
	cfg.MaxWorktreesPerRepo = 1
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg.CodexBin = exe
	cfg.CodexArgs = []string{"--mock-default"}
	control := t.TempDir()
	t.Setenv("BANYAN_M2_CODEX_CONTROL", control)
	server := startMesh(t, cfg)
	input := protocol.RemoteCodexRequest{
		RepoPath: source, Prompt: "make a mock change", TimeoutSec: 45, ExtraArgs: []string{"--mock-argument"},
	}
	startWriter := func() protocol.JobRecord {
		t.Helper()
		var job protocol.JobRecord
		request(t, server, cfg.Token, http.MethodPost, "/api/jobs/codex", input, http.StatusAccepted, &job)
		await(t, "mock Codex holds its checkout lease for "+job.JobID, func() bool {
			branch, err := os.ReadFile(filepath.Join(control, job.JobID+".ready"))
			return err == nil && string(branch) == "banyan/"+job.JobID
		})
		return job
	}
	first, second := startWriter(), startWriter()
	var blocked protocol.JobRecord
	request(t, server, cfg.Token, http.MethodPost, "/api/jobs/codex", input, http.StatusAccepted, &blocked)
	blocked = waitResult(t, server, cfg.Token, blocked.JobID)
	if blocked.Status != protocol.Failed || !strings.Contains(blocked.Summary, "workspace is busy") {
		t.Fatalf("concurrent write result: %+v", blocked)
	}
	finishWriter := func(job protocol.JobRecord, otherID string) {
		t.Helper()
		writeFixture(t, control, job.JobID+".gate", "go")
		job = waitResult(t, server, cfg.Token, job.JobID)
		if job.Status != protocol.Succeeded || job.Agent != "codex" || job.Sync == nil || job.Sync.Branch != "banyan/"+job.JobID ||
			job.ArtifactID != job.JobID || !strings.Contains(job.Summary, "mock Codex finished") ||
			!slices.Equal(job.ChangedFiles, []string{"base.txt", "worker.txt"}) ||
			!strings.Contains(job.DiffPatch, "+committed by mock "+job.JobID) || !strings.Contains(job.DiffPatch, "+untracked by mock") ||
			strings.Contains(job.DiffPatch, otherID) || strings.Contains(job.DiffPatch, "dirty source") || job.ReturnedBytes > 4096 {
			t.Fatalf("remote Codex result: %+v", job)
		}
	}
	finishWriter(second, first.JobID)
	var pipeline protocol.JobRecord
	request(t, server, cfg.Token, http.MethodPost, "/api/jobs/pipeline", protocol.PipelineRequest{
		RepoPath: source, IncludeOverlay: true, Steps: []protocol.PipelineStep{{
			Command: exe, Args: []string{"-test.run=^TestMilestoneTwoStepProcess$"},
			Env: map[string]string{"BANYAN_M2_STEP": "worktree-overlay"},
		}},
	}, http.StatusAccepted, &pipeline)
	pipeline = waitResult(t, server, cfg.Token, pipeline.JobID)
	if pipeline.Status != protocol.Succeeded || pipeline.Sync == nil || pipeline.Sync.Branch != "" || len(pipeline.Steps) != 1 {
		t.Fatalf("pipeline while a write job held the primary checkout: %+v", pipeline)
	}
	finishWriter(first, second.JobID)
	if got, err := os.ReadFile(filepath.Join(source, "base.txt")); err != nil || string(got) != "dirty source should not transfer\n" {
		t.Fatalf("source repo was changed: %q %v", got, err)
	}
}

func TestWorkerRejectsNegativeWorktreeCount(t *testing.T) {
	cfg := integrationConfig(t)
	cfg.MaxWorktreesPerRepo = -1
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "max_worktrees_per_repo") {
		t.Fatalf("negative worktree count: %v", err)
	}
}

func TestJobOutputLiveBatchesPreserveDiskLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	node := &Worker{logCh: make(chan protocol.JobLogPayload, 128)}
	node.logConnected.Store(true)
	output := &jobOutput{file: file, jobID: "live-test", offerLog: node.offerLog}
	write := func(data []byte, stderr bool) {
		t.Helper()
		if n, err := output.write(data, stderr); err != nil || n != len(data) {
			t.Fatalf("log write = %d, %v", n, err)
		}
	}
	prefix := bytes.Repeat([]byte{'x'}, liveLogBatchBytes-1)
	runeBytes := []byte("林")
	write(append(bytes.Clone(prefix), runeBytes[0]), false)
	write(runeBytes[1:], false)
	invalid := bytes.Repeat([]byte{0xff, 'y'}, liveLogBatchBytes/2)
	write(invalid, true)
	output.flushLive(true)
	var streamed strings.Builder
	for seq := uint64(1); len(node.logCh) > 0; seq++ {
		chunk := <-node.logCh
		if chunk.Seq != seq || chunk.JobID != "live-test" || !utf8.ValidString(chunk.Chunk) || len(chunk.Chunk) > protocol.MaxJobLogChunkBytes {
			t.Fatalf("invalid log frame %d with %d bytes", chunk.Seq, len(chunk.Chunk))
		}
		streamed.WriteString(chunk.Chunk)
	}
	if want := string(prefix) + string(runeBytes) + strings.ToValidUTF8(string(invalid), "\uFFFD"); streamed.String() != want {
		t.Fatal("live batching changed valid bytes or split a UTF-8 rune")
	}
	for range cap(node.logCh) {
		node.offerLog(protocol.JobLogPayload{})
	}
	write([]byte("queue full\n"), false)
	output.flushLive(true)
	if len(node.logCh) != cap(node.logCh) {
		t.Fatal("a full queue should drop new chunks")
	}
	node.logConnected.Store(false)
	<-node.logCh
	write([]byte("disconnected\n"), true)
	output.flushLive(true)
	if len(node.logCh) != cap(node.logCh)-1 {
		t.Fatal("a disconnected worker should drop new chunks")
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	want := bytes.Join([][]byte{prefix, runeBytes, invalid, []byte("queue full\ndisconnected\n")}, nil)
	if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, want) {
		t.Fatalf("disk log changed: %d bytes, %v", len(raw), err)
	}
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "exec" && os.Getenv("BANYAN_M2_CODEX_CONTROL") != "" {
		if err := runMockCodex(); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runMockCodex() error {
	if !slices.Equal(os.Args[1:], []string{"exec", "-s", "workspace-write", "--mock-default", "--mock-argument", "make a mock change"}) {
		return fmt.Errorf("wrong mock Codex args %v", os.Args[1:])
	}
	branch, err := fixtureGit(".", "branch", "--show-current")
	if err != nil || !strings.HasPrefix(branch, "banyan/") {
		return fmt.Errorf("wrong branch %q (%v)", branch, err)
	}
	data, err := os.ReadFile("base.txt")
	if err != nil || string(data) != "clean base\n" {
		return fmt.Errorf("dirty tracked overlay in write job: %q (%v)", data, err)
	}
	if _, err := os.Stat("source-only.txt"); !os.IsNotExist(err) {
		return fmt.Errorf("untracked source overlay leaked into write job (%v)", err)
	}
	if _, err := os.Stat("worker.txt"); !os.IsNotExist(err) {
		return fmt.Errorf("previous job's untracked file leaked into write job (%v)", err)
	}
	id := strings.TrimPrefix(branch, "banyan/")
	control := os.Getenv("BANYAN_M2_CODEX_CONTROL")
	if err := os.WriteFile(filepath.Join(control, id+".ready"), []byte(branch), 0o600); err != nil {
		return err
	}
	fmt.Println("mock Codex started")
	gate := filepath.Join(control, id+".gate")
	for deadline := time.Now().Add(30 * time.Second); ; {
		if _, err := os.Stat(gate); err == nil {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("mock gate timed out")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err := os.WriteFile("base.txt", []byte("committed by mock "+id+"\n"), 0o600); err != nil {
		return err
	}
	if _, err := fixtureGit(".", "commit", "-am", "mock committed change"); err != nil {
		return err
	}
	if err := os.WriteFile("worker.txt", []byte("untracked by mock\n"), 0o600); err != nil {
		return err
	}
	fmt.Println("mock Codex finished")
	return nil
}

func TestJobWaitDelayDanglingStdio(t *testing.T) {
	cfg := integrationConfig(t)
	server := startMesh(t, cfg)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	req := protocol.JobRequest{
		Command:    exe,
		Args:       []string{"-test.run=^TestMilestoneTwoStepProcess$"},
		Env:        map[string]string{"BANYAN_M2_STEP": "dangling-parent", "BANYAN_M2_SELF": exe},
		TimeoutSec: 15,
	}
	var accepted protocol.JobRecord
	request(t, server, cfg.Token, http.MethodPost, "/api/jobs/run", req, http.StatusAccepted, &accepted)
	result := waitResult(t, server, cfg.Token, accepted.JobID)
	if result.Status != protocol.Failed || result.FailureReason != "dangling_stdio" || result.RecoveryHint == "" ||
		result.RawExitCode == nil || *result.RawExitCode != 0 || result.ExitCode == 0 ||
		!strings.Contains(strings.ToLower(result.Summary), "waitdelay") {
		t.Fatalf("unexpected dangling stdio result: %+v", result.JobResult)
	}
}

func TestMilestoneTwoStepProcess(t *testing.T) {
	switch os.Getenv("BANYAN_M2_STEP") {
	case "dangling-parent":
		child := exec.Command(os.Getenv("BANYAN_M2_SELF"), "-test.run=^TestMilestoneTwoStepProcess$")
		child.Env = append(os.Environ(), "BANYAN_M2_STEP=dangling-child")
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	case "dangling-child":
		time.Sleep(15 * time.Second)
	case "slow":
		time.Sleep(15 * time.Second)
	case "verify":
		for name, want := range map[string]string{
			"base.txt": "dirty source\n", "overlay.txt": "untracked input\n",
			"node_modules/keep.txt": "cached dependency",
		} {
			got, err := os.ReadFile(filepath.FromSlash(name))
			if err != nil || string(got) != want {
				t.Fatalf("unexpected workspace file %s: %q %v", name, got, err)
			}
		}
		fmt.Println("workspace verified")
	case "worktree-overlay":
		for name, want := range map[string]string{"base.txt": "dirty source should not transfer\n", "source-only.txt": "not part of clean HEAD"} {
			got, err := os.ReadFile(name)
			if err != nil || string(got) != want {
				t.Fatalf("unexpected overlay file %s: %q %v", name, got, err)
			}
		}
		if _, err := os.Stat("worker.txt"); !os.IsNotExist(err) {
			t.Fatalf("previous writer's file leaked into the overlay: %v", err)
		}
	case "fail":
		for i := range 220 {
			if i == 100 {
				fmt.Println("\x1b[31merror: pipeline fixture failed\x1b[0m")
			}
			fmt.Printf("trace %d %s\n", i, strings.Repeat("x", 70))
		}
		fmt.Println("last diagnostic")
		os.Exit(7)
	case "forbidden":
		if err := os.WriteFile("third-step.txt", []byte("unexpected"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func integrationConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Defaults()
	cfg.Token, cfg.NodeID, cfg.NodeName = "milestone-two-integration", "m2-runner", "Milestone Two Runner"
	cfg.Role, cfg.Labels, cfg.HeartbeatIntervalMS = protocol.Runner, nil, 60
	cfg.DataDir, cfg.WorkspaceRoot = t.TempDir(), t.TempDir()
	return cfg
}

func startMesh(t *testing.T, cfg config.Config, options ...Option) *httptest.Server {
	t.Helper()
	hubCfg := cfg
	hubCfg.DataDir = t.TempDir()
	mesh, err := hub.New(hubCfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)
	cfg.HubURL = server.URL
	node, err := New(cfg, options...)
	if err != nil {
		t.Fatal(err)
	}
	node.collect = func() protocol.NodeMetrics { return protocol.NodeMetrics{InteractiveDesktopOK: true} }
	startWorker(t, node)
	await(t, "Milestone 2 worker registers", func() bool {
		nodes := mesh.Status().Nodes
		return len(nodes) == 1 && nodes[0].Online
	})
	return server
}

func waitResult(t *testing.T, server *httptest.Server, token, id string) protocol.JobRecord {
	t.Helper()
	var result protocol.JobRecord
	await(t, "terminal job "+id, func() bool {
		request(t, server, token, http.MethodGet, "/api/jobs/"+id, nil, http.StatusOK, &result)
		return result.Terminal()
	})
	return result
}

func integrationRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-b", "main"}, {"config", "core.autocrlf", "false"}} {
		if _, err := fixtureGit(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	writeFixture(t, dir, "base.txt", "clean base\n")
	writeFixture(t, dir, ".gitignore", "node_modules/\n.env.worker\n")
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-m", "integration base"}} {
		if _, err := fixtureGit(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func fixtureGit(dir string, args ...string) (string, error) {
	args = append([]string{"-c", "user.name=Banyan Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	raw, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %v failed (%w) %s", args, err, raw)
	}
	return strings.TrimSpace(string(raw)), nil
}

func writeFixture(t *testing.T, root, name, content string) {
	t.Helper()
	file := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestJobOutputEnforcesArtifactFileLimit(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "artifact-*")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	output := &jobOutput{
		file:      file,
		fileLimit: 100,
		cleaner:   logclean.NewStreamCleaner("cmd", 4096),
	}
	chunk := bytes.Repeat([]byte("a"), 80)
	if n, err := output.write(chunk, false); err != nil || n != len(chunk) {
		t.Fatalf("first write: %d, %v", n, err)
	}
	if n, err := output.write(chunk, false); err != nil || n != len(chunk) {
		t.Fatalf("second write: %d, %v", n, err)
	}
	if n, err := output.write(chunk, false); err != nil || n != len(chunk) {
		t.Fatalf("third write: %d, %v", n, err)
	}
	data, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	wantMarker := "\n[banyan: artifact log truncated at limit]\n"
	if !strings.HasSuffix(string(data), wantMarker) || len(data) != 100+len(wantMarker) {
		t.Fatalf("artifact size=%d content=%q", len(data), string(data))
	}
	if summary := output.cleaner.Finish(); summary.RawBytes != 240 {
		t.Fatalf("cleaner RawBytes=%d, want 240", summary.RawBytes)
	}
}
