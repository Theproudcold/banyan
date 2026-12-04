package hub

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
)

func TestJobStoreSessionIndexInvariants(t *testing.T) {
	dir := t.TempDir()
	open := func() *JobStore {
		t.Helper()
		store, err := OpenJobStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	store := open()
	now := time.Now().UTC()
	const first, second, moved = "auto-first", "auto-second", "explicit-moved"
	for i, sample := range []struct {
		session string
		origin  string
		owner   string
		status  string
		age     time.Duration
	}{
		{first, protocol.OriginAPI, "a", protocol.Succeeded, 3 * time.Hour},
		{first, protocol.OriginAPI, "a", protocol.Running, time.Hour},
		{second, protocol.OriginAPI, "a", protocol.Running, time.Hour},
		{second, protocol.OriginAPI, "b", protocol.Succeeded, 2 * time.Hour},
		{second, protocol.OriginMCP, "a", protocol.Running, 0},
		{second, protocol.OriginAPI, "a", protocol.Succeeded, 0}, // explicit
		{"", "", "", protocol.Succeeded, 3 * time.Hour},          // legacy, no Session
		{"", protocol.OriginAPI, "a", protocol.Running, 0},       // empty Session.ID
	} {
		id := fmt.Sprintf("%032x", i+1)
		job := protocol.JobRecord{
			JobResult: protocol.JobResult{JobID: id, Status: sample.status, RawBytes: 10, ReturnedBytes: 2, SavedBytes: 8},
			CreatedAt: now.Add(-sample.age), UpdatedAt: now.Add(-sample.age),
		}
		if sample.origin != "" {
			job.Session = &protocol.JobSession{ID: sample.session, Origin: sample.origin, Explicit: i == 5, ThreadRef: "thread"}
		}
		if err := store.save(job, sessionMetadata{SessionOwner: sample.owner, SessionTitleHint: "hint"}); err != nil {
			t.Fatal(err)
		}
	}
	compare := func(a, b storedJob) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(b.SessionOrder, a.SessionOrder), strings.Compare(a.JobID, b.JobID))
	}
	assertIndex := func(stage string) {
		t.Helper()
		all := make([]storedJob, 0, len(store.jobs))
		for _, job := range store.jobs {
			all = append(all, job)
		}
		slices.SortFunc(all, compare)
		groups := make(map[string][]storedJob)
		for _, job := range all {
			id := "legacy-" + job.JobID
			if job.Session != nil && job.Session.ID != "" {
				id = job.Session.ID
			}
			groups[id] = append(groups[id], job)
		}
		if got := store.groupedSessions(); !reflect.DeepEqual(got, groups) {
			t.Fatalf("%s: grouped sessions differ from scan", stage)
		}
		for _, id := range []string{first, second, moved, "missing", "legacy-" + fmt.Sprintf("%032x", 7), "legacy-" + fmt.Sprintf("%032x", 8)} {
			if got := store.jobsBySession(id); !reflect.DeepEqual(got, groups[id]) {
				t.Fatalf("%s: session %q differs from scan", stage, id)
			}
		}
		for _, origin := range []string{protocol.OriginAPI, protocol.OriginMCP, ""} {
			for _, owner := range []string{"a", "b", "missing"} {
				var want []storedJob
				for _, job := range all {
					if job.Session != nil && job.Session.ID != "" && !job.Session.Explicit &&
						job.Session.Origin == origin && job.SessionOwner == owner &&
						(len(want) == 0 || want[0].Session.ID == job.Session.ID) {
						want = append(want, job)
					}
				}
				if got := store.latestAutoSession(origin, owner); !reflect.DeepEqual(got, want) {
					t.Fatalf("%s: automatic session for %s/%s differs from scan", stage, origin, owner)
				}
			}
		}
	}
	assertIndex("save")

	id := fmt.Sprintf("%032x", 3)
	move := func(job protocol.JobRecord) (protocol.JobRecord, bool) {
		job.Session.ID, job.Session.Origin, job.Session.Explicit = moved, protocol.OriginMCP, true
		job.Status = protocol.Succeeded
		return job, true
	}
	invalid := func(job protocol.JobRecord, commit bool) (protocol.JobRecord, bool) {
		job, _ = move(job)
		job.UpdatedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
		return job, commit
	}
	if _, ok, changed, err := store.Update(id, func(job protocol.JobRecord) (protocol.JobRecord, bool) {
		return invalid(job, false)
	}); !ok || changed || err != nil {
		t.Fatalf("no-op update: found=%t changed=%t err=%v", ok, changed, err)
	}
	if _, ok, changed, err := store.Update(id, func(job protocol.JobRecord) (protocol.JobRecord, bool) {
		return invalid(job, true)
	}); !ok || changed || err == nil {
		t.Fatalf("failed update: found=%t changed=%t err=%v", ok, changed, err)
	}
	assertIndex("failed update")
	if _, ok, changed, err := store.Update(id, move); !ok || !changed || err != nil {
		t.Fatalf("move: found=%t changed=%t err=%v", ok, changed, err)
	}
	assertIndex("update")

	statsPath := filepath.Join(dir, "jobs", "stats.json")
	if err := os.Mkdir(statsPath, 0o700); err != nil {
		t.Fatal(err)
	}
	stats := store.Stats()
	if n, err := store.Prune(now, 90*time.Minute, 0); n != 0 || err == nil {
		t.Fatalf("blocked prune: removed=%d err=%v", n, err)
	}
	assertIndex("prune rollback")
	if err := os.Remove(statsPath); err != nil {
		t.Fatal(err)
	}
	store = open()
	assertIndex("reopen after rollback")
	if store.Stats() != stats {
		t.Fatal("rollback changed totals")
	}
	if n, err := store.Prune(now, 90*time.Minute, 0); n != 3 || err != nil {
		t.Fatalf("prune: removed=%d err=%v", n, err)
	}
	assertIndex("prune")
	store = open()
	assertIndex("reopen after prune")
	if store.Stats() != stats {
		t.Fatal("prune changed totals")
	}
}

func TestHubConcurrentDispatchAckCancelRace(t *testing.T) {
	hub, err := New(config.Config{Token: "race", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub.Close)
	const first, second = "runner-one", "runner-two"
	peerFor := func(id string) *peer {
		worker := &peer{conn: perfTestConn{}, out: make(chan protocol.Envelope, 256)}
		hub.workers[id] = worker
		hub.nodes[id] = protocol.NodeInfo{NodeID: id, Role: protocol.Runner, Online: true,
			Metrics: protocol.NodeMetrics{InteractiveDesktopOK: true}}
		return worker
	}
	worker, other := peerFor(first), peerFor(second)
	events := make(chan protocol.ClusterEvent, 256)
	hub.events[events] = struct{}{}
	otherJob, _, err := hub.dispatch(protocol.JobRequest{Command: "go"}, second, sessionInput{})
	if err != nil {
		t.Fatal(err)
	}
	frame := func(nodeID, jobID string, kind protocol.MessageType, payload any) protocol.Envelope {
		message, err := protocol.NewEnvelope(kind, jobID, nodeID, payload)
		if err != nil {
			t.Error(err)
		}
		return message
	}

	// Hold store write stripes so reservations are observable before persistence.
	locked, release, released := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		for i := range hub.store.jobLocks {
			hub.store.jobLocks[i].Lock()
		}
		close(locked)
		<-release
		for i := range hub.store.jobLocks {
			hub.store.jobLocks[i].Unlock()
		}
		close(released)
	}()
	<-locked
	unblock := sync.OnceFunc(func() { close(release); <-released })
	defer unblock()
	const count = 12
	type dispatchResult struct {
		job    protocol.JobRecord
		status int
		err    error
	}
	results := make(chan dispatchResult, count)
	request := protocol.JobRequest{Kind: protocol.Pipeline, GUIExclusive: true,
		Payload: json.RawMessage(`"` + strings.Repeat("x", 32<<10) + `"`), ThreadRef: "thread"}
	session := sessionInput{JobSession: protocol.JobSession{Origin: protocol.OriginMCP}, sessionMetadata: sessionMetadata{SessionOwner: "client"}}
	for range count {
		go func() {
			job, status, err := hub.dispatch(request, first, session)
			results <- dispatchResult{job, status, err}
		}()
	}
	var heldJob, sessionID string
	waitPerfCondition(t, func() bool {
		if !hub.mu.TryLock() {
			return false
		}
		defer hub.mu.Unlock()
		if len(hub.pendingDispatch) < 2 {
			return false
		}
		for id, job := range hub.pendingDispatch {
			if sessionID != "" && sessionID != job.Session.ID {
				t.Errorf("concurrent first dispatches split into %s and %s", sessionID, job.Session.ID)
			}
			heldJob, sessionID = id, job.Session.ID
		}
		return true
	})
	paused := make(chan error, 1)
	go func() { paused <- hub.SetGlobalPaused(true) }()
	waitPerfCondition(t, func() bool {
		if !hub.mu.TryLock() {
			return false
		}
		defer hub.mu.Unlock()
		return hub.globalPaused
	})
	responsive := make(chan bool, 1)
	go func() {
		responsive <- hub.Status().GlobalPaused &&
			hub.receive(second, other, frame(second, "", protocol.Heartbeat, protocol.NodeMetrics{})) &&
			hub.receive(second, other, frame(second, otherJob.JobID, protocol.JobLogChunk, protocol.JobLogPayload{
				JobID: otherJob.JobID, Chunk: "while dispatch waits",
			}))
	}()
	select {
	case ok := <-responsive:
		if !ok {
			t.Fatal("status, heartbeat, or live log failed during pending writes")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("status, heartbeat, or live log blocked behind a store write")
	}
	unblock()

	var transitions sync.WaitGroup
	finish := func(id string) {
		result := protocol.JobResult{JobID: id, Status: protocol.Succeeded, RawBytes: 13,
			DiffPatch: strings.Repeat("x", 64<<10)}
		if !hub.receive(first, worker, frame(first, id, protocol.JobResultMessage, result)) {
			t.Errorf("result rejected for %s", id)
		}
	}
	statusLoop := make(chan struct{})
	start := make(chan struct{})
	transitions.Go(func() {
		for {
			select {
			case <-statusLoop:
				return
			default:
				_ = hub.Status()
			}
		}
	})
	var accepted []string
	for range count {
		select {
		case result := <-results:
			switch {
			case result.status == http.StatusConflict && result.err == errPaused:
				continue
			case result.err != nil || result.status != http.StatusAccepted:
				t.Errorf("unexpected dispatch: %d %v", result.status, result.err)
				continue
			}
			id := result.job.JobID
			accepted = append(accepted, id)
			if result.job.Session.ID != sessionID {
				t.Errorf("job %s was dispatched to a different session", id)
			}
			if id == heldJob {
				continue // Check pause durably cancels a dispatch admitted before the pause.
			}
			transitions.Go(func() {
				<-start
				if !hub.receive(first, worker, frame(first, id, protocol.JobAckMessage, protocol.JobAck{JobID: id})) {
					t.Errorf("ack rejected for %s", id)
				}
			})
			transitions.Go(func() {
				<-start
				if _, ok, err := hub.cancel(id); !ok || err != nil {
					t.Errorf("cancel %s: found=%t err=%v", id, ok, err)
				}
			})
			transitions.Go(func() { <-start; finish(id) })
		case <-time.After(10 * time.Second):
			t.Error("dispatch did not finish")
		}
	}
	close(start)
	select {
	case err := <-paused:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Error("pause did not finish")
	}
	if job, ok := hub.store.Get(heldJob); !ok || job.Status != protocol.Cancelling {
		t.Errorf("pause did not cancel a pending dispatch: found=%t status=%s", ok, job.Status)
	}
	transitions.Go(func() { finish(heldJob) })
	close(statusLoop)
	done := make(chan struct{})
	go func() { transitions.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("job transitions did not finish")
	}

	if len(accepted) < 2 {
		t.Fatalf("only %d concurrent jobs were accepted", len(accepted))
	}
	byJob := make(map[string][]string)
	for len(events) > 0 {
		event := <-events
		byJob[event.JobID] = append(byJob[event.JobID], event.Status)
	}
	for _, id := range accepted {
		job, ok := hub.store.Get(id)
		if !ok || job.Status != protocol.Succeeded || job.Session.ThreadRef != "thread" || job.Request.Payload != nil {
			t.Errorf("invalid final record for %s: found=%t status=%s", id, ok, job.Status)
		}
		rank := map[string]int{protocol.Dispatched: 1, protocol.Running: 2, protocol.Cancelling: 3, protocol.Succeeded: 4}
		statuses := byJob[id]
		if len(statuses) < 2 || statuses[0] != protocol.Dispatched || statuses[len(statuses)-1] != protocol.Succeeded {
			t.Errorf("incomplete transitions for %s: %v", id, statuses)
		}
		for i := 1; i < len(statuses); i++ {
			if rank[statuses[i]] <= rank[statuses[i-1]] {
				t.Errorf("out-of-order transitions for %s: %v", id, statuses)
				break
			}
		}
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if len(hub.inflight[first]) != 0 || len(hub.pendingDispatch) != 0 || len(hub.pendingAuto) != 0 {
		t.Error("completed dispatches left reservations or inflight jobs")
	}
}

func waitPerfCondition(t *testing.T, ready func() bool) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(10 * time.Second)
	defer timeout.Stop()
	for !ready() {
		select {
		case <-ticker.C:
		case <-timeout.C:
			t.Fatal("timed out waiting for progress")
		}
	}
}
