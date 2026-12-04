package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
)

func TestWorkerPrunesArtifactsOnStartup(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir, cfg.WorkspaceRoot = "retention-test", t.TempDir(), t.TempDir()
	for _, setInvalid := range []func(*config.Config){
		func(cfg *config.Config) { cfg.ArtifactRetentionDays = -1 },
		func(cfg *config.Config) { cfg.ArtifactMaxBytes = -1 },
		func(cfg *config.Config) { cfg.BranchRetentionDays = -1 },
		func(cfg *config.Config) { cfg.MaxBranchesPerRepo = -1 },
	} {
		invalid := cfg
		setInvalid(&invalid)
		if _, err := New(invalid); err == nil {
			t.Fatal("worker accepted a negative retention setting")
		}
	}
	endpoint := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(endpoint.Close)
	cfg.HubURL = endpoint.URL

	node, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"expired", "active-diff", "pending-image-1"} {
		if err := node.artifacts.SaveText(id, []byte("artifact")); err != nil {
			t.Fatal(err)
		}
		stale := time.Now().Add(-15 * 24 * time.Hour)
		if err := os.Chtimes(filepath.Join(cfg.DataDir, "artifacts", id+".log"), stale, stale); err != nil {
			t.Fatal(err)
		}
	}
	node.active["active"] = activeJob{}
	node.pending["pending"] = protocol.JobResult{}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan error, 1)
	go func() { done <- node.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("Run returned %v, want context canceled", err)
		}
	}()
	for {
		_, err := os.Stat(filepath.Join(cfg.DataDir, "artifacts", "expired.log"))
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("worker startup did not prune expired artifact")
		case <-time.After(10 * time.Millisecond):
		}
	}
	for _, id := range []string{"active-diff", "pending-image-1"} {
		file, err := node.artifacts.OpenText(id)
		if err != nil {
			t.Fatalf("protected artifact %s: %v", id, err)
		}
		file.Close()
	}
}

func TestRegistrationIncludesActiveAndPendingJobs(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir, cfg.WorkspaceRoot = "registration-test", t.TempDir(), t.TempDir()
	cfg.MaxConcurrentJobs = -1
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "max_concurrent_jobs") {
		t.Fatalf("negative max concurrency: %v", err)
	}
	cfg.MaxConcurrentJobs = 3
	node, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	node.collect = func() protocol.NodeMetrics {
		return protocol.NodeMetrics{CPUPercent: 25, ActiveJobs: 30}
	}
	empty := node.sampleRegistration()
	if empty.KnownJobs == nil || *empty.KnownJobs == nil || len(*empty.KnownJobs) != 0 || empty.MaxConcurrentJobs != 3 {
		t.Fatalf("fresh registration: %+v", empty)
	}
	active, pending := strings.Repeat("b", 32), strings.Repeat("a", 32)
	node.active[active] = activeJob{gui: true}
	node.guiRunning = true
	node.pending[active] = protocol.JobResult{JobID: active, Status: protocol.Succeeded}
	node.pending[pending] = protocol.JobResult{JobID: pending, Status: protocol.Succeeded}
	info := node.sampleRegistration()
	if info.KnownJobs == nil || !slices.Equal(*info.KnownJobs, []string{pending, active}) ||
		info.Metrics.ActiveJobs != 1 || !info.Metrics.GUIBusy || info.Metrics.CPUPercent != 25 {
		t.Fatalf("registration with jobs: %+v", info)
	}
}

func TestRegistrationEnvironment(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "environment-test", t.TempDir()
	cfg.WorkspaceRoot = filepath.Join(t.TempDir(), "workspace")
	otherRoot := t.TempDir()
	cfg.AllowedTransferRoots = []string{cfg.WorkspaceRoot, otherRoot, otherRoot}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	shells := []string{"bash", "sh", "zsh", "pwsh"}
	ext := ""
	if runtime.GOOS == "windows" {
		shells = []string{"pwsh", "powershell", "cmd", "bash"}
		ext = ".exe"
		t.Setenv("PATHEXT", ".EXE")
	}
	for _, name := range append(slices.Clone(shells), "git", "go", "uvx", "ego-browser", "custom-codex") {
		if err := os.WriteFile(filepath.Join(bin, name+ext), nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg.CodexBin = filepath.Join(bin, "custom-codex"+ext)
	node, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	env := node.info.Env
	if env == nil || env.WorkspaceRoot != cfg.WorkspaceRoot || env.Hostname != hostname ||
		!slices.Equal(env.AllowedTransferRoots, []string{cfg.WorkspaceRoot, otherRoot}) ||
		env.DefaultShell != shells[0] || !slices.Equal(env.Shells, shells) ||
		!slices.Equal(env.Tools, []string{"git", "go", "uvx", "ego-browser", "codex"}) {
		t.Fatalf("unexpected worker environment: %+v", env)
	}
}

func TestReadArtifactRPCTextAndUnknownKind(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir, cfg.WorkspaceRoot = "artifact-test", t.TempDir(), t.TempDir()
	node, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := node.artifacts.SaveText("log", []byte("marker\n")); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"", "text", "unknown"} {
		envelope, err := protocol.NewEnvelope(protocol.ReadArtifact, "request", cfg.NodeID, protocol.ReadArtifactRequest{Kind: kind, ArtifactID: "log"})
		if err != nil {
			t.Fatal(err)
		}
		replies := make(chan rpcReply, 1)
		node.reply(t.Context(), envelope, replies)
		reply := <-replies
		result := reply.payload.(protocol.ReadArtifactResponse)
		if reply.kind != protocol.ArtifactResult || result.ArtifactID != "log" || result.NotFound {
			t.Fatalf("artifact reply for kind %q: %+v", kind, reply)
		}
		if kind == "unknown" {
			if !strings.Contains(result.Error, "unknown artifact kind") {
				t.Fatalf("unknown artifact kind accepted: %+v", result)
			}
		} else if result.Error != "" || !slices.Equal(result.Lines, []string{"marker"}) {
			t.Fatalf("text artifact for kind %q: %+v", kind, result)
		}
	}
}

func TestKillSwitchCancelsOnlyGUIJobs(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "gui-integration-secret", t.TempDir()
	mesh, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)

	cfg.NodeID, cfg.NodeName, cfg.HubURL = "gui-runner", "Lab desktop", server.URL
	cfg.Role, cfg.Labels, cfg.HeartbeatIntervalMS = protocol.Runner, map[string]string{"gui": "dedicated"}, 50
	cfg.Plugins = []config.PluginConfig{
		{Name: "gui-tool", Enabled: true, Capabilities: []string{"desktop"}, GUIExclusive: true},
		{Name: "off", Capabilities: []string{"mobile"}, GUIExclusive: true},
	}
	worker, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	worker.collect = func() protocol.NodeMetrics { return protocol.NodeMetrics{InteractiveDesktopOK: true} }
	startWorker(t, worker)

	await(t, "interactive runner registers", func() bool {
		nodes := mesh.Status().Nodes
		return len(nodes) == 1 && nodes[0].Online && nodes[0].Metrics.InteractiveDesktopOK
	})
	node := mesh.Status().Nodes[0]
	if len(node.Plugins) != 1 || node.Plugins[0].Name != "gui-tool" {
		t.Fatalf("unexpected advertised plugins: %+v", node.Plugins)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	jobRequest := protocol.JobRequest{
		Command: executable, Args: []string{"-test.run=^TestCancellableJobProcess$"},
		Env:      map[string]string{"BANYAN_TEST_SLEEP": "1"},
		Selector: protocol.ScheduleSelector{TargetNode: node.Name, RequirePlugin: "gui-tool"},
	}
	pathFor := func(id string) string {
		return filepath.Join(cfg.DataDir, "artifacts", id+".log")
	}
	hasStarted := func(id string) bool {
		data, _ := os.ReadFile(pathFor(id))
		return strings.Contains(string(data), "job started")
	}
	var first, second, shell protocol.JobRecord
	request(t, server, cfg.Token, http.MethodPost, "/api/jobs/run", jobRequest, http.StatusAccepted, &first)
	await(t, "first GUI command starts", func() bool { return hasStarted(first.JobID) })
	jobRequest.Selector.RequirePlugin = ""
	jobRequest.GUIExclusive = true
	request(t, server, cfg.Token, http.MethodPost, "/api/jobs/run", jobRequest, http.StatusAccepted, &second)
	jobRequest.GUIExclusive = false
	request(t, server, cfg.Token, http.MethodPost, "/api/jobs/run", jobRequest, http.StatusAccepted, &shell)
	await(t, "all jobs tracked with GUI busy", func() bool {
		metrics := mesh.Status().Nodes[0].Metrics
		return metrics.ActiveJobs == 3 && metrics.GUIBusy && hasStarted(shell.JobID)
	})
	if _, err := os.Stat(pathFor(second.JobID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("second GUI job began while the first held the desktop: %v", err)
	}
	request(t, server, cfg.Token, http.MethodGet, "/api/jobs/"+second.JobID, nil, http.StatusOK, &second)
	if !second.Request.GUIExclusive || second.Status != protocol.Running || second.ArtifactID != second.JobID {
		t.Fatalf("missing live log ID for waiting GUI command: %+v", second)
	}
	artifactPath := "/api/artifacts/" + node.NodeID + "/" + second.JobID + "?tail=true"
	var artifact protocol.ReadArtifactResponse
	request(t, server, cfg.Token, http.MethodGet, artifactPath, nil, http.StatusOK, &artifact)
	if artifact.ArtifactID != second.JobID || artifact.Lines == nil || len(artifact.Lines) != 0 {
		t.Fatalf("expected an empty live log before GUI lock is acquired: %+v", artifact)
	}

	request(t, server, cfg.Token, http.MethodPost, "/api/kill-switch",
		map[string]any{"node_id": node.NodeID, "paused": true}, http.StatusOK, nil)
	await(t, "paused node cancels both GUI jobs", func() bool {
		var a, b protocol.JobRecord
		request(t, server, cfg.Token, http.MethodGet, "/api/jobs/"+first.JobID, nil, http.StatusOK, &a)
		request(t, server, cfg.Token, http.MethodGet, "/api/jobs/"+second.JobID, nil, http.StatusOK, &b)
		return a.Status == protocol.Cancelled && b.Status == protocol.Cancelled
	})
	if _, err := os.Stat(pathFor(second.JobID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled queued GUI job created an artifact: %v", err)
	}
	request(t, server, cfg.Token, http.MethodGet, artifactPath, nil, http.StatusNotFound, nil)
	request(t, server, cfg.Token, http.MethodGet, "/api/jobs/"+shell.JobID, nil, http.StatusOK, &shell)
	if shell.Status != protocol.Running || !mesh.Status().Nodes[0].Paused {
		t.Fatalf("paused node should retain running shell jobs: %+v", shell)
	}
	request(t, server, cfg.Token, http.MethodPost, "/api/jobs/run", jobRequest, http.StatusConflict, nil)
	request(t, server, cfg.Token, http.MethodPost, "/api/jobs/"+shell.JobID+"/cancel", nil, http.StatusOK, nil)
	await(t, "explicit cancellation stops shell job", func() bool {
		request(t, server, cfg.Token, http.MethodGet, "/api/jobs/"+shell.JobID, nil, http.StatusOK, &shell)
		return shell.Status == protocol.Cancelled
	})
	request(t, server, cfg.Token, http.MethodPost, "/api/kill-switch",
		map[string]any{"node_id": node.NodeID, "paused": false}, http.StatusOK, nil)
	if mesh.Status().Nodes[0].Paused {
		t.Fatal("node still paused")
	}
}

func TestHubOffloadsBusyWorkstationToRunner(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "offload-secret", t.TempDir()
	mesh, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)
	cfg.HubURL, cfg.HeartbeatIntervalMS = server.URL, 50

	launch := func(id, role string, cpu float64) string {
		t.Helper()
		cfg.NodeID, cfg.Role, cfg.DataDir = id, role, t.TempDir()
		node, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		node.collect = func() protocol.NodeMetrics {
			return protocol.NodeMetrics{CPUPercent: cpu, MemFreeMB: 8192}
		}
		startWorker(t, node)
		return cfg.DataDir
	}
	workstationDir := launch("dev", protocol.Workstation, 56)
	runnerDir := launch("runner", protocol.Runner, 100)
	await(t, "both workers register", func() bool {
		nodes := mesh.Status().Nodes
		return len(nodes) == 2 && nodes[0].Online && nodes[1].Online
	})

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var job protocol.JobRecord
	request(t, server, cfg.Token, http.MethodPost, "/api/jobs/run", protocol.JobRequest{
		Command: executable, Args: []string{"-test.run=^TestCancellableJobProcess$"},
		Env:      map[string]string{"BANYAN_TEST_SLEEP": "0"},
		Selector: protocol.ScheduleSelector{Strategy: protocol.LeastLoaded, RequireCaps: []string{"shell"}},
	}, http.StatusAccepted, &job)
	if job.NodeID != "runner" {
		t.Fatalf("expected offloading to runner, got %q", job.NodeID)
	}
	await(t, "offloaded command finishes", func() bool {
		request(t, server, cfg.Token, http.MethodGet, "/api/jobs/"+job.JobID, nil, http.StatusOK, &job)
		return job.Terminal()
	})
	logFile := filepath.Join("artifacts", job.JobID+".log")
	if data, err := os.ReadFile(filepath.Join(runnerDir, logFile)); err != nil || !strings.Contains(string(data), "PASS") || job.Status != protocol.Succeeded {
		t.Fatalf("runner output %q, error %v, result %+v", data, err, job)
	}
	if _, err := os.Stat(filepath.Join(workstationDir, logFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected workstation artifact: %v", err)
	}
}

func TestWorkerChecksDesktopAgainBeforeLaunch(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir, cfg.Role = "token", t.TempDir(), protocol.Runner
	cfg.Labels = nil
	worker, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	worker.collect = func() protocol.NodeMetrics { return protocol.NodeMetrics{DesktopWarning: "locked"} }
	job := protocol.JobRequest{JobID: "0123456789abcdef0123456789abcdef", Command: "unused", Kind: protocol.Command, GUIExclusive: true}
	result := worker.execute(t.Context(), job)
	if result.Status != protocol.Failed || !strings.Contains(result.Summary, "locked") || result.ArtifactID != "" {
		t.Fatalf("locked desktop result: %+v", result)
	}
	worker.info.Role = protocol.Workstation
	worker.collect = func() protocol.NodeMetrics { return protocol.NodeMetrics{InteractiveDesktopOK: true} }
	result = worker.execute(t.Context(), job)
	if result.Status != protocol.Failed || !strings.Contains(result.Summary, "protection") || result.ArtifactID != "" {
		t.Fatalf("workstation desktop result: %+v", result)
	}
}

func TestProbeReadyOnWorker(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "probe-test", t.TempDir()
	mesh, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)
	cfg.HubURL, cfg.NodeID, cfg.Role = server.URL, "probe-worker", protocol.Runner
	cfg.DataDir, cfg.WorkspaceRoot = t.TempDir(), t.TempDir()
	node, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	startWorker(t, node)
	await(t, "worker to register", func() bool { return mesh.IsNodeOnline(cfg.NodeID) })

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	var job protocol.JobRecord
	request(t, server, cfg.Token, http.MethodPost, "/api/jobs/run", protocol.JobRequest{
		Command: exe, Args: []string{"-test.run=^TestCancellableJobProcess$"},
		Env: map[string]string{"BANYAN_TEST_SLEEP": "1"},
	}, http.StatusAccepted, &job)
	path := "/api/jobs/" + job.JobID
	await(t, "command to run", func() bool {
		request(t, server, cfg.Token, http.MethodGet, path, nil, http.StatusOK, &job)
		return job.Status == protocol.Running
	})

	var ready protocol.JobRecord
	request(t, server, cfg.Token, http.MethodGet, fmt.Sprintf("%s/wait?wait_for_port=%d&timeout_sec=15", path, port), nil, http.StatusOK, &ready)
	if ready.Ready == nil || !*ready.Ready || ready.ReadyPort != port || ready.Terminal() {
		t.Fatalf("port readiness = %+v", ready)
	}
	var stored protocol.JobRecord
	request(t, server, cfg.Token, http.MethodGet, path, nil, http.StatusOK, &stored)
	if stored.Ready != nil || stored.ReadyPort != 0 || stored.LiveTail != "" {
		t.Fatalf("readiness leaked into job details: %+v", stored)
	}
}

func TestProbeReadyValidationAndEndedJob(t *testing.T) {
	node := &Worker{}
	const id = "0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		id      string
		port    int
		timeout int
		want    string
	}{
		{"../bad", 80, 1, "job_id"},
		{id, 0, 1, "port"},
		{id, 65536, 1, "port"},
		{id, 80, 0, "timeout_sec"},
		{id, 80, 121, "timeout_sec"},
		{id, 80, 15, ""},
	} {
		payload := protocol.ProbeReadyRequest{JobID: tc.id, Port: tc.port, TimeoutSec: tc.timeout}
		envelope, err := protocol.NewEnvelope(protocol.ProbeReady, "probe-id", "", payload)
		if err != nil {
			t.Fatal(err)
		}
		replies := make(chan rpcReply, 1)
		node.reply(t.Context(), envelope, replies)
		reply := <-replies
		got := reply.payload.(protocol.ProbeReadyResponse)
		if reply.kind != protocol.ProbeReadyResult || reply.id != "probe-id" || got.JobID != tc.id || got.Ready ||
			got.JobEnded != (tc.want == "") || (tc.want != "" && !strings.Contains(got.Error, tc.want)) ||
			(tc.want == "" && got.Error != "") {
			t.Errorf("probe %+v returned %+v", payload, reply)
		}
	}
}

func TestCancellableJobProcess(t *testing.T) {
	if os.Getenv("BANYAN_TEST_SLEEP") != "1" {
		return
	}
	fmt.Println("job started")
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func startWorker(t *testing.T, node *Worker) {
	t.Helper()
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- node.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("worker shutdown: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("worker shutdown timed out")
		}
	})
}

func await(t *testing.T, description string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if ready() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func request(t *testing.T, server *httptest.Server, token, method, path string, input any, status int, output any) {
	t.Helper()
	var body bytes.Buffer
	if input != nil {
		if err := json.NewEncoder(&body).Encode(input); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, server.URL+path, &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != status {
		var raw json.RawMessage
		_ = json.NewDecoder(response.Body).Decode(&raw)
		t.Fatalf("%s %s = %d, want %d: %s", method, path, response.StatusCode, status, raw)
	}
	if output != nil {
		if err := json.NewDecoder(response.Body).Decode(output); err != nil {
			t.Fatal(err)
		}
	}
}
