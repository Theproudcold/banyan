package state

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"banyan/desktop/internal/client"
	"banyan/desktop/internal/host"
	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
)

func liveTestStore(t *testing.T, handler http.Handler, mode host.Mode) *AppStore {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	api, err := client.New(server.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	s := &AppStore{
		api: api, ctx: ctx, cancel: cancel, windowVisible: true,
		snap:    AppSnapshot{Prefs: host.DesktopConfig{Mode: mode}, TaskViewMode: TaskViewJobs, Connection: Connecting},
		wake:    make(chan struct{}, 1),
		changes: make(chan struct{}, 1), visibilityChanged: make(chan struct{}, 1),
		streams: liveStreams{events: make(chan struct{}, 1), cadence: make(chan struct{}, 1)},
	}
	t.Cleanup(s.Close)
	s.wg.Go(func() { s.pollLoop(s.poll) })
	s.refresh()
	return s
}

func sseWrite(w http.ResponseWriter, kind string, data any) {
	encoded, _ := json.Marshal(data)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, encoded)
}

func TestClusterEventsRefreshAndReconnect(t *testing.T) {
	var attempts, statuses, watchdogs, routerReads, jobsReads atomic.Int32
	var unacked, nodeOnline atomic.Bool
	events := make(chan string, 64)
	breakStream := make(chan struct{})
	lastStreamClosed := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		sseWrite(w, "ready", struct{}{})
		w.(http.Flusher).Flush()
		if n == 1 {
			for {
				select {
				case <-r.Context().Done():
					return
				case <-breakStream:
					return
				case event := <-events:
					sseWrite(w, event, protocol.ClusterEvent{Type: event})
					w.(http.Flusher).Flush()
				}
			}
		}
		<-r.Context().Done()
		close(lastStreamClosed)
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, _ *http.Request) {
		statuses.Add(1)
		_ = json.NewEncoder(w).Encode(hub.Status{Nodes: []protocol.NodeInfo{{NodeID: "runner", Online: nodeOnline.Load()}}})
	})
	mux.HandleFunc("GET /api/jobs", func(w http.ResponseWriter, _ *http.Request) {
		jobsReads.Add(1)
		io.WriteString(w, "[]")
	})
	mux.HandleFunc("GET /api/watchdog", func(w http.ResponseWriter, _ *http.Request) {
		watchdogs.Add(1)
		_ = json.NewEncoder(w).Encode(protocol.WatchdogStatus{
			Alerts: []protocol.WatchdogAlert{{AlertID: "alert", Acknowledged: !unacked.Load()}},
		})
	})
	mux.HandleFunc("GET /api/router", func(w http.ResponseWriter, _ *http.Request) {
		routerReads.Add(1)
		io.WriteString(w, `{"enabled":true}`)
	})
	mux.HandleFunc("GET /api/router/threads", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "[]") })
	mux.HandleFunc("GET /api/triggers", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "[]") })
	s := liveTestStore(t, mux, host.Control)
	waitSnapshot(t, s, func(snap AppSnapshot) bool {
		return snap.SSEConnected && snap.Router != nil && watchdogs.Load() >= 2 && routerReads.Load() >= 2
	})
	baselineStatus, baselineJobs, baselineRouter := statuses.Load(), jobsReads.Load(), routerReads.Load()
	unacked.Store(true)
	for range 25 {
		events <- "watchdog.alert"
	}
	withAlert := waitSnapshot(t, s, func(snap AppSnapshot) bool { return snap.UnackedAlerts == 1 })
	withAlert.Watchdog.Alerts[0].AlertID = "modified"
	if s.Snapshot().Watchdog.Alerts[0].AlertID != "alert" || statuses.Load() != baselineStatus ||
		jobsReads.Load() != baselineJobs || routerReads.Load() != baselineRouter || watchdogs.Load() != 3 {
		t.Fatalf("watchdog burst was not coalesced and isolated: status=%d jobs=%d router=%d watchdog=%d",
			statuses.Load(), jobsReads.Load(), routerReads.Load(), watchdogs.Load())
	}
	if s.pollInterval() != 30*time.Second {
		t.Fatalf("streaming poll interval = %v", s.pollInterval())
	}
	s.SetWindowVisible(false)
	if s.pollInterval() != time.Minute {
		t.Fatalf("hidden streaming poll interval = %v", s.pollInterval())
	}
	nodeOnline.Store(true)
	close(breakStream)
	waitSnapshot(t, s, func(snap AppSnapshot) bool { return !snap.SSEConnected })
	if s.pollInterval() != 10*time.Second {
		t.Fatalf("hidden fallback poll interval = %v", s.pollInterval())
	}
	beforeReconnect := statuses.Load()
	waitSnapshot(t, s, func(snap AppSnapshot) bool {
		return attempts.Load() >= 2 && snap.SSEConnected && statuses.Load() > beforeReconnect &&
			len(snap.Nodes) == 1 && snap.Nodes[0].Online
	})
	s.publish(config.Config{}, host.DesktopConfig{}, nil, nil, "")
	select {
	case <-lastStreamClosed:
	case <-time.After(3 * time.Second):
		t.Fatal("changing connection did not cancel the event stream")
	}
	if snap := s.Snapshot(); snap.SSEConnected || snap.UnackedAlerts != 0 || snap.Router != nil {
		t.Fatalf("old data survived a connection change: %+v", snap.ClusterFeatures)
	}
}

func TestStreamRetryBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		var attempts []time.Duration
		retryStream(ctx, func() bool {
			attempts = append(attempts, time.Since(start))
			if len(attempts) == 8 {
				cancel()
			}
			return len(attempts) == 7
		})
		want := []time.Duration{0, 1, 3, 7, 15, 30, 45, 46}
		for i := range want {
			want[i] *= time.Second
		}
		if !reflect.DeepEqual(attempts, want) {
			t.Fatalf("attempts = %v, want %v", attempts, want)
		}
	})
}

func TestSelectedJobStreamsReplayAndFinalRecord(t *testing.T) {
	const first = "30000000000000000000000000000011"
	const second = "30000000000000000000000000000012"
	stopFirst := make(chan struct{})
	firstCancelled := make(chan struct{})
	finishSecond := make(chan struct{})
	secondCancelled := make(chan struct{})
	var firstAttempts, secondAttempts atomic.Int32
	var secondDone atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "{}") })
	mux.HandleFunc("GET /api/jobs", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "[]") })
	record := func(id string, terminal bool) protocol.JobRecord {
		job := protocol.JobRecord{JobResult: protocol.JobResult{JobID: id, Status: protocol.Running}}
		if terminal {
			job.Status, job.ArtifactID = protocol.Succeeded, "final-log"
		}
		return job
	}
	mux.HandleFunc("GET /api/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		_ = json.NewEncoder(w).Encode(record(id, id == second && secondDone.Load()))
	})
	mux.HandleFunc("GET /api/jobs/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		w.Header().Set("Content-Type", "text/event-stream")
		sseWrite(w, "status", record(id, false))
		if id == first {
			sseWrite(w, "log", protocol.JobLogPayload{JobID: id, Seq: 1, Chunk: "一\n"})
			if firstAttempts.Add(1) == 1 {
				w.(http.Flusher).Flush()
				select {
				case <-stopFirst:
				case <-r.Context().Done():
				}
				return
			}
			sseWrite(w, "log", protocol.JobLogPayload{JobID: id, Seq: 2, Chunk: "二\n"})
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(firstCancelled)
			return
		}
		secondAttempts.Add(1)
		sseWrite(w, "log", protocol.JobLogPayload{JobID: id, Seq: 1, Chunk: "新的输出\n"})
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			return
		case <-finishSecond:
		}
		secondDone.Store(true)
		sseWrite(w, "log", protocol.JobLogPayload{JobID: id, Seq: 2, Chunk: "完成\n"})
		sseWrite(w, "done", record(id, true))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(secondCancelled)
	})
	s := liveTestStore(t, mux, host.Control)
	waitSnapshot(t, s, func(snap AppSnapshot) bool { return snap.Connection == Connected })
	s.SelectJob(first)
	waitSnapshot(t, s, func(snap AppSnapshot) bool { return snap.LiveLog.Connected && snap.LiveLog.Text == "一\n" })
	close(stopFirst)
	waitSnapshot(t, s, func(snap AppSnapshot) bool { return !snap.LiveLog.Connected })
	waitSnapshot(t, s, func(snap AppSnapshot) bool { return snap.LiveLog.Text == "一\n二\n" })
	s.SelectJob(second)
	select {
	case <-firstCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("previous job stream not cancelled")
	}
	waitSnapshot(t, s, func(snap AppSnapshot) bool { return snap.LiveLog.Text == "新的输出\n" })
	close(finishSecond)
	final := waitSnapshot(t, s, func(snap AppSnapshot) bool {
		return snap.SelectedJob != nil && snap.SelectedJob.Terminal() && !snap.LiveLog.Connected
	})
	if final.LiveLog.Text != "新的输出\n完成\n" || final.SelectedJob.ArtifactID != "final-log" || secondAttempts.Load() != 1 {
		t.Fatalf("terminal handoff lost data: %+v, %+v", final.LiveLog, final.SelectedJob)
	}
	select {
	case <-secondCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("done did not release the job stream")
	}
}

func TestLiveLogBoundAndSequence(t *testing.T) {
	var log LiveJobLog
	log.append(protocol.JobLogPayload{Seq: 1, Chunk: "first"})
	log.append(protocol.JobLogPayload{Seq: 1, Chunk: "duplicate"})
	if log.Text != "first" {
		t.Fatalf("duplicate replay was appended: %+v", log)
	}
	log.append(protocol.JobLogPayload{Seq: 3, Chunk: strings.Repeat("界", maxLiveLogBytes) + "last"})
	if !log.Clipped || !log.Gap || len(log.Text) > maxLiveLogBytes || !utf8.ValidString(log.Text) || !strings.HasSuffix(log.Text, "last") {
		t.Fatalf("bad tail: clipped=%v gap=%v bytes=%d", log.Clipped, log.Gap, len(log.Text))
	}
}

func TestWorkerOnlyNeverFetchesAdminFeatures(t *testing.T) {
	var selfReads, adminCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	mux.HandleFunc("GET /api/worker/self", func(w http.ResponseWriter, _ *http.Request) {
		selfReads.Add(1)
		_ = json.NewEncoder(w).Encode(hub.WorkerSelf{NodeID: "worker", Node: &protocol.NodeInfo{NodeID: "worker", Online: true}})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		adminCalls.Add(1)
		t.Errorf("worker mode requested %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusUnauthorized)
	})
	s := liveTestStore(t, mux, host.Worker)
	waitSnapshot(t, s, func(snap AppSnapshot) bool { return snap.Connection == Connected && snap.WorkerOnly })
	s.SetTaskViewMode(TaskViewWorkflows)
	s.ScanWatchdog()
	s.AckWatchdogAlert("alert", "ack")
	s.SelectWorkflow("wf")
	s.SubmitWorkflow(protocol.WorkflowRequest{})
	s.CancelWorkflow("wf")
	s.SetRouterThreadState("thread", "closed")
	s.EmitTrigger(protocol.TriggerEvent{})
	s.RefreshTokens()
	s.IssueToken("worker")
	s.RevokeToken("worker")
	s.RefreshJobs()
	waitSnapshot(t, s, func(snap AppSnapshot) bool { return selfReads.Load() >= 2 })
	if snap := s.Snapshot(); snap.SSEConnected || snap.AuthFailed || snap.Submitting || snap.AdminBusy != "" ||
		snap.SelectedWorkflowID != "" || snap.TaskViewMode == TaskViewWorkflows || adminCalls.Load() != 0 {
		t.Fatalf("worker mode exposed admin state: %+v", snap.ClusterFeatures)
	}
}

func TestEventFamilies(t *testing.T) {
	for kind, want := range map[string]refreshTopics{
		"ready": topicAll, "node.online": topicNodes, "node.capabilities_changed": topicNodes,
		"job.updated": topicJobs | topicNodes | topicWatchdog, "workflow.updated": topicWorkflows | topicJobs,
		"watchdog.alert": topicWatchdog, "trigger.received": topicRouter, "router.thread_updated": topicRouter, "unknown": 0,
	} {
		if got := eventTopics(kind); got != want {
			t.Errorf("%s refreshes %08b, want %08b", kind, got, want)
		}
	}
}

func TestTokenOperationsKeepPlaintextOutOfLists(t *testing.T) {
	var issued, revoked atomic.Bool
	requestedIssue := make(chan struct{})
	completeIssue := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "{}") })
	mux.HandleFunc("GET /api/jobs", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "[]") })
	mux.HandleFunc("GET /api/tokens", func(w http.ResponseWriter, _ *http.Request) {
		tokens := []hub.TokenInfo{{NodeID: "configured", Source: "config"}}
		if issued.Load() && !revoked.Load() {
			tokens = append(tokens, hub.TokenInfo{NodeID: "runner", Source: "store"})
		}
		_ = json.NewEncoder(w).Encode(tokens)
	})
	mux.HandleFunc("POST /api/tokens", func(w http.ResponseWriter, r *http.Request) {
		if !issued.Swap(true) {
			close(requestedIssue)
			select {
			case <-r.Context().Done():
				return
			case <-completeIssue:
			}
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(hub.IssuedToken{NodeID: "runner", Token: "once"})
	})
	mux.HandleFunc("DELETE /api/tokens/runner", func(w http.ResponseWriter, _ *http.Request) {
		revoked.Store(true)
		w.WriteHeader(http.StatusNoContent)
	})
	s := liveTestStore(t, mux, host.Control)
	waitSnapshot(t, s, func(snap AppSnapshot) bool { return snap.Connection == Connected })
	s.RefreshTokens()
	waitSnapshot(t, s, func(snap AppSnapshot) bool { return len(snap.Tokens) == 1 })
	s.IssueToken("runner")
	select {
	case <-requestedIssue:
	case <-time.After(3 * time.Second):
		t.Fatal("token issuance did not start")
	}
	s.ClearIssuedToken()
	close(completeIssue)
	waitSnapshot(t, s, func(snap AppSnapshot) bool {
		return len(snap.Tokens) == 2 && snap.AdminBusy == "" && snap.IssuedToken == nil
	})
	s.IssueToken("runner")
	snap := waitSnapshot(t, s, func(snap AppSnapshot) bool { return snap.IssuedToken != nil })
	snap.IssuedToken.Token = "changed"
	if s.Snapshot().IssuedToken.Token != "once" {
		t.Fatal("snapshot shares issued credential")
	}
	s.RevokeToken("runner")
	waitSnapshot(t, s, func(snap AppSnapshot) bool {
		return revoked.Load() && snap.IssuedToken == nil && len(snap.Tokens) == 1
	})
}
