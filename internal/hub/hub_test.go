package hub

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"banyan/internal/config"
	"banyan/internal/logclean"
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

func TestSelectNodePrefersIdleGUI(t *testing.T) {
	nodes := []protocol.NodeInfo{
		{NodeID: "busy", Role: protocol.Runner, Online: true, Metrics: protocol.NodeMetrics{InteractiveDesktopOK: true, GUIBusy: true}},
		{NodeID: "idle", Role: protocol.Runner, Online: true, Metrics: protocol.NodeMetrics{InteractiveDesktopOK: true, ActiveJobs: 100}},
	}
	for _, tc := range []struct{ target, want string }{{"", "idle"}, {"busy", "busy"}} {
		got, err := selectNode(nodes, protocol.ScheduleSelector{TargetNode: tc.target}, true)
		if err != nil || got.NodeID != tc.want {
			t.Fatalf("target %q: got %q, %v", tc.target, got.NodeID, err)
		}
	}
	nodes[1].Metrics.GUIBusy = true
	if got, err := selectNode(nodes, protocol.ScheduleSelector{}, true); err != nil || got.NodeID != "busy" {
		t.Fatalf("queueing with all GUI nodes busy: %q, %v", got.NodeID, err)
	}
}

func TestPluginCallRejectsInvalidTimeout(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "plugin-timeout-test", t.TempDir()
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mesh.Close)
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	for _, timeout := range []int{-1, 86401} {
		var response struct {
			Error string `json:"error"`
		}
		apiRequest(t, server, cfg.Token, http.MethodPost, "/api/plugins/call", protocol.PluginCallRequest{
			Plugin: "fixture", Tool: "inspect", TimeoutSec: timeout,
		}, http.StatusBadRequest, &response)
		if response.Error != "timeout_sec must be between 0 and 86400" {
			t.Errorf("timeout_sec=%d: unexpected error %q", timeout, response.Error)
		}
	}
}

func TestDispatchAccountsForInflightBeforeHeartbeat(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "scheduler-test", t.TempDir()
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)
	first, _ := registerTestWorker(t, server, cfg.Token, protocol.NodeInfo{
		NodeID: "a", Role: protocol.Runner, MaxConcurrentJobs: 3, Metrics: protocol.NodeMetrics{InteractiveDesktopOK: true},
	})
	registerTestWorker(t, server, cfg.Token, protocol.NodeInfo{
		NodeID: "b", Role: protocol.Runner, MaxConcurrentJobs: 3, Metrics: protocol.NodeMetrics{InteractiveDesktopOK: true},
	})
	var firstJob protocol.JobRecord
	for i, want := range []string{"a", "b", "a", "b", "a", "b"} {
		job, _, err := mesh.dispatch(protocol.JobRequest{Command: "fixture", GUIExclusive: i < 2}, "", sessionInput{})
		if err != nil || job.NodeID != want {
			t.Fatalf("dispatch %d = %q, %v, want node %q", i, job.NodeID, err, want)
		}
		if i == 0 {
			firstJob = job
			if got, err := mesh.selectJobNode(protocol.ScheduleSelector{}, true); err != nil || got.NodeID != "b" {
				t.Fatalf("GUI placement after dispatch = %q, %v", got.NodeID, err)
			}
		}
	}
	for _, node := range mesh.Status().Nodes {
		if node.Metrics.ActiveJobs != 0 || node.Metrics.GUIBusy {
			t.Fatalf("status changed worker telemetry: %+v", node.Metrics)
		}
	}
	for _, fixed := range []string{"", "a"} {
		if _, status, err := mesh.dispatch(protocol.JobRequest{Command: "fixture"}, fixed, sessionInput{}); status != http.StatusConflict || err == nil || !strings.Contains(err.Error(), "at max concurrency (3/3)") {
			t.Fatalf("saturated dispatch (fixed %q) = %d, %v", fixed, status, err)
		}
	}
	if _, err := mesh.selectJobNode(protocol.ScheduleSelector{}, false); err == nil || !strings.Contains(err.Error(), "at max concurrency (3/3)") {
		t.Fatalf("saturated selection: %v", err)
	}
	sendTestWorker(t, first, protocol.JobResultMessage, firstJob.JobID, "a", protocol.JobResult{JobID: firstJob.JobID, Status: protocol.Succeeded})
	waitUntil(t, "worker result frees a slot", func() bool {
		job, _ := mesh.store.Get(firstJob.JobID)
		return job.Terminal()
	})
	if job, _, err := mesh.dispatch(protocol.JobRequest{Command: "fixture"}, "", sessionInput{}); err != nil || job.NodeID != "a" {
		t.Fatalf("dispatch after result = %q, %v", job.NodeID, err)
	}
}

func TestDispatchFreesSlotAfterHeartbeatAndResult(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "scheduler-heartbeat-test", t.TempDir()
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)
	conn, _ := registerTestWorker(t, server, cfg.Token, protocol.NodeInfo{
		NodeID: "a", Role: protocol.Runner, MaxConcurrentJobs: 2,
	})
	first, _, err := mesh.dispatch(protocol.JobRequest{Command: "fixture"}, "", sessionInput{})
	if err != nil || first.NodeID != "a" {
		t.Fatalf("first dispatch = %q, %v", first.NodeID, err)
	}
	second, _, err := mesh.dispatch(protocol.JobRequest{Command: "fixture"}, "", sessionInput{})
	if err != nil || second.NodeID != "a" {
		t.Fatalf("second dispatch = %q, %v", second.NodeID, err)
	}
	sendTestWorker(t, conn, protocol.Heartbeat, "", "a", protocol.NodeMetrics{ActiveJobs: 2})
	waitUntil(t, "worker heartbeat updates active jobs", func() bool {
		nodes := mesh.Status().Nodes
		return len(nodes) == 1 && nodes[0].Metrics.ActiveJobs == 2
	})
	for _, job := range []protocol.JobRecord{first, second} {
		sendTestWorker(t, conn, protocol.JobResultMessage, job.JobID, "a", protocol.JobResult{JobID: job.JobID, Status: protocol.Succeeded})
	}
	waitUntil(t, "both jobs reach terminal state", func() bool {
		j1, _ := mesh.store.Get(first.JobID)
		j2, _ := mesh.store.Get(second.JobID)
		return j1.Terminal() && j2.Terminal()
	})
	for i := range 2 {
		job, _, err := mesh.dispatch(protocol.JobRequest{Command: "fixture"}, "", sessionInput{})
		if err != nil || job.NodeID != "a" {
			t.Fatalf("post-result dispatch %d = %q, %v", i, job.NodeID, err)
		}
	}
}

func TestWorkerRestartReconcilesOrphanedJobs(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "restart-test", t.TempDir()
	store, err := OpenJobStore(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	const nodeID = "restarting"
	before := time.Now().UTC().Add(-time.Minute)
	seed := func(nodeID, status, kind string) string {
		t.Helper()
		id := requestID()
		err := store.Save(protocol.JobRecord{
			JobResult: protocol.JobResult{JobID: id, Status: status}, NodeID: nodeID, CreatedAt: before, UpdatedAt: before,
			Request: protocol.JobRequest{JobID: id, Kind: kind, GUIExclusive: kind == protocol.Pipeline, Stdin: "fixture input", Payload: json.RawMessage(`{"steps":[]}`)},
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	running := seed(nodeID, protocol.Running, protocol.Pipeline)
	cancelling := seed(nodeID, protocol.Cancelling, protocol.Command)
	pending := seed(nodeID, protocol.Cancelling, protocol.Pipeline)
	dispatched := seed(nodeID, protocol.Dispatched, protocol.Command)
	other := seed("another-worker", protocol.Running, protocol.Command)
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if jobs := mesh.inflight[nodeID]; len(jobs) != 4 || !jobs[running] || jobs[cancelling] {
		t.Fatalf("restored in-flight jobs: %v", jobs)
	}
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)
	legacy, state := registerTestWorker(t, server, cfg.Token, protocol.NodeInfo{NodeID: nodeID, Role: protocol.Runner})
	if len(state.CancelJobs) != 2 || !slices.Contains(state.CancelJobs, cancelling) || !slices.Contains(state.CancelJobs, pending) {
		t.Fatalf("legacy cancellation acknowledgement: %+v", state)
	}
	if job, _ := mesh.store.Get(running); job.Status != protocol.Running {
		t.Fatalf("legacy registration changed running job: %+v", job)
	}
	stream, _ := openTestJobStream(t, server, cfg.Token, running)
	if got := readTestJobStatus(t, stream, "status"); got.Status != protocol.Running {
		t.Fatalf("initial orphan stream status: %+v", got)
	}
	_ = legacy.Close()
	waitUntil(t, "old worker disconnects", func() bool { return !mesh.Status().Nodes[0].Online })
	known := []string{pending, "invalid-job-id"}
	current, state := registerTestWorker(t, server, cfg.Token, protocol.NodeInfo{NodeID: nodeID, Role: protocol.Runner, KnownJobs: &known})
	if got := readTestJobStatus(t, stream, "done"); got.Status != protocol.Failed {
		t.Fatalf("orphan stream completion: %+v", got)
	}
	if !slices.Equal(state.CancelJobs, []string{pending}) {
		t.Fatalf("restart cancellation acknowledgement: %+v", state)
	}
	if replay, err := readEnvelope(current); err != nil || replay.Type != protocol.DispatchJob || replay.RequestID != dispatched {
		t.Fatalf("dispatch replay: %+v, %v", replay, err)
	}
	for _, tc := range []struct{ id, status, summary string }{
		{running, protocol.Failed, "worker restarted before job completed"},
		{cancelling, protocol.Cancelled, "job cancelled while worker was disconnected or restarted"},
	} {
		job, _ := mesh.store.Get(tc.id)
		if job.Status != tc.status || job.Summary != tc.summary || job.ExitCode != -1 || !job.UpdatedAt.After(before) ||
			job.Request.Stdin != "" || (job.Request.Payload == nil) != (job.Request.Kind != protocol.Command) {
			t.Errorf("reconciled job: %+v", job)
		}
	}
	if job, _ := mesh.store.Get(other); job.Status != protocol.Running {
		t.Fatalf("job for another worker changed: %+v", job)
	}
	mesh.mu.Lock()
	count := len(mesh.inflight[nodeID])
	mesh.mu.Unlock()
	if count != 2 {
		t.Fatalf("expected pending and replayed jobs in flight, got %d", count)
	}
	if job, _ := mesh.store.Get(pending); job.Status != protocol.Cancelling {
		t.Fatalf("known pending result was reconciled: %+v", job)
	}
	sendTestWorker(t, current, protocol.JobResultMessage, pending, nodeID, protocol.JobResult{JobID: pending, Status: protocol.Succeeded, Summary: "completed while offline"})
	waitUntil(t, "pending result is accepted", func() bool {
		job, _ := mesh.store.Get(pending)
		return job.Status == protocol.Succeeded && job.Request.Stdin == ""
	})
	if node := mesh.Status().Nodes[0]; node.KnownJobs != nil {
		t.Fatalf("known jobs leaked in status: %+v", node)
	}
}

func TestJobStreamTailsRunningWorkerCommand(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir, cfg.WorkspaceRoot = "live-log-test", t.TempDir(), t.TempDir()
	cfg.Role, cfg.HeartbeatIntervalMS = protocol.Runner, 50
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)
	apiRequest(t, server, "", http.MethodGet, "/api/jobs/missing/stream", nil, http.StatusUnauthorized, nil)
	var missing map[string]string
	apiRequest(t, server, cfg.Token, http.MethodGet, "/api/jobs/missing/stream", nil, http.StatusNotFound, &missing)
	if missing["error"] != "job not found" {
		t.Fatalf("missing stream response: %v", missing)
	}
	cfg.HubURL = server.URL
	client, err := worker.New(cfg, worker.WithCapabilityProbes(
		func(context.Context, string, []string, map[string]string) (string, error) { return "test", nil },
		func(context.Context) protocol.DeviceCapabilities { return protocol.DeviceCapabilities{} },
	))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	workerDone := make(chan error, 1)
	go func() { workerDone <- client.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-workerDone:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("worker shutdown: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("worker shutdown timed out")
		}
	})
	waitUntil(t, "live log worker registers", func() bool {
		nodes := mesh.Status().Nodes
		return len(nodes) == 1 && nodes[0].Online
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(cfg.DataDir, "finish-live-job")
	var job protocol.JobRecord
	apiRequest(t, server, cfg.Token, http.MethodPost, "/api/jobs/run", protocol.JobRequest{
		Command: exe, Args: []string{"-test.run=^TestReconnectJobProcess$"},
		Env: map[string]string{"BANYAN_TEST_GATE": gate},
	}, http.StatusAccepted, &job)
	stream, _ := openTestJobStream(t, server, cfg.Token, job.JobID)
	if status := readTestJobStatus(t, stream, "status"); status.JobID != job.JobID || status.Terminal() {
		t.Fatalf("initial status event: %+v", status)
	}
	kind, data := readTestEvent(t, stream)
	if kind == "status" {
		var running protocol.JobRecord
		if err := json.Unmarshal(data, &running); err != nil || running.Status != protocol.Running {
			t.Fatalf("running update: %s (%v)", data, err)
		}
		kind, data = readTestEvent(t, stream)
	}
	var first protocol.JobLogPayload
	if kind != "log" || json.Unmarshal(data, &first) != nil || first.JobID != job.JobID || first.Stream != "stdout" ||
		first.Seq != 1 || !strings.Contains(first.Chunk, "job started") {
		t.Fatalf("first log event: %s %s", kind, data)
	}
	if current, _ := mesh.store.Get(job.JobID); current.Status != protocol.Running {
		t.Fatalf("log was not delivered during the command: %+v", current)
	}
	late, disconnect := openTestJobStream(t, server, cfg.Token, job.JobID)
	if status := readTestJobStatus(t, late, "status"); status.Status != protocol.Running {
		t.Fatalf("late subscriber status: %+v", status)
	}
	if kind, data := readTestEvent(t, late); kind != "log" || !strings.Contains(string(data), "job started") {
		t.Fatalf("late subscriber replay: %s %s", kind, data)
	}
	disconnect()
	waitUntil(t, "disconnected SSE client unsubscribes", func() bool {
		mesh.mu.Lock()
		defer mesh.mu.Unlock()
		return len(mesh.logStreams[job.JobID].subscribers) == 1
	})
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	checkCompletion := func(reader *bufio.Reader, seq uint64) {
		t.Helper()
		var tail strings.Builder
		for {
			kind, data := readTestEvent(t, reader)
			if kind == "done" {
				var result protocol.JobRecord
				if err := json.Unmarshal(data, &result); err != nil || result.JobID != job.JobID || result.Status != protocol.Succeeded {
					t.Fatalf("done event: %s (%v)", data, err)
				}
				break
			}
			var chunk protocol.JobLogPayload
			if kind != "log" || json.Unmarshal(data, &chunk) != nil || chunk.Seq <= seq || len(chunk.Chunk) > protocol.MaxJobLogChunkBytes {
				t.Fatalf("invalid log frame %s with sequence %d and %d bytes", kind, chunk.Seq, len(chunk.Chunk))
			}
			seq = chunk.Seq
			tail.WriteString(chunk.Chunk)
		}
		if !strings.Contains(tail.String(), "job finished") || !strings.Contains(tail.String(), "stderr marker") {
			t.Fatal("terminal event arrived before the final stdout/stderr tail")
		}
		if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
			t.Fatalf("stream did not close after done: %v", err)
		}
	}
	checkCompletion(stream, first.Seq)
	replay, _ := openTestJobStream(t, server, cfg.Token, job.JobID)
	if got := readTestJobStatus(t, replay, "status"); got.Status != protocol.Succeeded {
		t.Fatalf("terminal stream status: %+v", got)
	}
	checkCompletion(replay, 0)
}

func TestJobStreamStatusAndShutdown(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "log-lifecycle-test", t.TempDir()
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)
	const node = "stream-owner"
	conn, _ := registerTestWorker(t, server, cfg.Token, protocol.NodeInfo{NodeID: node, Role: protocol.Runner})
	foreign, _ := registerTestWorker(t, server, cfg.Token, protocol.NodeInfo{NodeID: "another-node", Role: protocol.Runner})
	var job protocol.JobRecord
	apiRequest(t, server, cfg.Token, http.MethodPost, "/api/jobs/run", protocol.JobRequest{
		Command: "unused", Selector: protocol.ScheduleSelector{TargetNode: node},
	}, http.StatusAccepted, &job)
	stream, _ := openTestJobStream(t, server, cfg.Token, job.JobID)
	if got := readTestJobStatus(t, stream, "status"); got.Status != protocol.Dispatched {
		t.Fatalf("initial status = %s", got.Status)
	}
	sendTestWorker(t, conn, protocol.JobAckMessage, job.JobID, node, protocol.JobAck{JobID: job.JobID})
	if got := readTestJobStatus(t, stream, "status"); got.Status != protocol.Running {
		t.Fatalf("acknowledged status = %s", got.Status)
	}
	sendTestWorker(t, foreign, protocol.JobLogChunk, job.JobID, "another-node", protocol.JobLogPayload{JobID: job.JobID, Chunk: "foreign"})
	sendTestWorker(t, foreign, protocol.Heartbeat, "", "another-node", protocol.NodeMetrics{})
	if reply, err := readEnvelope(foreign); err != nil || reply.Type != protocol.Heartbeat {
		t.Fatalf("foreign peer heartbeat: %+v, %v", reply, err)
	}
	apiRequest(t, server, cfg.Token, http.MethodPost, "/api/jobs/"+job.JobID+"/cancel", nil, http.StatusOK, nil)
	if got := readTestJobStatus(t, stream, "status"); got.Status != protocol.Cancelling {
		t.Fatalf("cancel status = %s", got.Status)
	}
	mesh.Close()
	if got := readTestJobStatus(t, stream, "done"); got.JobID != job.JobID || got.Status != protocol.Cancelling {
		t.Fatalf("shutdown done status: %+v", got)
	}
	if _, err := stream.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("stream did not shut down: %v", err)
	}
}

func TestJobWaitReadiness(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "job-readiness-test", t.TempDir()
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)
	const node = "readiness-worker"
	conn, _ := registerTestWorker(t, server, cfg.Token, protocol.NodeInfo{NodeID: node, Role: protocol.Runner})
	readWorker := func(t *testing.T, kind protocol.MessageType) protocol.Envelope {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		envelope, err := readEnvelope(conn)
		if err != nil || envelope.Type != kind {
			t.Fatalf("worker message = %+v, %v, want %s", envelope, err, kind)
		}
		return envelope
	}
	start := func(t *testing.T) string {
		t.Helper()
		var job protocol.JobRecord
		apiRequest(t, server, cfg.Token, http.MethodPost, "/api/jobs/run", protocol.JobRequest{
			Command: "unused", Selector: protocol.ScheduleSelector{TargetNode: node},
		}, http.StatusAccepted, &job)
		readWorker(t, protocol.DispatchJob)
		sendTestWorker(t, conn, protocol.JobAckMessage, job.JobID, node, protocol.JobAck{JobID: job.JobID})
		return job.JobID
	}
	sendLog := func(t *testing.T, id string, seq uint64, chunk string) {
		t.Helper()
		sendTestWorker(t, conn, protocol.JobLogChunk, id, node, protocol.JobLogPayload{JobID: id, Seq: seq, Chunk: chunk})
	}
	finish := func(t *testing.T, id string) {
		t.Helper()
		sendTestWorker(t, conn, protocol.JobResultMessage, id, node, protocol.JobResult{
			JobID: id, Status: protocol.Failed, Ready: new(true), ReadyPort: 8080, MatchedLine: "worker data", LiveTail: "worker data",
		})
		readWorker(t, protocol.JobAckMessage)
	}
	startWait := func(t *testing.T, id, query string) <-chan *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/jobs/"+id+"/wait?"+query, nil)
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			recorder := httptest.NewRecorder()
			mesh.ServeHTTP(recorder, req)
			done <- recorder
		}()
		return done
	}
	awaitWait := func(t *testing.T, done <-chan *httptest.ResponseRecorder) protocol.JobRecord {
		t.Helper()
		select {
		case response := <-done:
			var job protocol.JobRecord
			if err := json.Unmarshal(response.Body.Bytes(), &job); response.Code != http.StatusOK || err != nil {
				t.Fatalf("wait: HTTP %d, %s, %v", response.Code, response.Body, err)
			}
			return job
		case <-time.After(4 * time.Second):
			t.Fatal("wait did not return promptly")
			return protocol.JobRecord{}
		}
	}
	awaitSubscriber := func(t *testing.T, id string) {
		t.Helper()
		waitUntil(t, "readiness log subscription", func() bool {
			mesh.mu.Lock()
			defer mesh.mu.Unlock()
			stream := mesh.logStreams[id]
			return stream != nil && len(stream.subscribers) == 1
		})
	}
	logQuery := func(pattern string) string {
		return url.Values{"wait_for_log": {pattern}}.Encode()
	}

	t.Run("buffered regex and literal fallback", func(t *testing.T) {
		id := start(t)
		sendLog(t, id, 1, "starting\nready [")
		sendLog(t, id, 2, "ok]\r\n\n")
		waitUntil(t, "buffered logs", func() bool {
			return mesh.liveLogTail(id, 20, 2048) == "starting\nready [ok]"
		})
		for _, pattern := range []string{`^ready \[ok\]$`, "["} {
			got := awaitWait(t, startWait(t, id, logQuery(pattern)))
			if got.Ready == nil || !*got.Ready || got.MatchedLine != "ready [ok]" || got.LiveTail != "starting\nready [ok]" {
				t.Fatalf("buffered match = %+v", got)
			}
		}
		finish(t, id)
	})

	t.Run("split across buffered and live chunks", func(t *testing.T) {
		id := start(t)
		sendLog(t, id, 1, "starting\nlist")
		waitUntil(t, "buffered fragment", func() bool { return mesh.liveLogTail(id, 20, 2048) == "starting\nlist" })
		done := startWait(t, id, logQuery("^listening$"))
		awaitSubscriber(t, id)
		sendLog(t, id, 2, "en")
		sendLog(t, id, 3, "ing\n")
		got := awaitWait(t, done)
		if got.Ready == nil || !*got.Ready || got.MatchedLine != "listening" || got.LiveTail != "starting\nlistening" {
			t.Fatalf("live match = %+v", got)
		}
		finish(t, id)
	})

	t.Run("failure wakes log wait", func(t *testing.T) {
		id := start(t)
		done := startWait(t, id, logQuery("ready"))
		awaitSubscriber(t, id)
		sendLog(t, id, 1, "startup failed\n")
		finish(t, id)
		got := awaitWait(t, done)
		if got.Ready == nil || *got.Ready || got.Status != protocol.Failed || got.MatchedLine != "" || got.ReadyPort != 0 || got.LiveTail != "" {
			t.Fatalf("failed log wait = %+v", got)
		}
		var stored protocol.JobRecord
		apiRequest(t, server, cfg.Token, http.MethodGet, "/api/jobs/"+id, nil, http.StatusOK, &stored)
		if stored.Ready != nil || stored.ReadyPort != 0 || stored.MatchedLine != "" || stored.LiveTail != "" {
			t.Fatalf("stored job contains wait fields: %+v", stored)
		}
	})

	for _, workerEndsFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("port wait with job ended reply %t", workerEndsFirst), func(t *testing.T) {
			id := start(t)
			done := startWait(t, id, "wait_for_port=8080")
			probe := readWorker(t, protocol.ProbeReady)
			var request protocol.ProbeReadyRequest
			if err := json.Unmarshal(probe.Payload, &request); err != nil || request.JobID != id || request.Port != 8080 || request.TimeoutSec != 30 {
				t.Fatalf("readiness probe = %+v, %v", request, err)
			}
			if workerEndsFirst {
				sendTestWorker(t, conn, protocol.ProbeReadyResult, probe.RequestID, node, protocol.ProbeReadyResponse{JobID: id, JobEnded: true})
			}
			finish(t, id)
			got := awaitWait(t, done)
			if got.Ready == nil || *got.Ready || got.Status != protocol.Failed {
				t.Fatalf("failed port wait = %+v", got)
			}
			got = awaitWait(t, startWait(t, id, "wait_for_port=8080"))
			if got.Ready == nil || *got.Ready || got.Status != protocol.Failed {
				t.Fatalf("already terminal port wait = %+v", got)
			}
		})
	}

	t.Run("worker ended before terminal record arrives", func(t *testing.T) {
		id := start(t)
		done := startWait(t, id, "wait_for_port=8080")
		probe := readWorker(t, protocol.ProbeReady)
		sendTestWorker(t, conn, protocol.ProbeReadyResult, probe.RequestID, node, protocol.ProbeReadyResponse{JobID: id, JobEnded: true})
		got := awaitWait(t, done)
		if got.Ready == nil || *got.Ready || got.Status != protocol.Running {
			t.Fatalf("port wait while awaiting terminal record = %+v", got)
		}
		finish(t, id)
	})

	t.Run("timeouts, tail and validation", func(t *testing.T) {
		id := start(t)
		path := "/api/jobs/" + id + "/wait?"
		sendLog(t, id, 1, strings.Repeat("old\n", 21)+"booting\n\n")
		for _, query := range []string{"wait_for_port=0", "wait_for_port=65536", "wait_for_port=text", "wait_for_port=80&wait_for_log=ready", logQuery(strings.Repeat("界", 1366))} {
			apiRequest(t, server, cfg.Token, http.MethodGet, path+query, nil, http.StatusBadRequest, nil)
		}
		apiRequest(t, server, cfg.Token, http.MethodGet, "/api/jobs/missing/wait?wait_for_port=80", nil, http.StatusNotFound, nil)
		for _, query := range []string{"timeout_sec=1", "timeout_sec=1&wait_for_log=ready", "timeout_sec=1&wait_for_port=8080"} {
			var got protocol.JobRecord
			apiRequest(t, server, cfg.Token, http.MethodGet, path+query, nil, http.StatusAccepted, &got)
			if got.Status != protocol.Running || got.LiveTail != strings.Repeat("old\n", 19)+"booting" ||
				(got.Ready != nil) != strings.Contains(query, "wait_for_") || (got.Ready != nil && *got.Ready) {
				t.Fatalf("timed-out wait for %s = %+v", query, got)
			}
		}
		readWorker(t, protocol.ProbeReady)
		finish(t, id)
	})
}

func TestLiveLogTailByteLimit(t *testing.T) {
	mesh := &Hub{logStreams: make(map[string]*jobLogStream)}
	stream := mesh.jobLogLocked("test")
	stream.append(protocol.JobLogPayload{Chunk: "ignored\n" + strings.Repeat("界", 683) + "z\n\n"})
	got := mesh.liveLogTail("test", 20, 2048)
	if !utf8.ValidString(got) || got != strings.Repeat("界", 682)+"z" {
		t.Fatalf("tail = %d bytes, valid UTF-8: %t", len(got), utf8.ValidString(got))
	}
}

func TestJobStreamRetention(t *testing.T) {
	mesh := &Hub{logStreams: make(map[string]*jobLogStream)}
	stream := mesh.jobLogLocked("first")
	slow := &jobLogSubscriber{logs: make(chan protocol.JobLogPayload, 64)}
	stream.subscribers[slow] = struct{}{}
	chunk := strings.Repeat("x", protocol.MaxJobLogChunkBytes)
	for i := 1; i <= 100; i++ {
		stream.append(protocol.JobLogPayload{JobID: "first", Chunk: chunk, Seq: uint64(i)})
	}
	if buffered := stream.replay(); len(buffered) != 4 || buffered[0].Seq != 97 || stream.bytes != maxJobLogBytes || len(slow.logs) != 64 {
		t.Fatalf("byte retention or subscriber bounds: %d chunks, %d bytes, %d queued", len(buffered), stream.bytes, len(slow.logs))
	}
	for i := 0; i < maxJobLogChunks*2; i++ {
		stream.append(protocol.JobLogPayload{JobID: "first", Chunk: "x"})
	}
	if stream.count != maxJobLogChunks || stream.bytes != maxJobLogChunks {
		t.Fatalf("small chunk retention: %d chunks, %d bytes", stream.count, stream.bytes)
	}
	mesh.closeJobLogLocked("first", nil)
	for i := range maxClosedJobLogs {
		id := fmt.Sprintf("closed-%d", i)
		mesh.jobLogLocked(id)
		mesh.closeJobLogLocked(id, nil)
	}
	if len(mesh.logStreams) != maxClosedJobLogs || mesh.logStreams["first"] != nil {
		t.Fatalf("closed log streams: %d retained, oldest present = %t", len(mesh.logStreams), mesh.logStreams["first"] != nil)
	}
}

func openTestJobStream(t *testing.T, server *httptest.Server, token, id string) (*bufio.Reader, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/jobs/"+id+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	stop := func() { cancel(); _ = response.Body.Close() }
	t.Cleanup(stop)
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" ||
		response.Header.Get("Cache-Control") != "no-cache, no-store" || response.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("SSE response: %s, %v", response.Status, response.Header)
	}
	return bufio.NewReader(response.Body), stop
}

func readTestEvent(t *testing.T, reader *bufio.Reader) (kind string, data []byte) {
	t.Helper()
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("reading SSE frame: %v", err)
		}
		line = strings.TrimSuffix(line, "\n")
		if value, ok := strings.CutPrefix(line, "event: "); ok {
			kind = value
		} else if value, ok := strings.CutPrefix(line, "data: "); ok {
			data = []byte(value)
		} else if line == "" && kind != "" && data != nil {
			return kind, data
		}
	}
}

func readTestJobStatus(t *testing.T, reader *bufio.Reader, event string) protocol.JobRecord {
	t.Helper()
	kind, data := readTestEvent(t, reader)
	var job protocol.JobRecord
	if kind != event || json.Unmarshal(data, &job) != nil {
		t.Fatalf("expected %s event, got %s %s", event, kind, data)
	}
	return job
}

func TestStatusReportsHubAndWorkerIdentity(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir, cfg.NodeName = "test-credential", t.TempDir(), "test-hub"
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mesh.Close)
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)

	registerTestWorker(t, server, cfg.Token, protocol.NodeInfo{
		NodeID: "runner", Role: protocol.Runner, RemoteAddr: "192.0.2.10",
	})
	status := mesh.Status()
	if status.HubName != cfg.NodeName {
		t.Errorf("hub name = %q, want %q", status.HubName, cfg.NodeName)
	}
	if len(status.Nodes) != 1 || status.Nodes[0].NodeID != "runner" || status.Nodes[0].RemoteAddr != "127.0.0.1" {
		t.Fatalf("registered worker identity = %+v", status.Nodes)
	}
}

func registerTestWorker(t *testing.T, server *httptest.Server, token string, node protocol.NodeInfo) (*ws.Conn, protocol.PauseState) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	address := "ws" + strings.TrimPrefix(server.URL, "http") + "/ws/worker"
	conn, err := ws.Dial(ctx, address, http.Header{"Authorization": {"Bearer " + token}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	sendTestWorker(t, conn, protocol.Register, "", node.NodeID, node)
	ack, err := readEnvelope(conn)
	var state protocol.PauseState
	if err != nil || ack.Type != protocol.RegisterAck || json.Unmarshal(ack.Payload, &state) != nil {
		t.Fatalf("register acknowledgement: %+v, %v", ack, err)
	}
	return conn, state
}

func sendTestWorker(t *testing.T, conn *ws.Conn, kind protocol.MessageType, id, nodeID string, payload any) {
	t.Helper()
	envelope, err := protocol.NewEnvelope(kind, id, nodeID, payload)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteText(raw); err != nil {
		t.Fatal(err)
	}
}

func TestServeArtifactRawFromWorker(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "artifact-test", t.TempDir()
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)
	workerCfg := cfg
	workerCfg.HubURL, workerCfg.NodeID = server.URL, "runner/artifacts"
	workerCfg.DataDir, workerCfg.WorkspaceRoot = t.TempDir(), t.TempDir()
	store, err := logclean.NewArtifactStore(workerCfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR4nGOw/w8AAYABP9XTFikAAAAASUVORK5CYII="
	data, err := base64.StdEncoding.DecodeString(png)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SpillImage(data, "image/png", "capture"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SpillImage([]byte("<svg/>"), "image/svg+xml", "unsupported"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(workerCfg.DataDir, "artifacts", "directory.png"), 0o700); err != nil {
		t.Fatal(err)
	}
	client, err := worker.New(workerCfg, worker.WithCapabilityProbes(
		func(context.Context, string, []string, map[string]string) (string, error) { return "test", nil },
		func(context.Context) protocol.DeviceCapabilities { return protocol.DeviceCapabilities{} },
	))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("worker shutdown: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("worker shutdown timed out")
		}
	})
	waitUntil(t, "worker registers", func() bool {
		nodes := mesh.Status().Nodes
		return len(nodes) == 1 && nodes[0].Online
	})
	const path = "/api/artifacts/runner%2Fartifacts/"
	apiRequest(t, server, "", http.MethodGet, path+"capture/raw", nil, http.StatusUnauthorized, nil)
	apiRequest(t, server, cfg.Token, http.MethodGet, path+"missing/raw", nil, http.StatusNotFound, nil)
	apiRequest(t, server, cfg.Token, http.MethodGet, path+"..%2Fcapture/raw", nil, http.StatusBadRequest, nil)
	apiRequest(t, server, cfg.Token, http.MethodGet, path+"directory/raw", nil, http.StatusBadGateway, nil)
	for _, tc := range []struct {
		id, mime string
		data     []byte
	}{
		{"capture", "image/png", data},
		{"unsupported", "application/octet-stream", []byte("<svg/>")},
	} {
		t.Run(tc.id, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path+tc.id+"/raw", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+cfg.Token)
			response, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			raw, err := io.ReadAll(response.Body)
			if err != nil || response.StatusCode != http.StatusOK || !bytes.Equal(raw, tc.data) ||
				response.ContentLength != int64(len(tc.data)) || response.Header.Get("Content-Type") != tc.mime ||
				response.Header.Get("X-Content-Type-Options") != "nosniff" || response.Header.Get("Cache-Control") != "private, no-store" {
				t.Fatalf("raw artifact: status=%s headers=%v body=%q err=%v", response.Status, response.Header, raw, err)
			}
		})
	}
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
	client, err := worker.New(workerCfg, worker.WithCapabilityProbes(
		func(context.Context, string, []string, map[string]string) (string, error) { return "test", nil },
		func(context.Context) protocol.DeviceCapabilities { return protocol.DeviceCapabilities{} },
	))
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

func TestAuthAttemptsIdleExpiryAndCap(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "auth-cap-secret", t.TempDir()
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mesh.Close)
	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	now := base
	mesh.now = func() time.Time { return now }

	var wrong [32]byte
	wrong[0] = 0xff
	now = base.Add(-time.Second)
	mesh.checkAuth("old-ip", wrong, false)
	now = base
	mesh.mu.Lock()
	for i := 1; i < maxAuthAttempts; i++ {
		mesh.authAttempts[fmt.Sprintf("ip-%d", i)] = authAttempt{failures: 1, lastFailure: now}
	}
	mesh.mu.Unlock()
	now = base.Add(time.Second)
	mesh.checkAuth("new-ip", wrong, false)
	mesh.mu.Lock()
	size := len(mesh.authAttempts)
	_, oldPresent := mesh.authAttempts["old-ip"]
	mesh.mu.Unlock()
	if size != maxAuthAttempts || oldPresent {
		t.Fatalf("authAttempts cap failed: size=%d oldPresent=%v", size, oldPresent)
	}

	now = base.Add(authAttemptTTL + time.Minute)
	mesh.checkAuth("after-ttl", wrong, false)
	mesh.mu.Lock()
	size = len(mesh.authAttempts)
	_, freshPresent := mesh.authAttempts["after-ttl"]
	mesh.mu.Unlock()
	if size != 1 || !freshPresent {
		t.Fatalf("idle authAttempts were not pruned: size=%d freshPresent=%v", size, freshPresent)
	}
}

func TestWaitForJobLogSeparatesStreamsAndCapsFragment(t *testing.T) {
	mesh, _ := newJobsTestHub(t)
	id := requestID()
	if err := mesh.store.Save(protocol.JobRecord{
		JobResult: protocol.JobResult{JobID: id, Status: protocol.Running},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	mesh.mu.Lock()
	stream := mesh.jobLogLocked(id)
	// Interleave partial stdout/stderr lines and overshoot maxJobLogBytes on stdout.
	stream.append(protocol.JobLogPayload{JobID: id, Stream: "stdout", Seq: 1, Chunk: "READ"})
	stream.append(protocol.JobLogPayload{JobID: id, Stream: "stderr", Seq: 2, Chunk: "err-"})
	stream.append(protocol.JobLogPayload{JobID: id, Stream: "stdout", Seq: 3, Chunk: "Y_OK\n"})
	mesh.mu.Unlock()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	got, ok := mesh.waitForJobLog(ctx, id, "READY_OK")
	if !ok || got.Ready == nil || !*got.Ready || got.MatchedLine != "READY_OK" {
		t.Fatalf("expected interleaved stdout line match, got ok=%v ready=%v line=%q", ok, got.Ready, got.MatchedLine)
	}

	// Ensure terminal stderr trailing fragment matches independently of stdout.
	id2 := requestID()
	if err := mesh.store.Save(protocol.JobRecord{
		JobResult: protocol.JobResult{JobID: id2, Status: protocol.Succeeded},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	mesh.mu.Lock()
	stream2 := mesh.jobLogLocked(id2)
	stream2.append(protocol.JobLogPayload{JobID: id2, Stream: "stderr", Seq: 1, Chunk: "tail-ready"})
	stream2.append(protocol.JobLogPayload{JobID: id2, Stream: "stdout", Seq: 2, Chunk: "other"})
	mesh.closeJobLogLocked(id2, nil)
	mesh.mu.Unlock()
	got2, ok := mesh.waitForJobLog(ctx, id2, "tail-ready")
	if !ok || got2.Ready == nil || !*got2.Ready || got2.MatchedLine != "tail-ready" {
		t.Fatalf("expected terminal stderr fragment match, got ok=%v ready=%v line=%q", ok, got2.Ready, got2.MatchedLine)
	}

	// Ensure oversized unterminated stdout fragment stays capped at maxJobLogBytes.
	id3 := requestID()
	if err := mesh.store.Save(protocol.JobRecord{
		JobResult: protocol.JobResult{JobID: id3, Status: protocol.Running},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	type waitRes struct {
		job protocol.JobRecord
		ok  bool
	}
	done := make(chan waitRes, 1)
	go func() {
		job, ok := mesh.waitForJobLog(ctx, id3, "beyond")
		done <- waitRes{job, ok}
	}()
	waitUntil(t, "subscriber attached", func() bool {
		mesh.mu.Lock()
		defer mesh.mu.Unlock()
		s := mesh.logStreams[id3]
		return s != nil && len(s.subscribers) == 1
	})
	mesh.mu.Lock()
	stream3 := mesh.jobLogLocked(id3)
	part := strings.Repeat("x", 16<<10)
	for seq := uint64(1); seq <= 4; seq++ {
		stream3.append(protocol.JobLogPayload{JobID: id3, Stream: "stdout", Seq: seq, Chunk: part})
	}
	stream3.append(protocol.JobLogPayload{JobID: id3, Stream: "stdout", Seq: 5, Chunk: "beyond\n"})
	terminal := protocol.JobRecord{
		JobResult: protocol.JobResult{JobID: id3, Status: protocol.Succeeded},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	mesh.closeJobLogLocked(id3, &terminal)
	mesh.mu.Unlock()
	res := <-done
	if !res.ok || (res.job.Ready != nil && *res.job.Ready) {
		t.Fatalf("expected oversized stdout fragment to be capped, got ok=%v ready=%v line=%q", res.ok, res.job.Ready, res.job.MatchedLine)
	}
}
