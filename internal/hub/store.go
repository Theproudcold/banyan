package hub

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"lanmesh/internal/protocol"
)

type JobStats struct {
	TotalRawBytes      uint64 `json:"total_raw_bytes"`
	TotalReturnedBytes uint64 `json:"total_returned_bytes"`
	TotalSavedBytes    uint64 `json:"total_saved_bytes"`
}

type JobStore struct {
	mu   sync.RWMutex
	dir  string
	jobs map[string]protocol.JobRecord
}

func OpenJobStore(dataDir string) (*JobStore, error) {
	dir := filepath.Join(dataDir, "jobs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	store := &JobStore{dir: dir, jobs: make(map[string]protocol.JobRecord)}
	for _, file := range files {
		id := strings.TrimSuffix(file.Name(), ".json")
		if file.IsDir() || id == file.Name() || !protocol.ValidJobID(id) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, file.Name()))
		if err != nil {
			return nil, err
		}
		var job protocol.JobRecord
		if err := json.Unmarshal(raw, &job); err != nil {
			return nil, fmt.Errorf("load job %s: %w", id, err)
		}
		if job.JobID != id {
			return nil, fmt.Errorf("job ID does not match file %s", file.Name())
		}
		store.jobs[id] = job
	}
	return store, nil
}

func (store *JobStore) Save(job protocol.JobRecord) error {
	if !protocol.ValidJobID(job.JobID) {
		return fmt.Errorf("invalid job ID %q", job.JobID)
	}
	raw, err := json.MarshalIndent(job, "", "  ")
	if err != nil {
		return err
	}
	store.mu.Lock()
	defer store.mu.Unlock()

	file, err := os.CreateTemp(store.dir, ".job-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(append(raw, '\n'))
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(file.Name(), filepath.Join(store.dir, job.JobID+".json")); err != nil {
		return err
	}
	store.jobs[job.JobID] = job
	return nil
}

func (store *JobStore) Get(id string) (protocol.JobRecord, bool) {
	store.mu.RLock()
	defer store.mu.RUnlock()
	job, ok := store.jobs[id]
	return job, ok
}

func (store *JobStore) List() []protocol.JobRecord {
	store.mu.RLock()
	defer store.mu.RUnlock()
	jobs := make([]protocol.JobRecord, 0, len(store.jobs))
	for _, job := range store.jobs {
		jobs = append(jobs, job)
	}
	slices.SortFunc(jobs, func(a, b protocol.JobRecord) int {
		if order := b.CreatedAt.Compare(a.CreatedAt); order != 0 {
			return order
		}
		return strings.Compare(a.JobID, b.JobID)
	})
	return jobs
}

func (store *JobStore) Stats() JobStats {
	store.mu.RLock()
	defer store.mu.RUnlock()
	var stats JobStats
	for _, job := range store.jobs {
		if job.Terminal() {
			stats.TotalRawBytes += job.RawBytes
			stats.TotalReturnedBytes += job.ReturnedBytes
			stats.TotalSavedBytes += job.SavedBytes
		}
	}
	return stats
}
