package state

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"banyan/desktop/internal/host"
	"banyan/internal/hub"
	"banyan/internal/protocol"
)

func TestSessionPollingAndCallArtifacts(t *testing.T) {
	const topic = "topic"
	const node = "worker"
	firstID, olderID, runningID := strings.Repeat("1", 32), strings.Repeat("2", 32), strings.Repeat("3", 32)
	now := time.Now().UTC()
	first := protocol.JobRecord{
		JobResult: protocol.JobResult{JobID: firstID, Status: protocol.Succeeded, ArtifactID: "log", DiffPatch: "+first\n",
			Plugin:   &protocol.PluginOutput{Images: []protocol.MCPContent{{Data: "aW1hZ2U=", MIMEType: "image/png"}}},
			Transfer: &protocol.TransferResult{Files: []protocol.TransferFileResult{{Path: "original.go"}}}},
		NodeID: node, Session: &protocol.JobSession{ID: topic},
		Request: protocol.JobRequest{Args: []string{"original"}, Env: map[string]string{"A": "B"}},
	}
	older := protocol.JobRecord{JobResult: protocol.JobResult{JobID: olderID, Status: protocol.Failed}, NodeID: node}
	running := protocol.JobRecord{JobResult: protocol.JobResult{JobID: runningID, Status: protocol.Running}, NodeID: node}
	var stage, detailRequests, jobRequests atomic.Int32
	var blockList atomic.Bool
	startedList, stoppedList := make(chan struct{}), make(chan struct{})
	startedLog, stoppedLog := make(chan struct{}), make(chan struct{})
	cancelCalls := make(chan string, 1)
	detail := func() protocol.SessionDetail {
		version := stage.Load()
		result := protocol.SessionDetail{
			SessionSummary: protocol.SessionSummary{
				SessionID: topic, Status: protocol.Failed, JobCount: 2, NodeIDs: []string{node}, UpdatedAt: now,
			},
			Jobs: []protocol.JobRecord{first, older},
		}
		if version != 0 {
			active := running
			if version == 2 {
				active.Status = protocol.Cancelling
			}
			result.Jobs = append([]protocol.JobRecord{active}, result.Jobs...)
			result.Status, result.JobCount = active.Status, len(result.Jobs)
			result.UpdatedAt = now.Add(time.Duration(version) * time.Second)
		}
		return result
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(hub.Status{})
	})
	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		if blockList.CompareAndSwap(true, false) {
			close(startedList)
			<-r.Context().Done()
			close(stoppedList)
			return
		}
		q := r.URL.Query()
		w.Header().Set("X-Total-Count", "50")
		items := []protocol.SessionSummary{detail().SessionSummary}
		if q.Get("node_id") == node && q.Get("offset") == "30" && q.Get("status") == protocol.Failed {
			items = nil
		}
		_ = json.NewEncoder(w).Encode(items)
	})
	mux.HandleFunc("GET /api/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		detailRequests.Add(1)
		if r.PathValue("id") == "other" {
			_ = json.NewEncoder(w).Encode(protocol.SessionDetail{SessionSummary: protocol.SessionSummary{SessionID: "other"}})
			return
		}
		_ = json.NewEncoder(w).Encode(detail())
	})
	mux.HandleFunc("POST /api/sessions/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		cancelCalls <- r.PathValue("id")
		stage.Store(2)
		_ = json.NewEncoder(w).Encode(protocol.CancelSessionResponse{SessionID: topic, Cancelled: detail().Jobs[:1]})
	})
	mux.HandleFunc("GET /api/jobs", func(w http.ResponseWriter, _ *http.Request) {
		jobRequests.Add(1)
		_ = json.NewEncoder(w).Encode(detail().Jobs)
	})
	mux.HandleFunc("GET /api/artifacts/{node}/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("grep") == "slow" {
			close(startedLog)
			<-r.Context().Done()
			close(stoppedLog)
			return
		}
		_ = json.NewEncoder(w).Encode(protocol.ReadArtifactResponse{Lines: []string{"output"}})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	store := New(testConfigPaths(t), nil)
	defer store.Close()
	waitSnapshot(t, store, func(s AppSnapshot) bool { return s.Ready && !s.Busy })
	store.Connect(ConnectionInput{Mode: host.Control, Address: server.URL, Token: "test"})
	snap := waitSnapshot(t, store, func(s AppSnapshot) bool { return len(s.Sessions) == 1 })
	if snap.TaskViewMode != TaskViewSessions || snap.SessionsTotal != 50 || jobRequests.Load() != 0 {
		t.Fatalf("session view was not the default: %+v", snap)
	}
	store.SelectSession(topic)
	snap = waitSnapshot(t, store, func(s AppSnapshot) bool { return s.SelectedSession != nil })
	snap.Sessions[0].NodeIDs[0], snap.SelectedSession.NodeIDs[0] = "changed", "changed"
	snap.SelectedSession.Jobs[0].Request.Env["A"] = "changed"
	snap.SelectedSession.Jobs[0].Transfer.Files[0].Path = "changed"
	snap.SelectedSession.Jobs[0].Session.ID = "changed"
	snap = store.Snapshot()
	child := snap.SelectedSession.Jobs[0]
	if snap.Sessions[0].NodeIDs[0] != node || snap.SelectedSession.NodeIDs[0] != node ||
		child.Request.Env["A"] != "B" || child.Transfer.Files[0].Path != "original.go" || child.Session.ID != topic {
		t.Fatal("session snapshot leaked mutable data")
	}
	store.SelectSessionJob(child)
	store.LoadLogArtifact(node, "log", 1, 80, "")
	store.LoadDiffArtifact(node, "", 1, 80)
	store.LoadImageArtifact(node, InlineImageID(0))
	waitSnapshot(t, store, func(s AppSnapshot) bool {
		return s.SelectedSessionID == topic && s.SelectedJobID == firstID &&
			s.Log.Text == "output" && s.Diff.Text == "+first\n" && string(s.Image.Bytes()) == "image"
	})
	patch := make(chan string, 1)
	store.ReadFullDiff(func(text string, err error) {
		if err != nil {
			t.Error(err)
		}
		patch <- text
	})
	waitSessionSignal(t, patch, "+first\n")
	store.LoadLogArtifact(node, "log", 1, 80, "slow")
	waitSessionSignal(t, startedLog, struct{}{})
	store.SelectSessionJob(older)
	waitSessionSignal(t, stoppedLog, struct{}{})
	snap = store.Snapshot()
	if snap.SelectedSessionID != topic || snap.SelectedJobID != olderID ||
		snap.Log != (TextArtifact{}) || snap.Diff != (TextArtifact{}) || snap.Image.HasData() {
		t.Fatalf("child selection retained artifacts: %+v", snap)
	}

	stage.Store(1)
	store.RefreshJobs()
	snap = waitSnapshot(t, store, func(s AppSnapshot) bool {
		return s.SelectedSession != nil && s.SelectedSession.JobCount == 3
	})
	if detailRequests.Load() < 2 {
		t.Fatal("a terminal session did not refresh after a job was appended")
	}
	store.SelectSessionJob(snap.SelectedSession.Jobs[0])
	store.CancelSession(topic)
	waitSessionSignal(t, cancelCalls, topic)
	waitSnapshot(t, store, func(s AppSnapshot) bool {
		return !s.Busy && s.SelectedJob != nil && s.SelectedJob.Status == protocol.Cancelling &&
			s.SelectedSession != nil && s.SelectedSession.Status == protocol.Cancelling
	})
	store.FilterSessions(node, protocol.Failed)
	store.SessionPage(30)
	waitSnapshot(t, store, func(s AppSnapshot) bool {
		return s.SessionsOffset == 30 && s.SessionFilter.NodeID == node && len(s.Sessions) == 0 && s.SessionsTotal == 50
	})
	store.SelectSession("other")
	snap = waitSnapshot(t, store, func(s AppSnapshot) bool { return s.SelectedSession != nil && s.SelectedSession.SessionID == "other" })
	if snap.SelectedJob != nil || snap.SelectedJobID != "" {
		t.Fatal("switching sessions retained the previous child")
	}

	blockList.Store(true)
	store.RefreshJobs()
	waitSessionSignal(t, startedList, struct{}{})
	store.SetTaskViewMode(TaskViewJobs)
	waitSessionSignal(t, stoppedList, struct{}{})
	waitSnapshot(t, store, func(s AppSnapshot) bool { return s.TaskViewMode == TaskViewJobs && len(s.Jobs) == 3 })
	store.SetTaskViewMode(TaskViewSessions)
	waitSnapshot(t, store, func(s AppSnapshot) bool { return s.TaskViewMode == TaskViewSessions })
}

func waitSessionSignal[T comparable](t *testing.T, ch <-chan T, want T) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("got %v, want %v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %v", want)
	}
}

func TestSubmissionSelectsSessionAndJob(t *testing.T) {
	id := strings.Repeat("a", 32)
	job := protocol.JobRecord{
		JobResult: protocol.JobResult{JobID: id, Status: protocol.Succeeded},
		Session:   &protocol.JobSession{ID: "new-task"},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(hub.Status{})
	})
	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]protocol.SessionSummary{})
	})
	mux.HandleFunc("GET /api/jobs", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]protocol.JobRecord{job})
	})
	mux.HandleFunc("GET /api/sessions/new-task", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.SessionDetail{
			SessionSummary: protocol.SessionSummary{SessionID: job.Session.ID, Status: protocol.Succeeded}, Jobs: []protocol.JobRecord{job},
		})
	})
	mux.HandleFunc("POST /api/jobs/run", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(job)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	store := New(testConfigPaths(t), nil)
	defer store.Close()
	waitSnapshot(t, store, func(s AppSnapshot) bool { return s.Ready && !s.Busy })
	store.Connect(ConnectionInput{Mode: host.Control, Address: server.URL, Token: "test"})
	waitSnapshot(t, store, func(s AppSnapshot) bool { return s.Connection == Connected && !s.Busy })
	for _, mode := range []string{TaskViewSessions, TaskViewJobs} {
		store.SetTaskViewMode(mode)
		store.SessionPage(30)
		store.JobPage(30)
		store.SubmitCommand(protocol.JobRequest{Command: "fixture"})
		snap := waitSnapshot(t, store, func(s AppSnapshot) bool { return !s.Submitting && s.Submission.JobID == id })
		if snap.TaskViewMode != mode || snap.SelectedJobID != id || snap.SelectedJob == nil ||
			snap.SelectedSessionID != job.Session.ID || snap.SessionsOffset != 0 || snap.JobsOffset != 0 {
			t.Fatalf("submission did not select its session and job in %s mode: %+v", mode, snap)
		}
	}
}
