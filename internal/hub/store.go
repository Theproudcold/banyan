package hub

import (
	"cmp"
	"crypto/cipher"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"banyan/internal/atomicfile"
	"banyan/internal/protocol"
	"banyan/internal/secretstore"
)

type JobStats struct {
	TotalRawBytes      uint64 `json:"total_raw_bytes"`
	TotalReturnedBytes uint64 `json:"total_returned_bytes"`
	TotalSavedBytes    uint64 `json:"total_saved_bytes"`
}

const maxPruneBatch = 32

type JobStore struct {
	recordCipher func() (cipher.AEAD, error)
	// Writers take a job stripe before mu and release mu for disk I/O.
	jobLocks       [64]sync.Mutex
	pruneMu        sync.Mutex
	mu             sync.RWMutex
	dir            string
	jobs           map[string]storedJob
	active         map[string]struct{}
	bySession      map[string]map[string]struct{}
	byAutoOwner    map[autoOwnerKey]map[string]struct{}
	sessionOrder   uint64
	archived       JobStats
	liveStats      JobStats
	healthRevision uint64
	healthAliasKey string
	healthCache    []protocol.HealthRow
	archiveDirty   bool
}

type autoOwnerKey struct{ origin, owner string }

type storedJob struct {
	ProtectedRequest []byte `json:"protected_request,omitempty"`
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
	var cipherMu sync.Mutex
	var cachedCipher cipher.AEAD
	store := &JobStore{
		recordCipher: func() (cipher.AEAD, error) {
			cipherMu.Lock()
			defer cipherMu.Unlock()
			if cachedCipher != nil {
				return cachedCipher, nil
			}
			aead, err := secretstore.NewRecordCipherWithState(filepath.Join(dataDir, "jobs", "private"), func() (bool, error) {
				entries, err := os.ReadDir(dir)
				if err != nil {
					return false, err
				}
				for _, entry := range entries {
					id := strings.TrimSuffix(entry.Name(), ".json")
					if entry.IsDir() || id == entry.Name() || !protocol.ValidJobID(id) {
						continue
					}
					data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
					if err != nil {
						return false, err
					}
					var probe struct {
						ProtectedRequest []byte `json:"protected_request"`
					}
					if json.Unmarshal(data, &probe) == nil && len(probe.ProtectedRequest) > 0 {
						return true, nil
					}
				}
				return false, nil
			})
			if err != nil {
				return nil, err
			}
			cachedCipher = aead
			return aead, nil
		},
		dir: dir, jobs: make(map[string]storedJob), active: make(map[string]struct{}),
		bySession: make(map[string]map[string]struct{}), byAutoOwner: make(map[autoOwnerKey]map[string]struct{}),
	}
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
		if len(job.ProtectedRequest) > 0 && !job.Terminal() {
			aead, err := store.recordCipher()
			if err != nil {
				return nil, err
			}
			plain, err := aead.Open(nil, nil, job.ProtectedRequest, []byte("job:"+id))
			if err != nil {
				return nil, fmt.Errorf("restore pending request %s: %w", id, err)
			}
			var request protocol.JobRequest
			if err := json.Unmarshal(plain, &request); err != nil {
				clear(plain)
				return nil, err
			}
			clear(plain)
			job.Request = request
			job.ProtectedRequest = nil
		}
		store.jobs[id] = job
		store.indexLocked(job)
		if job.Terminal() {
			store.liveStats.add(job.JobRecord)
		} else {
			store.active[id] = struct{}{}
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
	if job.Session != nil {
		session := *job.Session
		job.Session = &session
	}
	stripe := store.jobLock(job.JobID)
	stripe.Lock()
	defer stripe.Unlock()
	store.mu.Lock()
	existing, exists := store.jobs[job.JobID]
	if exists {
		metadata = existing.sessionMetadata
	} else if job.Session != nil {
		store.sessionOrder++
		metadata.SessionOrder = store.sessionOrder
	}
	store.sessionOrder = max(store.sessionOrder, metadata.SessionOrder)
	record := storedJob{JobRecord: job, sessionMetadata: metadata}
	store.mu.Unlock()
	return store.persist(record, existing, exists)
}

// Update serializes a read-modify-write with other writes to the same job.
// The session is copied for the mutator. Other reference fields may be replaced
// but their contents must be treated as immutable.
func (store *JobStore) Update(id string, mutate func(protocol.JobRecord) (protocol.JobRecord, bool)) (updated protocol.JobRecord, ok, changed bool, err error) {
	stripe := store.jobLock(id)
	stripe.Lock()
	defer stripe.Unlock()
	store.mu.RLock()
	existing, ok := store.jobs[id]
	store.mu.RUnlock()
	if !ok {
		return protocol.JobRecord{}, false, false, nil
	}
	input := existing.JobRecord
	if input.Session != nil {
		session := *input.Session
		input.Session = &session
	}
	next, shouldSave := mutate(input)
	if !shouldSave {
		return existing.JobRecord, true, false, nil
	}
	if next.JobID != id {
		return existing.JobRecord, true, false, fmt.Errorf("cannot change job ID %q to %q", id, next.JobID)
	}
	if err := store.persist(storedJob{JobRecord: next, sessionMetadata: existing.sessionMetadata}, existing, true); err != nil {
		return existing.JobRecord, true, false, err
	}
	return next, true, true, nil
}

func jobStripe(id string) uint32 {
	hash := uint32(2166136261)
	for i := range len(id) {
		hash = (hash ^ uint32(id[i])) * 16777619
	}
	return hash % 64
}

func (store *JobStore) jobLock(id string) *sync.Mutex {
	return &store.jobLocks[jobStripe(id)]
}

// persist requires the job stripe and acquires mu only to publish the commit.
func (store *JobStore) persist(record, existing storedJob, exists bool) error {
	safe := diskJob(record)
	if !record.Terminal() && !reflect.DeepEqual(safe.Request, record.Request) {
		aead, err := store.recordCipher()
		if err != nil {
			return err
		}
		plain, err := json.Marshal(record.Request)
		if err != nil {
			return err
		}
		safe.ProtectedRequest = aead.Seal(nil, nil, plain, []byte("job:"+record.JobID))
		clear(plain)
	}
	if err := store.writeJSON(record.JobID+".json", safe); err != nil {
		return err
	}
	if record.Terminal() {
		// An old command may carry opaque worker metadata. Keep it in memory only.
		if record.Request.Kind == protocol.Command {
			safe.Request.Payload = record.Request.Payload
		}
		record = safe
	}
	// Replacing a record preserves its job ID and owner metadata. Status-only
	// writes can leave the existing index entries in place.
	reindex := !exists || !sameSessionIndex(record.Session, existing.Session)
	store.mu.Lock()
	defer store.mu.Unlock()
	if record.Terminal() || exists && existing.Terminal() {
		store.healthRevision++
		store.healthCache = nil
	}
	if exists {
		if reindex {
			store.unindexLocked(existing)
		}
		if existing.Terminal() {
			store.liveStats.subtract(existing.JobRecord)
		}
	}
	if record.Terminal() {
		store.liveStats.add(record.JobRecord)
		delete(store.active, record.JobID)
	} else {
		store.active[record.JobID] = struct{}{}
	}
	store.jobs[record.JobID] = record
	if reindex {
		store.indexLocked(record)
	}
	return nil
}

func sameSessionIndex(a, b *protocol.JobSession) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.ID == b.ID && a.Origin == b.Origin && a.Explicit == b.Explicit
}

func (store *JobStore) writeJSON(name string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return atomicfile.WritePrivate(filepath.Join(store.dir, name), append(raw, '\n'))
}

func (store *JobStore) Get(id string) (protocol.JobRecord, bool) {
	store.mu.RLock()
	defer store.mu.RUnlock()
	job, ok := store.jobs[id]
	return job.JobRecord, ok
}

// activeFor reads a node's inflight index while its owner holds hub.mu.
// A dispatch may still be persisting, and a committed result may be waiting
// to remove its index entry. Neither belongs in a registration snapshot.
func (store *JobStore) activeFor(nodeID string, ids map[string]bool) []protocol.JobRecord {
	store.mu.RLock()
	defer store.mu.RUnlock()
	jobs := make([]protocol.JobRecord, 0, len(ids))
	for id := range ids {
		if job, ok := store.jobs[id]; ok && job.NodeID == nodeID && !job.Terminal() {
			jobs = append(jobs, job.JobRecord)
		}
	}
	return jobs
}

// Active returns all non-terminal jobs sorted by newest creation time.
func (store *JobStore) Active() []protocol.JobRecord {
	store.mu.RLock()
	jobs := make([]protocol.JobRecord, 0, len(store.active))
	for id := range store.active {
		if job, ok := store.jobs[id]; ok && !job.Terminal() {
			jobs = append(jobs, job.JobRecord)
		}
	}
	store.mu.RUnlock()
	slices.SortFunc(jobs, compareJobs)
	return jobs
}

func (store *JobStore) List() []protocol.JobRecord {
	store.mu.RLock()
	jobs := make([]protocol.JobRecord, 0, len(store.jobs))
	for _, job := range store.jobs {
		jobs = append(jobs, job.JobRecord)
	}
	store.mu.RUnlock()
	slices.SortFunc(jobs, compareJobs)
	return jobs
}

func compareJobs(a, b protocol.JobRecord) int {
	if order := b.CreatedAt.Compare(a.CreatedAt); order != 0 {
		return order
	}
	return strings.Compare(a.JobID, b.JobID)
}

func automaticOwner(job storedJob) (autoOwnerKey, bool) {
	if job.Session == nil || job.Session.ID == "" || job.Session.Explicit {
		return autoOwnerKey{}, false
	}
	return autoOwnerKey{job.Session.Origin, job.SessionOwner}, true
}

func (store *JobStore) indexLocked(job storedJob) {
	addJobToIndex(store.bySession, jobSessionID(job.JobRecord), job.JobID)
	if owner, ok := automaticOwner(job); ok {
		addJobToIndex(store.byAutoOwner, owner, job.JobID)
	}
}

func (store *JobStore) unindexLocked(job storedJob) {
	removeJobFromIndex(store.bySession, jobSessionID(job.JobRecord), job.JobID)
	if owner, ok := automaticOwner(job); ok {
		removeJobFromIndex(store.byAutoOwner, owner, job.JobID)
	}
}

func addJobToIndex[K comparable](index map[K]map[string]struct{}, key K, id string) {
	ids := index[key]
	if ids == nil {
		ids = make(map[string]struct{})
		index[key] = ids
	}
	ids[id] = struct{}{}
}

func removeJobFromIndex[K comparable](index map[K]map[string]struct{}, key K, id string) {
	ids := index[key]
	delete(ids, id)
	if len(ids) == 0 {
		delete(index, key)
	}
}

func (store *JobStore) collectSessionLocked(ids map[string]struct{}) []storedJob {
	if len(ids) == 0 {
		return nil
	}
	jobs := make([]storedJob, 0, len(ids))
	for id := range ids {
		jobs = append(jobs, store.jobs[id])
	}
	return jobs
}

func (store *JobStore) jobsBySession(id string) []storedJob {
	store.mu.RLock()
	jobs := store.collectSessionLocked(store.bySession[id])
	store.mu.RUnlock()
	slices.SortFunc(jobs, compareSessionJobs)
	return jobs
}

func (store *JobStore) latestAutoSession(origin, owner string) []storedJob {
	key := autoOwnerKey{origin, owner}
	store.mu.RLock()
	var best storedJob
	for id := range store.byAutoOwner[key] {
		job := store.jobs[id]
		if best.Session == nil || compareSessionJobs(job, best) < 0 {
			best = job
		}
	}
	if best.Session == nil {
		store.mu.RUnlock()
		return nil
	}
	ids := store.bySession[best.Session.ID]
	jobs := make([]storedJob, 0, len(ids))
	for id := range ids {
		job := store.jobs[id]
		if owner, ok := automaticOwner(job); ok && owner == key {
			jobs = append(jobs, job)
		}
	}
	store.mu.RUnlock()
	slices.SortFunc(jobs, compareSessionJobs)
	return jobs
}

func (store *JobStore) groupedSessions() map[string][]storedJob {
	store.mu.RLock()
	groups := make(map[string][]storedJob, len(store.bySession))
	for id, ids := range store.bySession {
		groups[id] = store.collectSessionLocked(ids)
	}
	store.mu.RUnlock()
	for _, jobs := range groups {
		slices.SortFunc(jobs, compareSessionJobs)
	}
	return groups
}

func compareSessionJobs(a, b storedJob) int {
	if order := b.CreatedAt.Compare(a.CreatedAt); order != 0 {
		return order
	}
	if order := cmp.Compare(b.SessionOrder, a.SessionOrder); order != 0 {
		return order
	}
	return strings.Compare(a.JobID, b.JobID)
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
	store.pruneMu.Lock()
	defer store.pruneMu.Unlock()

	store.mu.RLock()
	var terminal []storedJob
	for _, job := range store.jobs {
		if job.Terminal() {
			terminal = append(terminal, job)
		}
	}
	archiveDirty := store.archiveDirty
	store.mu.RUnlock()
	slices.SortFunc(terminal, func(a, b storedJob) int {
		if order := b.UpdatedAt.Compare(a.UpdatedAt); order != 0 {
			return order
		}
		if order := b.CreatedAt.Compare(a.CreatedAt); order != 0 {
			return order
		}
		return strings.Compare(a.JobID, b.JobID)
	})
	var candidates []storedJob
	for i, job := range terminal {
		if (maxAge <= 0 || now.Sub(job.UpdatedAt) <= maxAge) && (maxTerminal <= 0 || i < maxTerminal) {
			continue
		}
		candidates = append(candidates, job)
	}
	if len(candidates) == 0 && !archiveDirty {
		return 0, nil
	}
	totalRemoved := 0
	for len(candidates) > 0 || archiveDirty {
		limit := min(len(candidates), maxPruneBatch)
		batch := candidates[:limit]
		candidates = candidates[limit:]
		removedCount, stop, err := store.pruneBatch(batch, archiveDirty)
		totalRemoved += removedCount
		archiveDirty = false
		if err != nil || stop {
			return totalRemoved, err
		}
	}
	return totalRemoved, nil
}

// pruneBatch holds at most maxPruneBatch job stripes for one stats.json commit
// and releases them before returning so callers never pin stripes across batches.
func (store *JobStore) pruneBatch(batch []storedJob, forceCommit bool) (int, bool, error) {
	store.mu.RLock()
	archived := store.archived
	store.mu.RUnlock()
	var removed []storedJob
	var removeErr error
	var held [len(store.jobLocks)]bool
	defer func() {
		for i, locked := range held {
			if locked {
				store.jobLocks[i].Unlock()
			}
		}
	}()
	for _, job := range batch {
		stripe := jobStripe(job.JobID)
		if !held[stripe] {
			store.jobLocks[stripe].Lock()
		}
		store.mu.RLock()
		current, ok := store.jobs[job.JobID]
		store.mu.RUnlock()
		if !ok || !current.Terminal() || !current.UpdatedAt.Equal(job.UpdatedAt) || !current.CreatedAt.Equal(job.CreatedAt) {
			if !held[stripe] {
				store.jobLocks[stripe].Unlock()
			}
			continue
		}
		held[stripe] = true
		if err := os.Remove(filepath.Join(store.dir, job.JobID+".json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			removeErr = err
			break
		}
		removed = append(removed, current)
		archived.add(current.JobRecord)
	}
	if len(removed) == 0 && !forceCommit {
		return 0, removeErr != nil, removeErr
	}
	if err := store.writeJSON("stats.json", archived); err != nil {
		// Restore the job files if their totals could not be committed.
		var lost []storedJob
		pruneErr := errors.Join(removeErr, err)
		for _, job := range removed {
			if err := store.writeJSON(job.JobID+".json", diskJob(job)); err != nil {
				pruneErr = errors.Join(pruneErr, fmt.Errorf("restore job %s: %w", job.JobID, err))
				lost = append(lost, job)
			}
		}
		store.mu.Lock()
		for _, job := range lost {
			store.removeTerminalLocked(job)
			store.archived.add(job.JobRecord)
			store.archiveDirty = true
		}
		store.mu.Unlock()
		return len(lost), true, pruneErr
	}
	store.mu.Lock()
	store.archived, store.archiveDirty = archived, false
	for _, job := range removed {
		store.removeTerminalLocked(job)
	}
	store.mu.Unlock()
	return len(removed), removeErr != nil, removeErr
}

func (store *JobStore) removeTerminalLocked(job storedJob) {
	store.healthRevision++
	store.healthCache = nil
	delete(store.active, job.JobID)
	delete(store.jobs, job.JobID)
	store.unindexLocked(job)
	store.liveStats.subtract(job.JobRecord)
}
