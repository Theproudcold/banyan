package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/ws"
)

func watchdogTestHub(t *testing.T, settings config.WatchdogConfig) (*Hub, *httptest.Server, func(time.Duration)) {
	t.Helper()
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir, cfg.Watchdog = sessionToken, t.TempDir(), settings
	cfg.Watchdog.ScanIntervalSec = max(1, settings.ScanIntervalSec)
	if settings.ScanIntervalSec == 0 {
		cfg.Watchdog.ScanIntervalSec = 3600
	}
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	hub, err := New(cfg, func(h *Hub) {
		h.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(hub)
	t.Cleanup(server.Close)
	t.Cleanup(hub.Close)
	return hub, server, func(elapsed time.Duration) { clock.Add(int64(elapsed)) }
}

func watchdogWorker(t *testing.T, server *httptest.Server, node string, caps ...string) *ws.Conn {
	t.Helper()
	conn, _ := registerTestWorker(t, server, sessionToken, protocol.NodeInfo{
		NodeID: node, Role: protocol.Runner, Capabilities: caps,
	})
	return conn
}

func watchdogFrame(t *testing.T, conn *ws.Conn, kind protocol.MessageType, id string) protocol.Envelope {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	frame, err := readEnvelope(conn)
	if err != nil || frame.Type != kind || (id != "" && frame.RequestID != id) {
		t.Fatalf("wanted %s for job %s, got %+v (%v)", kind, id, frame, err)
	}
	return frame
}

func watchdogCommand(t *testing.T, server *httptest.Server, node string, conn *ws.Conn, run bool) protocol.JobRecord {
	t.Helper()
	var job protocol.JobRecord
	apiRequest(t, server, sessionToken, http.MethodPost, "/api/jobs/run", protocol.JobRequest{
		Command: "fixture", Args: []string{"value"}, Stdin: "input", ThreadRef: "watchdog-thread",
		SessionID: "watchdog-session", Selector: protocol.ScheduleSelector{TargetNode: node},
	}, http.StatusAccepted, &job)
	watchdogFrame(t, conn, protocol.DispatchJob, job.JobID)
	if run {
		sendTestWorker(t, conn, protocol.JobAckMessage, job.JobID, node, protocol.JobAck{JobID: job.JobID})
		workerHeartbeatBarrier(t, conn, node)
	}
	return job
}

func watchdogScan(t *testing.T, hub *Hub) protocol.WatchdogStatus {
	t.Helper()
	var status protocol.WatchdogStatus
	sessionRequest(t, hub, http.MethodPost, "/api/watchdog/scan", "", nil, http.StatusOK, &status)
	return status
}

func watchdogAlertFor(t *testing.T, status protocol.WatchdogStatus, jobID, kind string) protocol.WatchdogAlert {
	t.Helper()
	for _, alert := range status.Alerts {
		if alert.JobID == jobID && alert.Kind == kind {
			return alert
		}
	}
	t.Fatalf("missing %s alert for %s in %+v", kind, jobID, status.Alerts)
	return protocol.WatchdogAlert{}
}

func watchdogHealthFor(t *testing.T, status protocol.WatchdogStatus, jobID string) protocol.WatchdogJobHealth {
	t.Helper()
	for _, health := range status.ActiveJobs {
		if health.JobID == jobID {
			return health
		}
	}
	t.Fatalf("missing job %s in %+v", jobID, status.ActiveJobs)
	return protocol.WatchdogJobHealth{}
}

func TestWatchdogStallAndDispatch(t *testing.T) {
	hub, server, advance := watchdogTestHub(t, config.WatchdogConfig{StallTimeoutSec: 10, DispatchTimeoutSec: 20})
	conn := watchdogWorker(t, server, "worker")
	running := watchdogCommand(t, server, "worker", conn, true)
	dispatched := watchdogCommand(t, server, "worker", conn, false)
	advance(9 * time.Second)
	if status := watchdogScan(t, hub); len(status.Alerts) != 0 {
		t.Fatalf("premature alerts: %+v", status.Alerts)
	}
	chunk := "still working\n"
	sendTestWorker(t, conn, protocol.JobLogChunk, running.JobID, "worker", protocol.JobLogPayload{JobID: running.JobID, Chunk: chunk, Seq: 1})
	workerHeartbeatBarrier(t, conn, "worker")
	advance(9 * time.Second)
	status := watchdogScan(t, hub)
	health := watchdogHealthFor(t, status, running.JobID)
	if len(status.Alerts) != 0 || health.IdleSec != 9 || health.OutputBytes != uint64(len(chunk)) {
		t.Fatalf("live output did not reset idle time: %+v", status)
	}
	advance(2 * time.Second)
	status = watchdogScan(t, hub)
	alert := watchdogAlertFor(t, status, running.JobID, protocol.WatchdogStalled)
	watchdogAlertFor(t, status, dispatched.JobID, protocol.WatchdogDispatchTimeout)
	advance(time.Second)
	scanned := watchdogScan(t, hub)
	updated := watchdogAlertFor(t, scanned, running.JobID, protocol.WatchdogStalled)
	if len(scanned.Alerts) != 2 || scanned.ScanCount != 4 || updated.AlertID != alert.AlertID ||
		!updated.UpdatedAt.After(alert.UpdatedAt) || updated.ActionTaken != protocol.WatchdogActionAlert {
		t.Fatalf("alerts were not deduplicated: %+v", scanned)
	}
}

func TestWatchdogPersistsAlertAndAcknowledgement(t *testing.T) {
	cfg := config.Defaults()
	cfg.DataDir, cfg.Token = t.TempDir(), sessionToken
	cfg.Watchdog.DispatchTimeoutSec = 1
	cfg.Watchdog.ScanIntervalSec = 3600
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	mesh, err := New(cfg, func(h *Hub) {
		h.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)
	conn := watchdogWorker(t, server, "worker")
	job := watchdogCommand(t, server, "worker", conn, false)
	clock.Store(job.CreatedAt.Add(2 * time.Second).UnixNano())
	alert := watchdogAlertFor(t, watchdogScan(t, mesh), job.JobID, protocol.WatchdogDispatchTimeout)
	alertPath := filepath.Join(cfg.DataDir, "watchdog", "alerts.json")
	readDisk := func(acknowledged bool) {
		t.Helper()
		data, err := os.ReadFile(alertPath)
		if err != nil {
			t.Fatal(err)
		}
		var alerts []protocol.WatchdogAlert
		if err := json.Unmarshal(data, &alerts); err != nil || len(alerts) != 1 || alerts[0].AlertID != alert.AlertID ||
			alerts[0].Acknowledged != acknowledged {
			t.Fatalf("unexpected persisted alerts: %s (%v)", data, err)
		}
	}
	readDisk(false)
	sessionRequest(t, mesh, http.MethodPost, "/api/watchdog/alerts/"+alert.AlertID+"/ack", "", nil, http.StatusOK, nil)
	readDisk(true)
	mesh.Close()
	server.Close()

	reopened, _ := startTokenTestHub(t, cfg)
	var status protocol.WatchdogStatus
	sessionRequest(t, reopened, http.MethodGet, "/api/watchdog", "", nil, http.StatusOK, &status)
	restored := watchdogAlertFor(t, status, job.JobID, protocol.WatchdogDispatchTimeout)
	if restored.AlertID != alert.AlertID || !restored.Acknowledged || !restored.DetectedAt.Equal(alert.DetectedAt) {
		t.Fatalf("alert was changed after restarting: %+v", restored)
	}
	reopened.mu.Lock()
	active := len(reopened.watchdog.activeKeys)
	reopened.mu.Unlock()
	if active != 0 {
		t.Fatalf("restarted watchdog loaded %d active anomaly keys", active)
	}
}

func TestOpenWatchdogBoundsAndValidatesHistory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "watchdog", "alerts.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	alerts := make([]protocol.WatchdogAlert, 0, maxWatchdogAlerts+3)
	for i := range maxWatchdogAlerts + 1 {
		at := now.Add(time.Duration(i) * time.Second)
		alerts = append(alerts, protocol.WatchdogAlert{
			AlertID: requestID(), JobID: requestID(), Kind: protocol.WatchdogStalled,
			ActionTaken: protocol.WatchdogActionAlert, DetectedAt: at, UpdatedAt: at,
		})
	}
	invalid := alerts[0]
	invalid.Kind, invalid.UpdatedAt = "invalid", now.Add(time.Hour)
	alerts = append(alerts, alerts[1], invalid)
	raw, err := json.Marshal(alerts)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	watchdog, err := openWatchdog(dir, config.WatchdogConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer watchdog.cancel()
	_, hasOldest := watchdog.alerts[watchdogKey{alerts[0].JobID, alerts[0].Kind}]
	_, hasNewest := watchdog.alerts[watchdogKey{alerts[maxWatchdogAlerts].JobID, alerts[maxWatchdogAlerts].Kind}]
	if len(watchdog.alerts) != maxWatchdogAlerts || hasOldest || !hasNewest || len(watchdog.activeKeys) != 0 {
		t.Fatalf("unexpected loaded history: %d alerts, oldest=%t, newest=%t", len(watchdog.alerts), hasOldest, hasNewest)
	}
}

func TestWatchdogErrorLoop(t *testing.T) {
	hub, server, _ := watchdogTestHub(t, config.WatchdogConfig{RepeatErrorThreshold: 3})
	conn := watchdogWorker(t, server, "worker")
	job := watchdogCommand(t, server, "worker", conn, true)
	send := func(seq uint64, chunk string) {
		sendTestWorker(t, conn, protocol.JobLogChunk, job.JobID, "worker", protocol.JobLogPayload{JobID: job.JobID, Chunk: chunk, Seq: seq})
		workerHeartbeatBarrier(t, conn, "worker")
	}
	send(1, strings.Repeat("17 all services healthy\n", 20))
	if status := watchdogScan(t, hub); len(status.Alerts) != 0 {
		t.Fatalf("normal messages raised an alert: %+v", status.Alerts)
	}
	send(2, "[2026-12-04T10:00:00Z] 0xFFAB ERROR: connect failed\n2026-12-04T10:00:01Z 15 error: connect ")
	send(3, "failed\n[2026-12-04 10:00:02] 26 ERROR: connect failed\n")
	status := watchdogScan(t, hub)
	alert := watchdogAlertFor(t, status, job.JobID, protocol.WatchdogErrorLoop)
	if !strings.Contains(strings.ToLower(alert.SampleLine), "connect failed") || !strings.Contains(alert.Detail, "3 times") {
		t.Fatalf("error loop = %+v", alert)
	}
}

func TestWatchdogCancelPolicyAndSSE(t *testing.T) {
	hub, server, advance := watchdogTestHub(t, config.WatchdogConfig{Action: "cancel", StallTimeoutSec: 10})
	conn := watchdogWorker(t, server, "worker")
	events := openClusterEvents(t, server, sessionToken)
	job := watchdogCommand(t, server, "worker", conn, true)
	advance(10 * time.Second)
	status := watchdogScan(t, hub)
	alert := watchdogAlertFor(t, status, job.JobID, protocol.WatchdogStalled)
	watchdogFrame(t, conn, protocol.CancelJob, job.JobID)
	if alert.ActionTaken != "cancel" || watchdogHealthFor(t, status, job.JobID).Status != protocol.Cancelling {
		t.Fatalf("cancel policy = %+v", status)
	}
	for {
		kind, data := readTestEvent(t, events)
		if kind == "watchdog.alert" {
			var event protocol.ClusterEvent
			if err := json.Unmarshal(data, &event); err != nil || event.AlertID != alert.AlertID ||
				event.JobID != job.JobID || event.NodeID != job.NodeID || event.SessionID != job.Session.ID || event.Summary == "" {
				t.Fatalf("watchdog SSE event: %s (%v)", data, err)
			}
			break
		}
	}
}

func TestWatchdogRetryPolicy(t *testing.T) {
	hub, server, advance := watchdogTestHub(t, config.WatchdogConfig{
		Action: "retry", OfflineGraceSec: 10, StallTimeoutSec: 20, MaxRetries: 1,
	})
	primary := watchdogWorker(t, server, "primary")
	backup := watchdogWorker(t, server, "backup")
	job := watchdogCommand(t, server, "primary", primary, true)
	_ = primary.Close()
	waitUntil(t, "watchdog primary disconnect", func() bool { return !hub.IsNodeOnline("primary") })
	advance(9 * time.Second)
	if status := watchdogScan(t, hub); len(status.Alerts) != 0 {
		t.Fatalf("offline grace did not apply: %+v", status)
	}
	advance(time.Second)
	status := watchdogScan(t, hub)
	alert := watchdogAlertFor(t, status, job.JobID, protocol.WatchdogNodeOffline)
	if alert.ActionTaken != "retry" || !protocol.ValidJobID(alert.ReplacementJobID) ||
		watchdogHealthFor(t, status, job.JobID).Status != protocol.Cancelling {
		t.Fatalf("retry policy = %+v", status)
	}
	frame := watchdogFrame(t, backup, protocol.DispatchJob, alert.ReplacementJobID)
	var request protocol.JobRequest
	if err := json.Unmarshal(frame.Payload, &request); err != nil || request.ParentJobID != job.JobID ||
		request.ThreadRef != "watchdog-thread" || request.Selector.TargetNode != "" ||
		request.Command != "fixture" || request.Stdin != "input" || !slices.Equal(request.Args, []string{"value"}) {
		t.Fatalf("retry dispatch = %+v (%v)", request, err)
	}
	replacement, ok := hub.store.Get(alert.ReplacementJobID)
	if !ok || replacement.NodeID != "backup" || replacement.Session.ID != job.Session.ID {
		t.Fatalf("replacement = %+v", replacement)
	}
	sendTestWorker(t, backup, protocol.JobAckMessage, replacement.JobID, "backup", protocol.JobAck{JobID: replacement.JobID})
	workerHeartbeatBarrier(t, backup, "backup")
	advance(20 * time.Second)
	status = watchdogScan(t, hub)
	exhausted := watchdogAlertFor(t, status, replacement.JobID, protocol.WatchdogStalled)
	watchdogFrame(t, backup, protocol.CancelJob, replacement.JobID)
	if exhausted.ReplacementJobID != "" || exhausted.ActionTaken != "cancel" || !strings.Contains(exhausted.Detail, "retry limit") || len(hub.store.List()) != 2 {
		t.Fatalf("retry limit did not apply: %+v", exhausted)
	}
}

func TestWatchdogManualActions(t *testing.T) {
	disabled := false
	hub, server, advance := watchdogTestHub(t, config.WatchdogConfig{Enabled: &disabled, StallTimeoutSec: 10})
	conn := watchdogWorker(t, server, "worker")
	job := watchdogCommand(t, server, "worker", conn, true)
	advance(10 * time.Second)
	status := watchdogScan(t, hub)
	alert := watchdogAlertFor(t, status, job.JobID, protocol.WatchdogStalled)
	path := "/api/watchdog/alerts/" + alert.AlertID + "/ack"
	var ack protocol.WatchdogAlert
	sessionRequest(t, hub, http.MethodPost, path, "", nil, http.StatusOK, &ack)
	if !ack.Acknowledged || ack.ActionTaken != "alert" || status.Enabled {
		t.Fatalf("manual acknowledgement = %+v", ack)
	}
	sessionRequest(t, hub, http.MethodPost, path, `{"action":"invalid"}`, nil, http.StatusBadRequest, nil)
	sessionRequest(t, hub, http.MethodPost, path, `{"action":"cancel"}`, nil, http.StatusOK, &ack)
	watchdogFrame(t, conn, protocol.CancelJob, job.JobID)
	if !ack.Acknowledged || ack.ActionTaken != "cancel" {
		t.Fatalf("manual cancellation = %+v", ack)
	}
	sendTestWorker(t, conn, protocol.JobResultMessage, job.JobID, "worker", protocol.JobResult{JobID: job.JobID, Status: protocol.Cancelled})
	watchdogFrame(t, conn, protocol.JobAckMessage, job.JobID)
	sessionRequest(t, hub, http.MethodPost, path, `{"action":"retry"}`, nil, http.StatusOK, &ack)
	if !ack.Acknowledged || ack.ActionTaken != "retry" || ack.ReplacementJobID == "" {
		t.Fatalf("manual retry = %+v", ack)
	}
	watchdogFrame(t, conn, protocol.DispatchJob, ack.ReplacementJobID)
	sessionRequest(t, hub, http.MethodPost, path, `{"action":"retry"}`, nil, http.StatusOK, &ack)
	if len(hub.store.List()) != 2 {
		t.Fatal("ack retry dispatched twice for the same job")
	}
	var read protocol.WatchdogStatus
	sessionRequest(t, hub, http.MethodGet, "/api/watchdog", "", nil, http.StatusOK, &read)
	if read.ScanCount != 1 || !read.Alerts[0].Acknowledged || read.Alerts[0].ReplacementJobID != ack.ReplacementJobID {
		t.Fatalf("GET watchdog = %+v", read)
	}
}

func TestWatchdogRetryWorkflowAgent(t *testing.T) {
	hub, server, advance := watchdogTestHub(t, config.WatchdogConfig{Action: "retry", OfflineGraceSec: 10})
	primary := watchdogWorker(t, server, "primary", "agent:fixture")
	backup := watchdogWorker(t, server, "backup", "agent:fixture")
	first := expectAgentDispatch(t, primary)
	workflow := submitWorkflow(t, server, protocol.WorkflowRequest{
		Mode: protocol.WorkflowRelay, RepoPath: agentFixtureRepo(t), Prompt: "fixture", ThreadRef: "agent-thread",
		Stages: []protocol.WorkflowStageSpec{
			{Agent: "fixture", Selector: protocol.ScheduleSelector{TargetNode: "primary"}},
			{Agent: "fixture", Model: "original-model", Selector: protocol.ScheduleSelector{TargetNode: "primary"}},
		},
	})
	draft := <-first
	if draft.JobID == "" {
		t.Fatal("original job was not dispatched")
	}
	const patch = "diff --git a/fixture.txt b/fixture.txt\n--- a/fixture.txt\n+++ b/fixture.txt\n@@ -1 +1 @@\n-fixture\n+draft\n"
	branch := "banyan/" + draft.JobID
	sendTestWorker(t, primary, protocol.JobResultMessage, draft.JobID, "primary", protocol.JobResult{
		JobID: draft.JobID, Status: protocol.Succeeded, DiffPatch: patch, Sync: &protocol.SyncResponse{Branch: branch},
	})
	watchdogFrame(t, primary, protocol.JobAckMessage, draft.JobID)
	job := <-expectAgentDispatch(t, primary)
	var continuation protocol.RemoteAgentRequest
	if err := json.Unmarshal(job.Payload, &continuation); err != nil || continuation.BaseBranch != branch {
		t.Fatalf("workflow continuation did not use the draft branch: %+v (%v)", continuation, err)
	}
	_ = primary.Close()
	waitUntil(t, "agent worker offline", func() bool { return !hub.IsNodeOnline("primary") })
	advance(10 * time.Second)
	second := expectAgentDispatch(t, backup)
	status := watchdogScan(t, hub)
	alert := watchdogAlertFor(t, status, job.JobID, protocol.WatchdogNodeOffline)
	retry := <-second
	if retry.JobID == "" || alert.ReplacementJobID != retry.JobID || retry.ParentJobID != job.JobID || retry.ThreadRef != job.ThreadRef {
		t.Fatalf("agent was not retried: %+v, %+v", alert, retry)
	}
	var input protocol.RemoteAgentRequest
	if err := json.Unmarshal(retry.Payload, &input); err != nil || input.Model != "original-model" || input.Snapshot == nil ||
		input.BaseBranch != "" || input.ContinueJobID != "" || !input.IncludeOverlay || string(input.Snapshot.DiffPatch) != patch {
		t.Fatalf("retried agent parameters = %+v (%v)", input, err)
	}
	sendTestWorker(t, backup, protocol.JobResultMessage, retry.JobID, "backup", protocol.JobResult{JobID: retry.JobID, Status: protocol.Succeeded})
	watchdogFrame(t, backup, protocol.JobAckMessage, retry.JobID)
	final := waitWorkflow(t, hub, workflow.WorkflowID)
	if final.Status != protocol.Succeeded || final.Stages[1].JobID != retry.JobID || final.Stages[1].NodeID != "backup" {
		t.Fatalf("workflow lost the replacement: %+v", final)
	}
}

func TestWatchdogBackgroundAndClose(t *testing.T) {
	hub, _, _ := watchdogTestHub(t, config.WatchdogConfig{ScanIntervalSec: 1})
	waitUntil(t, "a background watchdog scan", func() bool { return hub.watchdogStatus().ScanCount > 0 })
	hub.Close()
	select {
	case <-hub.watchdogDone:
	default:
		t.Fatal("Hub.Close did not join the watchdog")
	}
	if err := hub.scanWatchdog(context.Background()); err == nil {
		t.Fatal("closed watchdog accepted a scan")
	}
}

func TestWatchdogAlertCapacityAndValidation(t *testing.T) {
	for _, settings := range []config.WatchdogConfig{
		{ScanIntervalSec: -1}, {StallTimeoutSec: -1}, {OfflineGraceSec: -1},
		{DispatchTimeoutSec: -1}, {RepeatErrorThreshold: -1}, {Action: "invalid"}, {MaxRetries: -1},
	} {
		if hub, err := New(config.Config{DataDir: t.TempDir(), Token: sessionToken, Watchdog: settings}); err == nil {
			hub.Close()
			t.Fatalf("invalid watchdog config accepted: %+v", settings)
		}
	}
	hub, _, _ := watchdogTestHub(t, config.WatchdogConfig{})
	first := time.Now()
	oldest := protocol.JobRecord{JobResult: protocol.JobResult{JobID: requestID()}}
	anomaly := watchdogAnomaly{kind: protocol.WatchdogStalled}
	hub.recordWatchdogAlert(first, oldest, "", anomaly)
	for i := range maxWatchdogAlerts + 2 {
		job := protocol.JobRecord{JobResult: protocol.JobResult{JobID: requestID()}}
		hub.recordWatchdogAlert(first.Add(time.Duration(i)*time.Second), job, "", watchdogAnomaly{kind: protocol.WatchdogStalled})
	}
	if _, created := hub.recordWatchdogAlert(first.Add(time.Hour), oldest, "", anomaly); created {
		t.Fatal("an active evicted alert was raised again")
	}
	status := hub.watchdogStatus()
	if len(status.Alerts) != maxWatchdogAlerts || status.Alerts[len(status.Alerts)-1].DetectedAt.Before(first.Add(2*time.Second)) {
		t.Fatalf("bounded alert retention kept %d alerts with an incorrect cutoff", len(status.Alerts))
	}
}

func TestWatchdogRetryPinsOperatorACLAndSkipsSucceeded(t *testing.T) {
	hub, server, advance := watchdogTestHub(t, config.WatchdogConfig{
		Action: "retry", OfflineGraceSec: 10, StallTimeoutSec: 20, MaxRetries: 1,
	})
	primary := watchdogWorker(t, server, "node-a")
	_ = watchdogWorker(t, server, "node-b")
	spec := retrySpec{pinnedNode: "node-a"}
	job, _, err := hub.dispatchWithRetry(protocol.JobRequest{
		Command: "fixture", Selector: protocol.ScheduleSelector{TargetNode: "node-a"},
	}, "node-a", sessionInput{}, spec)
	if err != nil {
		t.Fatal(err)
	}
	watchdogFrame(t, primary, protocol.DispatchJob, job.JobID)
	sendTestWorker(t, primary, protocol.JobAckMessage, job.JobID, "node-a", protocol.JobAck{JobID: job.JobID})
	workerHeartbeatBarrier(t, primary, "node-a")
	_ = primary.Close()
	waitUntil(t, "node-a disconnect", func() bool { return !hub.IsNodeOnline("node-a") })
	advance(10 * time.Second)
	status := watchdogScan(t, hub)
	alert := watchdogAlertFor(t, status, job.JobID, protocol.WatchdogNodeOffline)
	if alert.ReplacementJobID != "" || !strings.Contains(alert.Detail, "pinned node") {
		t.Fatalf("operator-pinned retry escaped to another node: %+v", alert)
	}
	if len(hub.store.List()) != 1 {
		t.Fatalf("unexpected replacement job dispatched: %d", len(hub.store.List()))
	}

	// Verify automatic retry refuses to dispatch when original already succeeded.
	backup := watchdogWorker(t, server, "node-c")
	job2 := watchdogCommand(t, server, "node-c", backup, true)
	sendTestWorker(t, backup, protocol.JobResultMessage, job2.JobID, "node-c", protocol.JobResult{JobID: job2.JobID, Status: protocol.Succeeded})
	watchdogFrame(t, backup, protocol.JobAckMessage, job2.JobID)
	waitUntil(t, "job2 succeeded", func() bool {
		rec, ok := hub.store.Get(job2.JobID)
		return ok && rec.Status == protocol.Succeeded
	})
	hub.mu.Lock()
	saved := hub.watchdog.retries[job2.JobID]
	hub.mu.Unlock()
	if _, err := hub.retryWatchdogJob(t.Context(), job2, saved, true); err == nil {
		t.Fatal("automatic retry dispatched after original job succeeded")
	}
}
