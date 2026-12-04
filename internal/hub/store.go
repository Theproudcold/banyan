package hub

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"banyan/internal/protocol"
)

type JobStats struct {
	TotalRawBytes      uint64 `json:"total_raw_bytes"`
	TotalReturnedBytes uint64 `json:"total_returned_bytes"`
	TotalSavedBytes    uint64 `json:"total_saved_bytes"`
}

type JobStore struct {
	mu           sync.RWMutex
	dir          string
	jobs         map[string]storedJob
	sessionOrder uint64
	archived     JobStats
	liveStats    JobStats
	archiveDirty bool
}

type storedJob struct {
	protocol.JobRecord
	sessionMetadata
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
	store := &JobStore{dir: dir, jobs: make(map[string]storedJob)}
	raw, err := os.ReadFile(filepath.Join(dir, "stats.json"))
	if err == nil {
		var archived *JobStats
		if err := json.Unmarshal(raw, &archived); err != nil {
			return nil, fmt.Errorf("load archived job stats: %w", err)
		}
		if archived == nil {
			return nil, errors.New("load archived job stats: expected a JSON object")
		}
		store.archived = *archived
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, file := range files {
		id := strings.TrimSuffix(file.Name(), ".json")
		if file.IsDir() || id == file.Name() || !protocol.ValidJobID(id) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, file.Name()))
		if err != nil {
			return nil, err
		}
		var job storedJob
		if err := json.Unmarshal(raw, &job); err != nil {
			return nil, fmt.Errorf("load job %s: %w", id, err)
		}
		if job.JobID != id {
			return nil, fmt.Errorf("job ID does not match file %s", file.Name())
		}
		store.jobs[id] = job
		if job.Terminal() {
			store.liveStats.add(job.JobRecord)
		}
		store.sessionOrder = max(store.sessionOrder, job.SessionOrder)
	}
	return store, nil
}

func (store *JobStore) Save(job protocol.JobRecord) error {
	return store.save(job, sessionMetadata{})
}

func (store *JobStore) save(job protocol.JobRecord, metadata sessionMetadata) error {
	if !protocol.ValidJobID(job.JobID) {
		return fmt.Errorf("invalid job ID %q", job.JobID)
	}
	store.mu.Lock()
	defer store.mu.Unlock()

	existing, exists := store.jobs[job.JobID]
	if exists {
		metadata = existing.sessionMetadata
	} else if job.Session != nil {
		metadata.SessionOrder = store.sessionOrder + 1
	}
	record := storedJob{JobRecord: job, sessionMetadata: metadata}
	if err := store.writeJSON(job.JobID+".json", record); err != nil {
		return err
	}
	if exists && existing.Terminal() {
		store.liveStats.subtract(existing.JobRecord)
	}
	if job.Terminal() {
		store.liveStats.add(job)
	}
	store.jobs[job.JobID] = record
	store.sessionOrder = max(store.sessionOrder, metadata.SessionOrder)
	return nil
}

func (store *JobStore) writeJSON(name string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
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
	return os.Rename(file.Name(), filepath.Join(store.dir, name))
}

func (store *JobStore) Get(id string) (protocol.JobRecord, bool) {
	store.mu.RLock()
	defer store.mu.RUnlock()
	job, ok := store.jobs[id]
	return job.JobRecord, ok
}

func (store *JobStore) List() []protocol.JobRecord {
	store.mu.RLock()
	defer store.mu.RUnlock()
	jobs := make([]protocol.JobRecord, 0, len(store.jobs))
	for _, job := range store.jobs {
		jobs = append(jobs, job.JobRecord)
	}
	slices.SortFunc(jobs, compareJobs)
	return jobs
}

func compareJobs(a, b protocol.JobRecord) int {
	if order := b.CreatedAt.Compare(a.CreatedAt); order != 0 {
		return order
	}
	return strings.Compare(a.JobID, b.JobID)
}

func (store *JobStore) sessionJobs(match func(storedJob) bool) []storedJob {
	store.mu.RLock()
	defer store.mu.RUnlock()
	var jobs []storedJob
	for _, job := range store.jobs {
		if match == nil || match(job) {
			jobs = append(jobs, job)
		}
	}
	slices.SortFunc(jobs, func(a, b storedJob) int {
		if order := b.CreatedAt.Compare(a.CreatedAt); order != 0 {
			return order
		}
		if order := cmp.Compare(b.SessionOrder, a.SessionOrder); order != 0 {
			return order
		}
		return strings.Compare(a.JobID, b.JobID)
	})
	return jobs
}

func (store *JobStore) Stats() JobStats {
	store.mu.RLock()
	defer store.mu.RUnlock()
	return JobStats{
		TotalRawBytes:      store.archived.TotalRawBytes + store.liveStats.TotalRawBytes,
		TotalReturnedBytes: store.archived.TotalReturnedBytes + store.liveStats.TotalReturnedBytes,
		TotalSavedBytes:    store.archived.TotalSavedBytes + store.liveStats.TotalSavedBytes,
	}
}

func (stats *JobStats) add(job protocol.JobRecord) {
	stats.TotalRawBytes += job.RawBytes
	stats.TotalReturnedBytes += job.ReturnedBytes
	stats.TotalSavedBytes += job.SavedBytes
}

func (stats *JobStats) subtract(job protocol.JobRecord) {
	stats.TotalRawBytes -= job.RawBytes
	stats.TotalReturnedBytes -= job.ReturnedBytes
	stats.TotalSavedBytes -= job.SavedBytes
}

func (store *JobStore) Prune(now time.Time, maxAge time.Duration, maxTerminal int) (int, error) {
	store.mu.Lock()
	defer store.mu.Unlock()

	var terminal []storedJob
	for _, job := range store.jobs {
		if job.Terminal() {
			terminal = append(terminal, job)
		}
	}
	slices.SortFunc(terminal, func(a, b storedJob) int {
		if order := b.UpdatedAt.Compare(a.UpdatedAt); order != 0 {
			return order
		}
		if order := b.CreatedAt.Compare(a.CreatedAt); order != 0 {
			return order
		}
		return strings.Compare(a.JobID, b.JobID)
	})
	var removed []storedJob
	var removeErr error
	archived := store.archived
	for i, job := range terminal {
		if (maxAge <= 0 || now.Sub(job.UpdatedAt) <= maxAge) && (maxTerminal <= 0 || i < maxTerminal) {
			continue
		}
		if err := os.Remove(filepath.Join(store.dir, job.JobID+".json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			removeErr = err
			break
		}
		removed = append(removed, job)
		archived.add(job.JobRecord)
	}
	if len(removed) == 0 && !store.archiveDirty {
		return 0, removeErr
	}
	if err := store.writeJSON("stats.json", archived); err != nil {
		// Restore the job files if their totals could not be committed.
		pruned := 0
		pruneErr := errors.Join(removeErr, err)
		for _, job := range removed {
			if err := store.writeJSON(job.JobID+".json", job); err != nil {
				pruneErr = errors.Join(pruneErr, fmt.Errorf("restore job %s: %w", job.JobID, err))
				delete(store.jobs, job.JobID)
				store.liveStats.subtract(job.JobRecord)
				store.archived.add(job.JobRecord)
				store.archiveDirty = true
				pruned++
			}
		}
		return pruned, pruneErr
	}
	store.archived, store.archiveDirty = archived, false
	for _, job := range removed {
		delete(store.jobs, job.JobID)
		store.liveStats.subtract(job.JobRecord)
	}
	return len(removed), removeErr
}
