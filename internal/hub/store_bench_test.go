package hub

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/transport"
)

func benchmarkSessionHub(b *testing.B) (*Hub, time.Time) {
	b.Helper()
	store, err := OpenJobStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now().UTC()
	for i := range 1000 {
		group := i % 200
		job := protocol.JobRecord{
			JobResult: protocol.JobResult{JobID: fmt.Sprintf("%032x", i), Status: protocol.Succeeded},
			Request:   protocol.JobRequest{Kind: protocol.Command, Command: "go"}, NodeID: "runner",
			CreatedAt: now.Add(time.Duration(i-1000) * time.Second),
			Session:   &protocol.JobSession{ID: fmt.Sprintf("auto-%016x", group), Origin: protocol.OriginAPI},
		}
		if err := store.save(job, sessionMetadata{SessionOwner: fmt.Sprintf("client-%d", group%20)}); err != nil {
			b.Fatal(err)
		}
	}
	return &Hub{store: store}, now
}

func BenchmarkReuseAutoSession1000(b *testing.B) {
	hub, now := benchmarkSessionHub(b)
	input := sessionInput{JobSession: protocol.JobSession{Origin: protocol.OriginAPI}, sessionMetadata: sessionMetadata{SessionOwner: "client-19"}}
	for b.Loop() {
		hub.mu.Lock()
		session := hub.assignSessionLocked("ffffffffffffffffffffffffffffffff", now, input)
		hub.mu.Unlock()
		if session.ID != "auto-00000000000000c7" {
			b.Fatal(session.ID)
		}
	}
}

func BenchmarkJobsInSession1000(b *testing.B) {
	hub, _ := benchmarkSessionHub(b)
	for b.Loop() {
		if jobs := hub.jobsInSession("auto-00000000000000c7"); len(jobs) != 5 {
			b.Fatal(len(jobs))
		}
	}
}

func BenchmarkServeSessions1000(b *testing.B) {
	hub, _ := benchmarkSessionHub(b)
	for b.Loop() {
		groups := hub.store.groupedSessions()
		if len(groups) != 200 {
			b.Fatal(len(groups))
		}
		for id, jobs := range groups {
			_ = summarizeSession(id, jobs)
		}
	}
}

type perfTestConn struct{ transport.Conn }

type captureQueue chan protocol.Envelope

func (q captureQueue) Send(e protocol.Envelope) error { q <- e; return nil }

func (perfTestConn) SetReadDeadline(time.Time) error { return nil }
func (perfTestConn) Close() error                    { return nil }

func BenchmarkHubStatusDuringSave(b *testing.B) {
	hub, err := New(config.Config{Token: "benchmark", DataDir: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(hub.Close)
	const nodeID = "runner"
	worker := &peer{conn: perfTestConn{}, out: make(captureQueue, 1)}
	hub.nodes[nodeID] = protocol.NodeInfo{NodeID: nodeID, Role: protocol.Runner, Online: true}
	hub.workers[nodeID] = worker
	request := protocol.JobRequest{Kind: protocol.Pipeline, Payload: json.RawMessage(`"` + strings.Repeat("x", 1<<20) + `"`)}
	session := sessionInput{JobSession: protocol.JobSession{Origin: protocol.OriginDesktop}}
	stop, started, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	var completed atomic.Uint64
	go func() {
		close(started)
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			job, status, err := hub.dispatch(request, nodeID, session)
			if err != nil || status != http.StatusAccepted {
				done <- fmt.Errorf("dispatch: %d %v", status, err)
				return
			}
			<-worker.out.(captureQueue)
			result, err := protocol.NewEnvelope(protocol.JobResultMessage, job.JobID, nodeID,
				protocol.JobResult{JobID: job.JobID, Status: protocol.Succeeded})
			if err != nil || !hub.receive(nodeID, worker, result) {
				done <- fmt.Errorf("complete job: %v", err)
				return
			}
			<-worker.out.(captureQueue)
			completed.Add(1)
		}
	}()
	<-started
	var peak time.Duration
	for b.Loop() {
		start := time.Now()
		_ = hub.Status()
		peak = max(peak, time.Since(start))
	}
	writes := completed.Load()
	close(stop)
	if err := <-done; err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(peak.Nanoseconds())/1e3, "peak-us/status")
	b.ReportMetric(float64(writes)/b.Elapsed().Seconds(), "jobs/s")
}

func BenchmarkJobStoreStats1000(b *testing.B) {
	store, err := OpenJobStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	job := protocol.JobRecord{JobResult: protocol.JobResult{
		Status: protocol.Succeeded, RawBytes: 1024, ReturnedBytes: 256, SavedBytes: 768,
	}}
	for i := range 1000 {
		job.JobID = fmt.Sprintf("%032x", i)
		if err := store.Save(job); err != nil {
			b.Fatal(err)
		}
	}
	for b.Loop() {
		_ = store.Stats()
	}
}

func BenchmarkJobStoreSave(b *testing.B) {
	store, err := OpenJobStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	const id = "00000000000000000000000000000001"
	job := protocol.JobRecord{
		JobResult: protocol.JobResult{
			JobID: id, Status: protocol.Succeeded, RawBytes: 1024, ReturnedBytes: 256, SavedBytes: 768,
			Summary: "compile package internal/worker\nPASS internal/worker",
		},
		Request: protocol.JobRequest{JobID: id, Kind: protocol.Command},
		NodeID:  "runner-1",
	}
	if err := store.Save(job); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if err := store.Save(job); err != nil {
			b.Fatal(err)
		}
	}
}

func TestJobStoreLiveStatsInvariant(t *testing.T) {
	dataDir := t.TempDir()
	jobsDir := filepath.Join(dataDir, "jobs")
	if err := os.Mkdir(jobsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	legacy := protocol.JobRecord{
		JobResult: protocol.JobResult{
			JobID: "00000000000000000000000000000001", Status: protocol.Succeeded,
			RawBytes: 40, ReturnedBytes: 10, SavedBytes: 30,
		},
		UpdatedAt: now.Add(-time.Hour),
	}
	for name, value := range map[string]any{
		legacy.JobID + ".json": legacy,
		"stats.json":           JobStats{TotalRawBytes: 20, TotalReturnedBytes: 5, TotalSavedBytes: 15},
	} {
		data, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(jobsDir, name), append(data, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	open := func() *JobStore {
		t.Helper()
		store, err := OpenJobStore(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	store := open()
	assertStats := func(stage string, want JobStats) {
		t.Helper()
		recomputed := store.archived
		for _, job := range store.List() {
			if job.Terminal() {
				recomputed.TotalRawBytes += job.RawBytes
				recomputed.TotalReturnedBytes += job.ReturnedBytes
				recomputed.TotalSavedBytes += job.SavedBytes
			}
		}
		if got := store.Stats(); got != recomputed || got != want {
			t.Fatalf("%s: Stats() = %+v, full scan = %+v, want %+v", stage, got, recomputed, want)
		}
	}
	job := protocol.JobRecord{
		JobResult: protocol.JobResult{
			JobID: "00000000000000000000000000000002", Status: protocol.Running,
			RawBytes: 80, ReturnedBytes: 18, SavedBytes: 62,
		},
		UpdatedAt: now,
	}
	save := func() {
		t.Helper()
		if err := store.Save(job); err != nil {
			t.Fatal(err)
		}
	}
	legacyTotal := JobStats{TotalRawBytes: 60, TotalReturnedBytes: 15, TotalSavedBytes: 45}
	assertStats("legacy indented files", legacyTotal)
	save()
	assertStats("new running job", legacyTotal)
	job.Status = protocol.Succeeded
	save()
	assertStats("job finished", JobStats{TotalRawBytes: 140, TotalReturnedBytes: 33, TotalSavedBytes: 107})
	job.Status = protocol.Failed
	job.RawBytes, job.ReturnedBytes, job.SavedBytes = 120, 30, 90
	save()
	combined := JobStats{TotalRawBytes: 180, TotalReturnedBytes: 45, TotalSavedBytes: 135}
	assertStats("terminal record replaced", combined)
	job.Status = protocol.Running
	save()
	assertStats("terminal record replaced by running job", legacyTotal)
	job.Status = protocol.Cancelled
	save()
	failedSave := job
	failedSave.Status = protocol.Running
	failedSave.UpdatedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := store.Save(failedSave); err == nil {
		t.Fatal("expected Save to reject an invalid JSON timestamp")
	}
	assertStats("failed save", combined)
	data, err := os.ReadFile(filepath.Join(jobsDir, job.JobID+".json"))
	if err != nil || !bytes.HasSuffix(data, []byte{'\n'}) || bytes.Count(data, []byte{'\n'}) != 1 {
		t.Fatalf("job file was not written as single-line JSON: %q (%v)", data, err)
	}
	store = open()
	assertStats("reopened before pruning", combined)

	statsPath := filepath.Join(jobsDir, "stats.json")
	if err := os.Rename(statsPath, statsPath+".bak"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(statsPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if deleted, err := store.Prune(now, 0, 1); err == nil || deleted != 0 {
		t.Fatalf("Prune with blocked archive = %d, %v", deleted, err)
	}
	assertStats("prune rolled back", combined)
	if err := os.Remove(statsPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(statsPath+".bak", statsPath); err != nil {
		t.Fatal(err)
	}
	store = open()
	assertStats("reopened after rolled-back prune", combined)
	if deleted, err := store.Prune(now, 0, 1); err != nil || deleted != 1 {
		t.Fatalf("Prune = %d, %v", deleted, err)
	}
	if _, ok := store.Get(legacy.JobID); ok {
		t.Fatal("pruned job is still present")
	}
	assertStats("pruned", combined)
	store = open()
	assertStats("reopened after pruning", combined)
}
