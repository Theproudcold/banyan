package hub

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
	"sync/atomic"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/worker"
	"banyan/internal/ws"
)

func TestSelectNodeGUIProtection(t *testing.T) {
	desktop := protocol.NodeMetrics{InteractiveDesktopOK: true}
	plugin := protocol.PluginSummary{Name: "visual-tool", GUIExclusive: true}
	nodes := []protocol.NodeInfo{
		{NodeID: "dev", Role: protocol.Workstation, Online: true, Capabilities: []string{"gui"}, Plugins: []protocol.PluginSummary{plugin}, Metrics: desktop},
		{NodeID: "protected", Role: protocol.Runner, Online: true, Capabilities: []string{"gui"}, Plugins: []protocol.PluginSummary{plugin}, Metrics: desktop, Labels: map[string]string{"gui": "protected"}},
		{NodeID: "headless", Role: protocol.Server, Online: true, Capabilities: []string{"gui"}, Plugins: []protocol.PluginSummary{plugin}, Metrics: protocol.NodeMetrics{DesktopWarning: "screen is locked"}},
		{NodeID: "gui", Name: "Lab desktop", Role: protocol.Runner, Online: true, Capabilities: []string{"gui"}, Plugins: []protocol.PluginSummary{plugin}, Metrics: desktop},
	}
	for _, selector := range []protocol.ScheduleSelector{{RequireCaps: []string{"gui"}}, {RequirePlugin: plugin.Name}} {
		got, err := SelectNode(nodes, selector)
		if err != nil || got.NodeID != "gui" {
			t.Fatalf("expected GUI runner, got %q, %v", got.NodeID, err)
		}
		for _, rejected := range nodes[:3] {
			selector.TargetNode = rejected.NodeID
			if _, err := SelectNode(nodes, selector); err == nil || !strings.Contains(strings.ToLower(err.Error()), "desktop") {
				t.Fatalf("expected GUI protection for explicit target %s, got %v", rejected.NodeID, err)
			}
		}
		selector.TargetNode = "Lab desktop"
		if got, err := SelectNode(nodes, selector); err != nil || got.NodeID != "gui" {
			t.Fatalf("explicit target by name: %+v, %v", got, err)
		}
		selector.TargetNode = "auto"
		for _, offline := range []bool{false, true} {
			nodes[3].Online, nodes[3].Paused = !offline, !offline
			if _, err := SelectNode(nodes, selector); err == nil || !strings.Contains(err.Error(), "no eligible GUI node") || !strings.Contains(err.Error(), "screen is locked") {
				t.Fatalf("expected descriptive GUI scheduling error, got %v", err)
			}
		}
		nodes[3].Online, nodes[3].Paused = true, false
	}
}

func TestSelectNodeCPUAndMemoryOffload(t *testing.T) {
	dev := protocol.NodeInfo{
		NodeID: "dev", Role: protocol.Workstation, Online: true, Capabilities: []string{"shell"},
		WorkstationMaxCPU: 55, WorkstationMinFreeMemMB: 4096,
		Metrics: protocol.NodeMetrics{CPUPercent: 56, MemFreeMB: 8000},
	}
	runner := protocol.NodeInfo{
		NodeID: "runner", Role: protocol.Runner, Online: true, Capabilities: []string{"shell"},
		Metrics: protocol.NodeMetrics{CPUPercent: 98, ActiveJobs: 10},
	}
	nodes := []protocol.NodeInfo{dev, runner}
	expect := func(selector protocol.ScheduleSelector, id string) {
		t.Helper()
		got, err := SelectNode(nodes, selector)
		if err != nil || got.NodeID != id {
			t.Fatalf("expected %q for %+v, got %q (%v)", id, selector, got.NodeID, err)
		}
	}
	expect(protocol.ScheduleSelector{RequireCaps: []string{"shell"}}, "runner")
	expect(protocol.ScheduleSelector{TargetNode: "dev"}, "dev")
	nodes[0].Metrics.CPUPercent, nodes[0].Metrics.MemFreeMB = 2, 4095
	expect(protocol.ScheduleSelector{}, "runner")
	nodes[0].Metrics.MemFreeMB = 4096
	expect(protocol.ScheduleSelector{Strategy: protocol.LeastLoaded}, "dev")
	expect(protocol.ScheduleSelector{Strategy: protocol.PreferNonWorkstation}, "runner")
	nodes[1].Metrics = protocol.NodeMetrics{CPUPercent: 75}
	expect(protocol.ScheduleSelector{}, "runner")
	nodes[0].Metrics.CPUPercent, nodes[1].Paused = 75, true
	expect(protocol.ScheduleSelector{}, "dev")
}

func TestWorkerReconnectPersistsCommandAndResult(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "integration-secret", t.TempDir()
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var disconnect atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if disconnect.Load() && r.URL.Path == "/ws/worker" {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		mesh.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)

	response, err := server.Client().Get(server.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d", response.StatusCode)
	}
	var status Status
	apiRequest(t, server, "", http.MethodGet, "/api/status?token="+cfg.Token, nil, http.StatusUnauthorized, nil)
	apiRequest(t, server, cfg.Token, http.MethodGet, "/api/status", nil, http.StatusOK, &status)
	workerCfg := cfg
	workerCfg.HubURL, workerCfg.NodeID, workerCfg.HeartbeatIntervalMS = server.URL, "reconnecting-worker", 50
	client, err := worker.New(workerCfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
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
	waitUntil(t, "worker registered", func() bool {
		nodes := mesh.Status().Nodes
		return len(nodes) == 1 && nodes[0].Online
	})
	registered := mesh.Status().Nodes[0].LastSeen
	waitUntil(t, "heartbeat updates last seen", func() bool {
		return mesh.Status().Nodes[0].LastSeen.After(registered)
	})

	var rejected map[string]string
	apiRequest(t, server, cfg.Token, http.MethodPost, "/api/jobs/run", protocol.JobRequest{
		Command: "unused", GUIExclusive: true, Selector: protocol.ScheduleSelector{TargetNode: workerCfg.NodeID},
	}, http.StatusConflict, &rejected)
	if !strings.Contains(rejected["error"], "workstation desktop protection") {
		t.Fatalf("unexpected GUI protection response: %v", rejected)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(cfg.DataDir, "finish")
	var job protocol.JobRecord
	apiRequest(t, server, cfg.Token, http.MethodPost, "/api/jobs/run", protocol.JobRequest{
		Command: executable, Args: []string{"-test.run=^TestReconnectJobProcess$"},
		Env: map[string]string{"BANYAN_TEST_GATE": gate},
	}, http.StatusAccepted, &job)
	artifact := filepath.Join(cfg.DataDir, "artifacts", job.JobID+".log")
	waitUntil(t, "command running and writing logs", func() bool {
		current, _ := mesh.store.Get(job.JobID)
		raw, _ := os.ReadFile(artifact)
		return current.Status == protocol.Running && strings.Contains(string(raw), "job started")
	})
	disconnect.Store(true)
	mesh.mu.Lock()
	_ = mesh.workers[workerCfg.NodeID].conn.Close()
	mesh.mu.Unlock()
	waitUntil(t, "disconnected worker is offline", func() bool {
		return !mesh.Status().Nodes[0].Online
	})
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "command finishes without WebSocket", func() bool {
		raw, _ := os.ReadFile(artifact)
		return strings.Contains(string(raw), "job finished") && strings.Contains(string(raw), "stderr marker")
	})
	if current, _ := mesh.store.Get(job.JobID); current.Status != protocol.Running {
		t.Fatalf("hub received result while disconnected: %+v", current)
	}
	disconnect.Store(false)
	waitUntil(t, "reconnected worker delivers result", func() bool {
		current, _ := mesh.store.Get(job.JobID)
		return current.Terminal() && mesh.Status().Nodes[0].Online
	})

	var finished protocol.JobRecord
	apiRequest(t, server, cfg.Token, http.MethodGet, "/api/jobs/"+job.JobID, nil, http.StatusOK, &finished)
	raw, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatal(err)
	}
	if finished.Status != protocol.Succeeded || finished.ExitCode != 0 ||
		finished.ArtifactID != job.JobID || finished.NodeID != workerCfg.NodeID ||
		finished.RawBytes != uint64(len(raw)) || finished.SavedBytes == 0 ||
		finished.ReturnedBytes+finished.SavedBytes != finished.RawBytes ||
		len(finished.ErrorHighlights) != 1 || finished.ErrorHighlights[0] != "stderr marker" ||
		strings.Count(string(raw), "job started") != 1 {
		t.Fatalf("unexpected result: %+v", finished)
	}
	var jobs []protocol.JobRecord
	apiRequest(t, server, cfg.Token, http.MethodGet, "/api/jobs", nil, http.StatusOK, &jobs)
	if len(jobs) != 1 || jobs[0].JobID != job.JobID {
		t.Fatalf("unexpected job list: %+v", jobs)
	}
	reopened, err := OpenJobStore(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	persisted, ok := reopened.Get(job.JobID)
	if !ok || persisted.Status != protocol.Succeeded || reopened.Stats() != (JobStats{finished.RawBytes, finished.ReturnedBytes, finished.SavedBytes}) {
		t.Fatalf("unexpected persisted job or stats: %+v %+v", persisted, reopened.Stats())
	}

	apiRequest(t, server, cfg.Token, http.MethodPost, "/api/kill-switch", map[string]bool{"paused": true}, http.StatusOK, &status)
	if !status.GlobalPaused || !status.Nodes[0].Paused {
		t.Fatalf("global pause not in status: %+v", status)
	}
	apiRequest(t, server, cfg.Token, http.MethodPost, "/api/jobs/run", protocol.JobRequest{
		Command: executable,
	}, http.StatusConflict, nil)
	apiRequest(t, server, cfg.Token, http.MethodPost, "/api/kill-switch", map[string]bool{"paused": false}, http.StatusOK, &status)
	if status.GlobalPaused || status.Nodes[0].Paused {
		t.Fatalf("unpause not in status: %+v", status)
	}
}

func TestHeartbeatTimeout(t *testing.T) {
	t.Parallel()
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "timeout-secret", t.TempDir()
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mesh.workerTimeout = time.Second
	server := httptest.NewServer(mesh)
	defer server.Close()
	defer mesh.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	address := "ws" + strings.TrimPrefix(server.URL, "http") + "/ws/worker"
	if conn, err := ws.Dial(ctx, address, nil); conn != nil || err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected WebSocket authorization rejection, got %v %v", conn, err)
	}
	if conn, err := ws.Dial(ctx, address+"?token="+cfg.Token, nil); conn != nil || err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("query token should not authorize a WebSocket, got %v %v", conn, err)
	}
	conn, err := ws.Dial(ctx, address, http.Header{"Authorization": {"Bearer " + cfg.Token}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	node := protocol.NodeInfo{NodeID: "silent", Role: protocol.Runner}
	message, err := protocol.NewEnvelope(protocol.Register, "", node.NodeID, node)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteText(raw); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(4 * time.Second))
	ack, err := readEnvelope(conn)
	if err != nil || ack.Type != protocol.RegisterAck {
		t.Fatalf("register acknowledgement: %+v, %v", ack, err)
	}
	if !mesh.Status().Nodes[0].Online {
		t.Fatal("node was not marked online")
	}
	firstSeen := mesh.Status().Nodes[0].LastSeen
	time.Sleep(500 * time.Millisecond)
	// A valid job frame must renew the lease even if heartbeats are delayed.
	jobID := requestID()
	message, err = protocol.NewEnvelope(protocol.JobAckMessage, jobID, node.NodeID, protocol.JobAck{JobID: jobID})
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteText(raw); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "job acknowledgement updates last seen", func() bool {
		return mesh.Status().Nodes[0].LastSeen.After(firstSeen)
	})
	time.Sleep(time.Until(firstSeen.Add(mesh.workerTimeout + 100*time.Millisecond)))
	if !mesh.Status().Nodes[0].Online {
		t.Fatal("node expired at the original deadline despite the job frame")
	}
	if _, err := conn.ReadText(); err == nil {
		t.Fatal("silent worker connection did not close")
	}
	waitUntil(t, "silent worker become offline", func() bool {
		return !mesh.Status().Nodes[0].Online
	})
}

func TestReconnectJobProcess(t *testing.T) {
	gate := os.Getenv("BANYAN_TEST_GATE")
	if gate == "" {
		return
	}
	fmt.Println("job started")
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(gate); err == nil {
			fmt.Println(strings.Repeat("x", 8192))
			fmt.Println("job finished")
			fmt.Fprintln(os.Stderr, "stderr marker")
			os.Exit(0)
		}
		time.Sleep(15 * time.Millisecond)
	}
	os.Exit(1)
}

func waitUntil(t *testing.T, description string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		if ready() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func apiRequest(t *testing.T, server *httptest.Server, token, method, path string, input any, expected int, output any) {
	t.Helper()
	var body bytes.Buffer
	if input != nil {
		if err := json.NewEncoder(&body).Encode(input); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, server.URL+path, &body)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != expected {
		var message json.RawMessage
		_ = json.NewDecoder(response.Body).Decode(&message)
		t.Fatalf("%s %s: got %s, want %d, body %s", method, path, response.Status, expected, message)
	}
	if output != nil {
		if err := json.NewDecoder(response.Body).Decode(output); err != nil {
			t.Fatal(err)
		}
	}
}
