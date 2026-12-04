package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lanmesh/internal/config"
	"lanmesh/internal/hub"
	"lanmesh/internal/protocol"
)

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
		Env:      map[string]string{"LANMESH_TEST_SLEEP": "1"},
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
	request(t, server, cfg.Token, http.MethodPost, "/api/jobs/run", jobRequest, http.StatusAccepted, &second)
	jobRequest.Selector.RequirePlugin = ""
	request(t, server, cfg.Token, http.MethodPost, "/api/jobs/run", jobRequest, http.StatusAccepted, &shell)
	await(t, "all jobs tracked with GUI busy", func() bool {
		metrics := mesh.Status().Nodes[0].Metrics
		return metrics.ActiveJobs == 3 && metrics.GUIBusy && hasStarted(shell.JobID)
	})
	if _, err := os.Stat(pathFor(second.JobID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("second GUI job began while the first held the desktop: %v", err)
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
		Env:      map[string]string{"LANMESH_TEST_SLEEP": "0"},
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

func TestCancellableJobProcess(t *testing.T) {
	if os.Getenv("LANMESH_TEST_SLEEP") != "1" {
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
