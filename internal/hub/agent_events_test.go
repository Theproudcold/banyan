package hub

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/ws"
)

func TestNodeCapabilityUpdatesAndRefresh(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = sessionToken, t.TempDir()
	mesh, server := startTokenTestHub(t, cfg)
	events := openClusterEvents(t, server, cfg.Token)

	node := protocol.NodeInfo{NodeID: "runner", Role: protocol.Runner, CapabilityRev: 1, Capabilities: []string{"shell"}}
	conn, _ := registerTestWorker(t, server, cfg.Token, node)
	if event := clusterEvent(t, events, "node.online"); event.NodeID != node.NodeID || event.CapabilityRev != 1 {
		t.Fatalf("registration event = %+v", event)
	}
	ready := protocol.AgentStatus{Name: "claude", Status: protocol.AgentReady, Enabled: true}
	sendTestWorker(t, conn, protocol.NodeUpdate, "", node.NodeID, protocol.NodeUpdatePayload{
		CapabilityRev: 2, Capabilities: []string{"shell", "agent:claude"}, Agents: []protocol.AgentStatus{ready},
		Env: &protocol.NodeEnvironment{Hostname: "fixture"},
	})
	if event := clusterEvent(t, events, "node.capabilities_changed"); event.NodeID != node.NodeID || event.CapabilityRev != 2 {
		t.Fatalf("node update event = %+v", event)
	}
	if got := mesh.Status().Nodes[0]; got.CapabilityRev != 2 || !slices.Contains(got.Capabilities, "agent:claude") ||
		len(got.Agents) != 1 || got.Agents[0].Name != "claude" || got.Env.Hostname != "fixture" {
		t.Fatalf("live node state = %+v", got)
	}
	sendTestWorker(t, conn, protocol.NodeUpdate, "", node.NodeID, protocol.NodeUpdatePayload{CapabilityRev: 1})
	workerHeartbeatBarrier(t, conn, node.NodeID)
	if got := mesh.Status().Nodes[0]; got.CapabilityRev != 2 || !slices.Contains(got.Capabilities, "agent:claude") {
		t.Fatalf("stale NodeUpdate overwrote state: %+v", got)
	}

	for _, test := range []struct {
		body   string
		deep   bool
		rev    uint64
		failed bool
	}{
		{deep: true, rev: 3},
		{body: `{"deep":false}`, rev: 2},
		{deep: true, failed: true},
	} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			frame, err := readEnvelope(conn)
			var request protocol.RefreshNodeRequest
			if err != nil || frame.Type != protocol.RefreshNode || json.Unmarshal(frame.Payload, &request) != nil || request.Deep != test.deep {
				t.Errorf("refresh RPC = %+v, request %+v, error %v", frame, request, err)
				return
			}
			result := protocol.RefreshNodeResponse{
				NodeID: node.NodeID, CapabilityRev: test.rev, Capabilities: []string{"shell", "gpu"},
				Agents: []protocol.AgentStatus{ready}, Env: &protocol.NodeEnvironment{Devices: &protocol.DeviceCapabilities{GPUAvailable: true}},
			}
			if test.failed {
				result.Error = "fixture probe failed"
			}
			sendTestWorker(t, conn, protocol.RefreshNodeResult, frame.RequestID, node.NodeID, result)
		}()
		var updated protocol.NodeInfo
		path := "/api/nodes/" + node.NodeID + "/refresh"
		if test.failed {
			sessionRequest(t, mesh, http.MethodPost, path, test.body, nil, http.StatusBadGateway, nil)
		} else {
			sessionRequest(t, mesh, http.MethodPost, path, test.body, nil, http.StatusOK, &updated)
			if updated.CapabilityRev != 3 || !slices.Contains(updated.Capabilities, "gpu") || !updated.Env.Devices.GPUAvailable {
				t.Fatalf("refresh response = %+v", updated)
			}
		}
		<-done
		if test.rev == 3 {
			if event := clusterEvent(t, events, "node.capabilities_changed"); event.CapabilityRev != 3 {
				t.Fatalf("refresh event = %+v", event)
			}
		}
	}
	_ = conn.Close()
	if event := clusterEvent(t, events, "node.offline"); event.NodeID != node.NodeID {
		t.Fatalf("disconnect event = %+v", event)
	}
	mesh.Close()
	if _, err := events.ReadByte(); err != io.EOF {
		t.Fatalf("cluster stream after hub close = %v", err)
	}
}

func TestAgentRoutingContinuationAndTelemetry(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = sessionToken, t.TempDir()
	now := time.Date(2026, time.February, 1, 12, 30, 0, 0, time.UTC)
	mesh, err := New(cfg, func(hub *Hub) { hub.now = func() time.Time { return now } })
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)
	blocked, _ := registerTestWorker(t, server, cfg.Token, protocol.NodeInfo{
		NodeID: "a", Role: protocol.Runner, Capabilities: []string{"shell"},
		Agents: []protocol.AgentStatus{
			{Name: "disabled", Detail: "disabled by configuration"},
			{Name: "degraded", Enabled: true, Status: protocol.AgentDegraded, Detail: "version probe timed out"},
			{Name: "auth", Enabled: true, AuthStatus: protocol.AuthUnauthenticated},
			{Name: "unavailable", Status: protocol.AgentUnavailable, Detail: "agent executable not found"},
		},
	})
	conn, _ := registerTestWorker(t, server, cfg.Token, protocol.NodeInfo{
		NodeID: "b", Role: protocol.Runner, Capabilities: []string{"shell", "agent:fixture"},
	})
	repo := agentFixtureRepo(t)
	body := func(fields map[string]any) string {
		t.Helper()
		input := map[string]any{"agent": "fixture", "repo_path": repo, "prompt": "Fix telemetry\r\nMore detail"}
		for key, value := range fields {
			input[key] = value
		}
		raw, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	path := "/api/jobs/agent"
	for _, test := range []struct{ agent, errorText string }{
		{"disabled", "agent disabled is disabled"},
		{"degraded", "agent degraded is degraded: version probe timed out"},
		{"auth", "agent auth is degraded: not authenticated"},
		{"unavailable", "missing capability agent:unavailable"},
	} {
		response := sessionRequest(t, mesh, http.MethodPost, path, body(map[string]any{
			"agent": test.agent, "selector": protocol.ScheduleSelector{TargetNode: "a"},
		}), nil, http.StatusConflict, nil)
		if !strings.Contains(response.Body.String(), test.errorText) {
			t.Fatalf("scheduling %s: %s", test.agent, response.Body)
		}
	}
	for _, fields := range []map[string]any{
		{"agent": "bad/agent"}, {"prompt": " "}, {"sandbox": "invalid"}, {"timeout_sec": 86401},
		{"parent_job_id": "broken"}, {"continue_job_id": "broken"},
	} {
		sessionRequest(t, mesh, http.MethodPost, path, body(fields), nil, http.StatusBadRequest, nil)
	}
	parent := strings.Repeat("a", 32)
	sessionRequest(t, mesh, http.MethodPost, path, body(map[string]any{"continue_job_id": parent}), nil, http.StatusNotFound, nil)

	events := openClusterEvents(t, server, cfg.Token)
	pending := expectAgentDispatch(t, conn)
	var job protocol.JobRecord
	sessionRequest(t, mesh, http.MethodPost, path, body(map[string]any{
		"session_id": "fixture-task", "model": "fixture-model", "thread_ref": " body\u0001thread ",
		"parent_job_id": strings.Repeat("f", 32),
	}), map[string]string{headerParentJobID: parent}, http.StatusAccepted, &job)
	request := <-pending
	var input protocol.RemoteAgentRequest
	if err := json.Unmarshal(request.Payload, &input); err != nil || input.Snapshot == nil || input.RepoPath != "" ||
		input.Agent != "fixture" || input.Model != "fixture-model" || job.NodeID != "b" ||
		!slices.Equal(request.Selector.RequireCaps, []string{"agent:fixture"}) ||
		request.ParentJobID != parent || request.ThreadRef != "bodythread" || job.Session.ThreadRef != "bodythread" {
		t.Fatalf("dispatched %+v with payload %+v, public job %+v (%v)", request, input, job, err)
	}
	if event := clusterEvent(t, events, "job.updated"); event.JobID != job.JobID ||
		event.NodeID != job.NodeID || event.Status != protocol.Dispatched || event.SessionID != "fixture-task" {
		t.Fatalf("dispatch event = %+v", event)
	}
	sendTestWorker(t, conn, protocol.JobAckMessage, job.JobID, job.NodeID, protocol.JobAck{JobID: job.JobID})
	if event := clusterEvent(t, events, "job.updated"); event.Status != protocol.Running || event.JobID != job.JobID {
		t.Fatalf("running event = %+v", event)
	}
	response := sessionRequest(t, mesh, http.MethodPost, path, body(map[string]any{"continue_job_id": job.JobID}),
		nil, http.StatusConflict, nil)
	if !strings.Contains(response.Body.String(), "continuation job has no saved branch") {
		t.Fatalf("continuation before a branch was saved: %s", response.Body)
	}
	var outputBytes uint64
	for i, chunk := range []string{"step one\n", "正在运行\n"} {
		sendTestWorker(t, conn, protocol.JobLogChunk, job.JobID, job.NodeID, protocol.JobLogPayload{
			JobID: job.JobID, Chunk: chunk, Seq: uint64(i + 1),
		})
		outputBytes += uint64(len(chunk))
	}
	workerHeartbeatBarrier(t, conn, job.NodeID)
	var live protocol.JobRecord
	apiRequest(t, server, cfg.Token, http.MethodGet, "/api/jobs/"+job.JobID, nil, http.StatusOK, &live)
	if live.OutputBytes != outputBytes || !live.LastOutputAt.Equal(now) {
		t.Fatalf("live telemetry = %+v", live)
	}
	if stored, _ := mesh.store.Get(job.JobID); stored.OutputBytes != 0 || !stored.LastOutputAt.IsZero() {
		t.Fatalf("unexpected telemetry in the running record: %+v", stored)
	}
	var detail protocol.SessionDetail
	apiRequest(t, server, cfg.Token, http.MethodGet, "/api/sessions/fixture-task", nil, http.StatusOK, &detail)
	if detail.Title != "Fix telemetry" || detail.ThreadRef != "bodythread" || detail.Jobs[0].OutputBytes != outputBytes {
		t.Fatalf("session detail = %+v", detail)
	}

	branch := "banyan/" + job.JobID
	sendTestWorker(t, conn, protocol.JobResultMessage, job.JobID, job.NodeID, protocol.JobResult{
		JobID: job.JobID, Status: protocol.Succeeded, Summary: "finished", Sync: &protocol.SyncResponse{Branch: branch},
	})
	if event := clusterEvent(t, events, "job.updated"); event.Status != protocol.Succeeded || event.Summary != "finished" {
		t.Fatalf("terminal event = %+v", event)
	}
	if response, err := readEnvelope(conn); err != nil || response.Type != protocol.JobAckMessage {
		t.Fatalf("terminal ack = %+v, %v", response, err)
	}
	reopened, err := OpenJobStore(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if persisted, ok := reopened.Get(job.JobID); !ok || persisted.OutputBytes != outputBytes || !persisted.LastOutputAt.Equal(now) {
		t.Fatalf("persisted telemetry = %+v", persisted)
	}
	mesh.mu.Lock()
	_, retained := mesh.jobTelemetry[job.JobID]
	mesh.mu.Unlock()
	if retained {
		t.Fatal("terminal job still retains live telemetry")
	}

	// Both nodes now advertise the agent. The continuation must stay on its prior node.
	sendTestWorker(t, blocked, protocol.NodeUpdate, "", "a", protocol.NodeUpdatePayload{
		Capabilities: []string{"shell", "agent:fixture"}, CapabilityRev: 1,
	})
	clusterEvent(t, events, "node.capabilities_changed")
	if err := os.WriteFile(filepath.Join(repo, "fixture.txt"), []byte("dirty fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pending = expectAgentDispatch(t, conn)
	var continuation protocol.JobRecord
	sessionRequest(t, mesh, http.MethodPost, path, body(map[string]any{
		"continue_job_id": job.JobID, "thread_ref": "ignored", "session_id": "ignored",
		"include_overlay": true, "selector": protocol.ScheduleSelector{RequireCaps: []string{"agent:fixture"}},
	}), map[string]string{headerThreadRef: " continuation ", headerSessionID: "fixture-thread", headerSessionTitle: "Follow-up"},
		http.StatusAccepted, &continuation)
	request = <-pending
	input = protocol.RemoteAgentRequest{}
	if err := json.Unmarshal(request.Payload, &input); err != nil || input.BaseBranch != branch ||
		input.ContinueJobID != job.JobID || input.Selector.TargetNode != job.NodeID || !input.IncludeOverlay ||
		input.Snapshot == nil || len(input.Snapshot.DiffPatch) == 0 ||
		!slices.Equal(input.Selector.RequireCaps, []string{"agent:fixture"}) || request.ParentJobID != job.JobID ||
		request.ThreadRef != "continuation" || continuation.Session.ID != "fixture-thread" ||
		continuation.Session.Title != "Follow-up" || continuation.Session.ThreadRef != "continuation" {
		t.Fatalf("continuation %+v with request %+v and payload %+v (%v)", continuation, request, input, err)
	}
}

func workerHeartbeatBarrier(t *testing.T, conn *ws.Conn, nodeID string) {
	t.Helper()
	sendTestWorker(t, conn, protocol.Heartbeat, "", nodeID, protocol.NodeMetrics{})
	if frame, err := readEnvelope(conn); err != nil || frame.Type != protocol.Heartbeat {
		t.Fatalf("heartbeat response = %+v, %v", frame, err)
	}
}

func expectAgentDispatch(t *testing.T, conn *ws.Conn) <-chan protocol.JobRequest {
	t.Helper()
	result := make(chan protocol.JobRequest, 1)
	go func() {
		defer close(result)
		_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
		frame, err := readEnvelope(conn)
		var probe protocol.SyncProbe
		if err != nil || frame.Type != protocol.SyncRepo || json.Unmarshal(frame.Payload, &probe) != nil {
			t.Errorf("expected Git probe, got %+v, %v", frame, err)
			return
		}
		sendTestWorker(t, conn, protocol.SyncResult, frame.RequestID, frame.NodeID, protocol.SyncResponse{
			RepoID: probe.RepoID, HEAD: probe.HEAD, HasHEAD: true,
		})
		frame, err = readEnvelope(conn)
		var request protocol.JobRequest
		if err != nil || frame.Type != protocol.DispatchJob || json.Unmarshal(frame.Payload, &request) != nil || request.Kind != protocol.RemoteAgent {
			t.Errorf("expected agent dispatch, got %+v, %v", frame, err)
			return
		}
		result <- request
	}()
	return result
}

func agentFixtureRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "fixture.txt"), []byte("fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-b", "main"}, {"add", "fixture.txt"}, {"commit", "-m", "fixture"}} {
		cmd := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, output)
		}
	}
	return dir
}

func openClusterEvents(t *testing.T, server *httptest.Server, token string) *bufio.Reader {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(stop)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" ||
		response.Header.Get("Cache-Control") != "no-cache, no-store" || response.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("cluster SSE response = %s, %v", response.Status, response.Header)
	}
	reader := bufio.NewReader(response.Body)
	if kind, data := readTestEvent(t, reader); kind != "ready" || string(data) != `{"global_paused":false}` {
		t.Fatalf("cluster ready frame = %s %s", kind, data)
	}
	return reader
}

func clusterEvent(t *testing.T, reader *bufio.Reader, want string) protocol.ClusterEvent {
	t.Helper()
	kind, data := readTestEvent(t, reader)
	var event protocol.ClusterEvent
	if kind != want || json.Unmarshal(data, &event) != nil || event.Type != want || event.Timestamp.IsZero() {
		t.Fatalf("expected cluster event %s, got %s %s", want, kind, data)
	}
	return event
}
