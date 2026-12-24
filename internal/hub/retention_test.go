package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
)

func TestJobStorePrune(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenJobStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	const day = 24 * time.Hour
	job := func(id int, status string, created, updated time.Time) protocol.JobRecord {
		return protocol.JobRecord{
			JobResult: protocol.JobResult{JobID: fmt.Sprintf("%032x", id), Status: status, RawBytes: uint64(id * 10), ReturnedBytes: uint64(id * 4), SavedBytes: uint64(id * 6)},
			CreatedAt: created, UpdatedAt: updated,
		}
	}
	newest := job(5, protocol.Succeeded, now.Add(-2*day), now)
	tieWinner := job(3, protocol.Failed, now.Add(-day), now.Add(-day))
	tieLoser := job(4, protocol.Cancelled, tieWinner.CreatedAt, tieWinner.UpdatedAt)
	olderCreation := job(2, protocol.Succeeded, now.Add(-2*day), tieWinner.UpdatedAt)
	atCutoff := job(6, protocol.Succeeded, now.Add(-2*day), now.Add(-2*day))
	expired := job(1, protocol.Failed, now.Add(-3*day), now.Add(-3*day))
	running := job(7, protocol.Running, now.Add(-10*day), now.Add(-10*day))
	for _, record := range []protocol.JobRecord{newest, tieWinner, tieLoser, olderCreation, atCutoff, expired, running} {
		if err := store.Save(record); err != nil {
			t.Fatal(err)
		}
	}
	expected := JobStats{TotalRawBytes: 210, TotalReturnedBytes: 84, TotalSavedBytes: 126}
	if stats := store.Stats(); stats != expected {
		t.Fatalf("initial stats = %+v, want %+v", stats, expected)
	}
	if n, err := store.Prune(now, 2*day, 0); err != nil || n != 1 {
		t.Fatalf("TTL prune = %d, %v", n, err)
	}
	if _, ok := store.Get(atCutoff.JobID); !ok {
		t.Fatal("job at the exact TTL cutoff was pruned")
	}
	if n, err := store.Prune(now, 0, 2); err != nil || n != 3 {
		t.Fatalf("count prune = %d, %v", n, err)
	}
	store, err = OpenJobStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if stats := store.Stats(); stats != expected {
		t.Fatalf("stats after reopening = %+v, want %+v", stats, expected)
	}
	for _, record := range []protocol.JobRecord{newest, tieWinner, running} {
		if _, ok := store.Get(record.JobID); !ok {
			t.Errorf("missing retained job %s", record.JobID)
		}
	}
	for _, record := range []protocol.JobRecord{expired, atCutoff, olderCreation, tieLoser} {
		if _, ok := store.Get(record.JobID); ok {
			t.Errorf("pruned job %s was reloaded", record.JobID)
		}
	}
	if err := os.WriteFile(filepath.Join(store.dir, "stats.json"), []byte("broken json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenJobStore(dir); err == nil {
		t.Fatal("opened job store with corrupt archived stats")
	}
}

func TestJobStorePruneRestoresJobsOnArchiveError(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenJobStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	record := protocol.JobRecord{JobResult: protocol.JobResult{JobID: requestID(), Status: protocol.Succeeded, RawBytes: 10}}
	if err := store.Save(record); err != nil {
		t.Fatal(err)
	}
	statsPath := filepath.Join(store.dir, "stats.json")
	if err := os.Mkdir(statsPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if n, err := store.Prune(time.Now(), time.Hour, 0); err == nil || n != 0 {
		t.Fatalf("prune with an unwritable archive = %d, %v", n, err)
	}
	if err := os.Remove(statsPath); err != nil {
		t.Fatal(err)
	}
	store, err = OpenJobStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Get(record.JobID); !ok || store.Stats().TotalRawBytes != 10 {
		t.Fatal("failed archive write lost the job or its stats")
	}
	if n, err := store.Prune(time.Now(), time.Hour, 0); err != nil || n != 1 {
		t.Fatalf("prune retry = %d, %v", n, err)
	}
}

func TestHubPrunesJobsOnStartup(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "retention-test", t.TempDir()
	for _, invalid := range []config.Config{
		{Token: cfg.Token, DataDir: cfg.DataDir, JobRetentionDays: -1},
		{Token: cfg.Token, DataDir: cfg.DataDir, MaxStoredJobs: -1},
	} {
		if mesh, err := New(invalid); err == nil {
			mesh.Close()
			t.Fatal("hub accepted a negative retention setting")
		}
	}
	store, err := OpenJobStore(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	id := requestID()
	record := protocol.JobRecord{JobResult: protocol.JobResult{JobID: id, Status: protocol.Succeeded, SavedBytes: 12}}
	record.UpdatedAt = time.Now().Add(-31 * 24 * time.Hour)
	if err := store.Save(record); err != nil {
		t.Fatal(err)
	}
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	if _, ok := mesh.store.Get(id); ok || mesh.Status().Stats.TotalSavedBytes != 12 {
		t.Fatal("startup must prune expired jobs while preserving their stats")
	}
}

func newJobsTestHub(t *testing.T) (*Hub, config.Config) {
	t.Helper()
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "jobs-test", t.TempDir()
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mesh.Close)
	return mesh, cfg
}

func jobsRequest(ctx context.Context, token, path string) *http.Request {
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

func TestJobsPagination(t *testing.T) {
	mesh, cfg := newJobsTestHub(t)
	now := time.Now()
	records := []protocol.JobRecord{
		{NodeID: "one", JobResult: protocol.JobResult{JobID: requestID(), Status: protocol.Succeeded}},
		{NodeID: "two", JobResult: protocol.JobResult{JobID: requestID(), Status: protocol.Succeeded}},
		{NodeID: "one", JobResult: protocol.JobResult{JobID: requestID(), Status: protocol.Running}},
		{NodeID: "one", JobResult: protocol.JobResult{JobID: requestID(), Status: protocol.Succeeded}},
	}
	for i, job := range records {
		job.CreatedAt = now.Add(-time.Duration(i) * time.Hour)
		job.UpdatedAt = job.CreatedAt
		if err := mesh.store.Save(job); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		query string
		total string
		want  []int
	}{
		{"", "4", []int{0, 1, 2, 3}},
		{"?node_id=one", "3", []int{0, 2, 3}},
		{"?status=succeeded", "3", []int{0, 1, 3}},
		{"?node_id=one&status=succeeded&limit=1&offset=1", "2", []int{3}},
		{"?offset=2", "4", []int{2, 3}},
		{"?limit=500&offset=0", "4", []int{0, 1, 2, 3}},
		{"?offset=100", "4", nil},
		{"?node_id=One", "0", nil},
	} {
		t.Run(tc.query, func(t *testing.T) {
			w := httptest.NewRecorder()
			mesh.ServeHTTP(w, jobsRequest(t.Context(), cfg.Token, "/api/jobs"+tc.query))
			var jobs []protocol.JobRecord
			if err := json.Unmarshal(w.Body.Bytes(), &jobs); w.Code != http.StatusOK || err != nil || jobs == nil {
				t.Fatalf("jobs response = %d %s (%v)", w.Code, w.Body, err)
			}
			if count := w.Header().Get("X-Total-Count"); count != tc.total {
				t.Errorf("X-Total-Count = %s, want %s", count, tc.total)
			}
			var got, want []string
			for _, job := range jobs {
				got = append(got, job.JobID)
			}
			for _, index := range tc.want {
				want = append(want, records[index].JobID)
			}
			if !slices.Equal(got, want) {
				t.Errorf("job IDs = %v, want %v", got, want)
			}
		})
	}
	for _, query := range []string{"limit=0", "limit=-1", "limit=501", "limit=abc", "limit=", "limit=%zz", "offset=-1", "offset=1.5", "offset=", "offset=99999999999999999999"} {
		w := httptest.NewRecorder()
		mesh.ServeHTTP(w, jobsRequest(t.Context(), cfg.Token, "/api/jobs?"+query))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s returned %d, want 400", query, w.Code)
		}
	}
}

func TestJobWaitEndpoint(t *testing.T) {
	mesh, cfg := newJobsTestHub(t)
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	const nodeID = "wait-test-worker"
	worker, _ := registerTestWorker(t, server, cfg.Token, protocol.NodeInfo{NodeID: nodeID, Role: protocol.Runner})
	seed := func(status string) string {
		t.Helper()
		id := requestID()
		if err := mesh.store.Save(protocol.JobRecord{NodeID: nodeID, JobResult: protocol.JobResult{JobID: id, Status: status}}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	waitPath := func(id string) string { return "/api/jobs/" + id + "/wait" }
	serve := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		mesh.ServeHTTP(w, jobsRequest(t.Context(), cfg.Token, path))
		return w
	}
	check := func(w *httptest.ResponseRecorder, code int, status string) {
		t.Helper()
		var got protocol.JobRecord
		if err := json.Unmarshal(w.Body.Bytes(), &got); w.Code != code || err != nil || got.Status != status {
			t.Fatalf("wait response = %d %s (%v), want %d %s", w.Code, w.Body, err, code, status)
		}
	}
	check(serve(waitPath(seed(protocol.Succeeded))), http.StatusOK, protocol.Succeeded)
	if got := serve(waitPath(requestID())).Code; got != http.StatusNotFound {
		t.Errorf("missing job = %d, want 404", got)
	}
	id := seed(protocol.Running)
	for _, raw := range []string{"", "0", "-1", "121", "n/a", "1.5", "%zz"} {
		if got := serve(waitPath(id) + "?timeout_sec=" + raw).Code; got != http.StatusBadRequest {
			t.Errorf("timeout_sec=%s returned %d, want 400", raw, got)
		}
	}
	check(serve(waitPath(id)+"?timeout_sec=1"), http.StatusAccepted, protocol.Running)
	awaitWaiters := func(n int) {
		t.Helper()
		waitUntil(t, "waiter count", func() bool {
			mesh.mu.Lock()
			defer mesh.mu.Unlock()
			return len(mesh.waiters[id]) == n
		})
	}
	finished := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { finished <- serve(waitPath(id)) }()
	}
	awaitWaiters(2)
	sendTestWorker(t, worker, protocol.JobResultMessage, id, nodeID, protocol.JobResult{JobID: id, Status: protocol.Succeeded})
	for range 2 {
		select {
		case w := <-finished:
			check(w, http.StatusOK, protocol.Succeeded)
		case <-time.After(time.Second):
			t.Fatal("job result did not wake all waiters")
		}
	}
	awaitWaiters(0)

	id = seed(protocol.Running)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		w := httptest.NewRecorder()
		mesh.ServeHTTP(w, jobsRequest(ctx, cfg.Token, waitPath(id)))
		finished <- w
	}()
	awaitWaiters(1)
	cancel()
	select {
	case w := <-finished:
		if w.Body.Len() != 0 || len(w.Header()) != 0 {
			t.Fatalf("canceled request wrote a response: %d %s", w.Code, w.Body)
		}
	case <-time.After(time.Second):
		t.Fatal("client cancellation did not wake waiter")
	}
	awaitWaiters(0)

	go func() { finished <- serve(waitPath(id)) }()
	awaitWaiters(1)
	mesh.Close()
	select {
	case w := <-finished:
		check(w, http.StatusAccepted, protocol.Running)
	case <-time.After(time.Second):
		t.Fatal("hub shutdown did not wake waiter")
	}
	awaitWaiters(0)
}

func TestJobStoreActiveIndexAndBatchedPrune(t *testing.T) {
	store, err := OpenJobStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	activeID := fmt.Sprintf("%032x", 999)
	if err := store.Save(protocol.JobRecord{
		JobResult: protocol.JobResult{JobID: activeID, Status: protocol.Running},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	totalTerminal := maxPruneBatch*2 + 5
	for i := range totalTerminal {
		if err := store.Save(protocol.JobRecord{
			JobResult: protocol.JobResult{
				JobID: fmt.Sprintf("%032x", i+1), Status: protocol.Succeeded, RawBytes: 10,
			},
			CreatedAt: now.Add(-time.Duration(i+1) * time.Minute),
			UpdatedAt: now.Add(-time.Duration(i+1) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	active := store.Active()
	if len(active) != 1 || active[0].JobID != activeID {
		t.Fatalf("Active() = %+v, want only %s", active, activeID)
	}
	if _, _, _, err := store.Update(activeID, func(job protocol.JobRecord) (protocol.JobRecord, bool) {
		job.Status = protocol.Succeeded
		return job, true
	}); err != nil {
		t.Fatal(err)
	}
	if got := store.Active(); len(got) != 0 {
		t.Fatalf("Active() after terminal transition = %+v, want empty", got)
	}
	removed, err := store.Prune(now, 0, 1)
	if err != nil || removed != totalTerminal {
		t.Fatalf("batched Prune = (%d, %v), want (%d, nil)", removed, err, totalTerminal)
	}
	if want := uint64(totalTerminal * 10); store.Stats().TotalRawBytes != want {
		t.Fatalf("archived stats lost during batched prune: got %d want %d", store.Stats().TotalRawBytes, want)
	}
}
