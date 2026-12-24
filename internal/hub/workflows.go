package hub

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"banyan/internal/atomicfile"
	"banyan/internal/gitsync"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
)

const maxWorkflowStages = 32

type workflowStore struct {
	dir     string
	pruneMu sync.Mutex
	mu      sync.RWMutex
	entries map[string]*workflowState
	ctx     context.Context
	cancel  context.CancelFunc
	runs    sync.WaitGroup
}

type workflowState struct {
	mu     sync.Mutex
	record protocol.WorkflowRecord // slices are immutable after publication
	cancel context.CancelFunc
	done   chan struct{}
}

func openWorkflowStore(dataDir string) (*workflowStore, error) {
	dir := filepath.Join(dataDir, "workflows")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	store := &workflowStore{dir: dir, entries: make(map[string]*workflowState)}
	for _, file := range files {
		id, ok := strings.CutSuffix(file.Name(), ".json")
		if file.IsDir() || !ok || !protocol.ValidJobID(id) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, file.Name()))
		if err != nil {
			return nil, err
		}
		var record protocol.WorkflowRecord
		if err := json.Unmarshal(raw, &record); err != nil {
			return nil, fmt.Errorf("load workflow %s: %w", id, err)
		}
		if record.WorkflowID != id {
			return nil, fmt.Errorf("workflow ID does not match file %s", file.Name())
		}
		if !record.Terminal() {
			record.Status, record.Error = protocol.Failed, "hub restarted before workflow completed"
			record.UpdatedAt = time.Now().UTC()
			for i, stage := range record.Stages {
				switch stage.Status {
				case protocol.Succeeded, protocol.Failed, protocol.Cancelled, protocol.Skipped:
				default:
					if stage.JobID == "" {
						record.Stages[i].Status = protocol.Skipped
					} else {
						record.Stages[i].Status, record.Stages[i].Error = protocol.Failed, record.Error
					}
				}
			}
			if err := store.save(record); err != nil {
				return nil, fmt.Errorf("recover workflow %s: %w", id, err)
			}
		}
		done := make(chan struct{})
		close(done)
		store.entries[id] = &workflowState{record: record, done: done}
	}
	store.ctx, store.cancel = context.WithCancel(context.Background())
	return store, nil
}

func (store *workflowStore) save(record protocol.WorkflowRecord) error {
	if !protocol.ValidJobID(record.WorkflowID) {
		return fmt.Errorf("invalid workflow ID %q", record.WorkflowID)
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return atomicfile.WritePrivate(filepath.Join(store.dir, record.WorkflowID+".json"), append(raw, '\n'))
}

// Prune removes terminal workflows past the age or count limit.
func (store *workflowStore) Prune(now time.Time, maxAge time.Duration, maxTerminal int) (int, error) {
	store.pruneMu.Lock()
	defer store.pruneMu.Unlock()

	store.mu.RLock()
	var terminal []protocol.WorkflowRecord
	for _, state := range store.entries {
		if record := state.snapshot(); record.Terminal() {
			terminal = append(terminal, record)
		}
	}
	store.mu.RUnlock()
	slices.SortFunc(terminal, func(a, b protocol.WorkflowRecord) int {
		if order := workflowRetentionTime(b).Compare(workflowRetentionTime(a)); order != 0 {
			return order
		}
		return strings.Compare(a.WorkflowID, b.WorkflowID)
	})
	var removedIDs []string
	var removeErr error
	for i, record := range terminal {
		if (maxAge <= 0 || now.Sub(workflowRetentionTime(record)) <= maxAge) && (maxTerminal <= 0 || i < maxTerminal) {
			continue
		}
		if err := os.Remove(filepath.Join(store.dir, record.WorkflowID+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			removeErr = fmt.Errorf("remove workflow %s: %w", record.WorkflowID, err)
			break
		}
		removedIDs = append(removedIDs, record.WorkflowID)
	}
	if len(removedIDs) > 0 {
		store.mu.Lock()
		for _, id := range removedIDs {
			delete(store.entries, id)
		}
		store.mu.Unlock()
	}
	return len(removedIDs), removeErr
}

func workflowRetentionTime(record protocol.WorkflowRecord) time.Time {
	if record.UpdatedAt.IsZero() {
		return record.CreatedAt
	}
	return record.UpdatedAt
}

func (store *workflowStore) close() {
	store.mu.Lock()
	store.cancel()
	store.mu.Unlock()
	store.runs.Wait()
}

func (store *workflowStore) get(id string) *workflowState {
	store.mu.RLock()
	defer store.mu.RUnlock()
	return store.entries[id]
}

func (state *workflowState) snapshot() protocol.WorkflowRecord {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.record
}

func (hub *Hub) publishWorkflow(record protocol.WorkflowRecord) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	hub.publishEventLocked(protocol.ClusterEvent{
		Type: "workflow.updated", WorkflowID: record.WorkflowID, SessionID: record.SessionID, Status: record.Status,
	})
}

func (hub *Hub) updateWorkflow(state *workflowState, change func(*protocol.WorkflowRecord)) {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.record.Terminal() {
		return
	}
	record := state.record
	record.Stages = slices.Clone(record.Stages)
	change(&record)
	record.Error = logclean.Redact(record.Error)
	for i := range record.Stages {
		record.Stages[i].Summary = logclean.Redact(record.Stages[i].Summary)
		record.Stages[i].Error = logclean.Redact(record.Stages[i].Error)
		if len(record.Stages[i].ErrorHighlights) > 0 {
			highlights := slices.Clone(record.Stages[i].ErrorHighlights)
			for j := range highlights {
				highlights[j] = logclean.Redact(highlights[j])
			}
			record.Stages[i].ErrorHighlights = highlights
		}
	}
	record.UpdatedAt = hub.now().UTC()
	if err := hub.workflows.save(record); err != nil {
		hub.logger.Printf("could not persist workflow %s: %v", record.WorkflowID, err)
		if record.Terminal() {
			if record.Status == protocol.Succeeded {
				record.Status = protocol.Failed
			}
			record.Error = strings.TrimSpace(record.Error + " could not persist workflow: " + err.Error())
		}
	}
	state.record = record
	hub.publishWorkflow(record)
	if record.Terminal() {
		close(state.done)
	}
}

func (hub *Hub) serveStartWorkflow(w http.ResponseWriter, r *http.Request) {
	var req protocol.WorkflowRequest
	if err := readJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateWorkflowRequest(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var bodyID json.RawMessage
	if req.SessionID != "" {
		bodyID, _ = json.Marshal(req.SessionID)
	}
	session, ok := readJobSession(w, r, bodyID, req.SessionTitle)
	if !ok {
		return
	}
	record, status, err := hub.submitWorkflow(req, session)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, status, record)
}

func validateWorkflowRequest(req protocol.WorkflowRequest) error {
	switch req.Mode {
	case protocol.WorkflowRelay, protocol.WorkflowFanout:
	default:
		return errors.New("workflow mode must be relay or fanout")
	}
	if strings.TrimSpace(req.RepoPath) == "" || len(req.Stages) == 0 {
		return errors.New("workflow requires repo_path and at least one stage")
	}
	if len(req.Stages) > maxWorkflowStages {
		return fmt.Errorf("workflow supports at most %d stages", maxWorkflowStages)
	}
	return nil
}

func (hub *Hub) submitWorkflow(req protocol.WorkflowRequest, session sessionInput) (protocol.WorkflowRecord, int, error) {
	id := requestID()
	session.ID, session.Explicit = cmp.Or(session.ID, "wf-"+id[:16]), true
	session.ThreadRef = cmp.Or(session.ThreadRef, protocol.CleanSessionText(req.ThreadRef, 128))
	session.setHints(req.RepoPath, cmp.Or(req.Prompt, req.Stages[0].Prompt))
	now := hub.now().UTC()
	record := protocol.WorkflowRecord{
		WorkflowID: id, Mode: req.Mode, Status: protocol.Dispatched, RepoPath: req.RepoPath,
		SessionID: session.ID, ThreadRef: session.ThreadRef, CreatedAt: now, UpdatedAt: now,
		Stages: make([]protocol.WorkflowStageResult, len(req.Stages)),
	}
	inputs := make([]protocol.RemoteAgentRequest, len(req.Stages))
	for i, stage := range req.Stages {
		input := protocol.RemoteAgentRequest{
			Agent: stage.Agent, Prompt: cmp.Or(stage.Prompt, req.Prompt), Model: stage.Model,
			Sandbox: stage.Sandbox, TimeoutSec: stage.TimeoutSec, ExtraArgs: stage.ExtraArgs,
			Selector: agentSelector(stage.Agent, stage.Selector),
		}
		if err := validateAgentJob(input); err != nil {
			return protocol.WorkflowRecord{}, http.StatusBadRequest, fmt.Errorf("stage %d: %w", i+1, err)
		}
		name := cmp.Or(protocol.CleanSessionText(stage.Name, 120), fmt.Sprintf("%s-%d", stage.Agent, i+1))
		record.Stages[i] = protocol.WorkflowStageResult{
			Index: i, Name: name, Agent: stage.Agent, Model: stage.Model, Status: protocol.Dispatched,
		}
		inputs[i] = input
	}

	status, err := hub.startWorkflow(record, req, inputs, session)
	return record, status, err
}

func (hub *Hub) startWorkflow(record protocol.WorkflowRecord, req protocol.WorkflowRequest, inputs []protocol.RemoteAgentRequest, session sessionInput) (int, error) {
	store := hub.workflows
	store.mu.RLock()
	closing := store.ctx.Err() != nil
	store.mu.RUnlock()
	if closing {
		return http.StatusServiceUnavailable, errors.New("hub is closing")
	}
	if err := store.save(record); err != nil {
		return http.StatusInternalServerError, err
	}
	store.mu.Lock()
	if store.ctx.Err() != nil {
		store.mu.Unlock()
		_ = os.Remove(filepath.Join(store.dir, record.WorkflowID+".json"))
		return http.StatusServiceUnavailable, errors.New("hub is closing")
	}
	ctx, cancel := context.WithCancel(store.ctx)
	state := &workflowState{record: record, cancel: cancel, done: make(chan struct{})}
	store.entries[record.WorkflowID] = state
	store.runs.Go(func() {
		defer cancel()
		hub.runWorkflow(ctx, state, req, record.Stages, inputs, session)
	})
	store.mu.Unlock()
	hub.publishWorkflow(record)
	return http.StatusAccepted, nil
}

func (hub *Hub) serveWorkflows(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid workflows query")
		return
	}
	offset, limit, ok := readJobPage(w, query)
	if !ok {
		return
	}
	store := hub.workflows
	store.mu.RLock()
	states := make([]*workflowState, 0, len(store.entries))
	for _, state := range store.entries {
		states = append(states, state)
	}
	store.mu.RUnlock()
	records := make([]protocol.WorkflowRecord, 0, len(states))
	for _, state := range states {
		record := state.snapshot()
		if (query.Has("session_id") && record.SessionID != query.Get("session_id")) ||
			(query.Has("status") && record.Status != query.Get("status")) ||
			(query.Has("mode") && record.Mode != query.Get("mode")) {
			continue
		}
		records = append(records, record)
	}
	slices.SortFunc(records, func(a, b protocol.WorkflowRecord) int {
		if order := b.CreatedAt.Compare(a.CreatedAt); order != 0 {
			return order
		}
		return strings.Compare(a.WorkflowID, b.WorkflowID)
	})
	w.Header().Set("X-Total-Count", strconv.Itoa(len(records)))
	records = records[min(offset, len(records)):]
	if limit > 0 {
		records = records[:min(limit, len(records))]
	}
	writeJSON(w, http.StatusOK, records)
}

func (hub *Hub) workflowForRequest(w http.ResponseWriter, r *http.Request) *workflowState {
	state := hub.workflows.get(r.PathValue("id"))
	if state == nil {
		writeError(w, http.StatusNotFound, "workflow not found")
	}
	return state
}

func (hub *Hub) serveWorkflow(w http.ResponseWriter, r *http.Request) {
	if state := hub.workflowForRequest(w, r); state != nil {
		writeJSON(w, http.StatusOK, state.snapshot())
	}
}

func (hub *Hub) serveWorkflowWait(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid workflow wait query")
		return
	}
	timeout := 30
	if query.Has("timeout_sec") {
		timeout, err = strconv.Atoi(query.Get("timeout_sec"))
		if err != nil || timeout < 1 || timeout > 120 {
			writeError(w, http.StatusBadRequest, "timeout_sec must be an integer between 1 and 120")
			return
		}
	}
	state := hub.workflowForRequest(w, r)
	if state == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(timeout)*time.Second)
	defer cancel()
	select {
	case <-state.done:
	case <-ctx.Done():
	}
	record := state.snapshot()
	status := http.StatusAccepted
	if record.Terminal() {
		status = http.StatusOK
	}
	writeJSON(w, status, record)
}

func (hub *Hub) serveWorkflowCancel(w http.ResponseWriter, r *http.Request) {
	state := hub.workflowForRequest(w, r)
	if state == nil {
		return
	}
	hub.updateWorkflow(state, func(record *protocol.WorkflowRecord) {
		state.cancel()
		record.Status = protocol.Cancelling
	})
	select {
	case <-state.done:
		writeJSON(w, http.StatusOK, state.snapshot())
	case <-r.Context().Done():
	}
}

func (hub *Hub) runWorkflow(ctx context.Context, state *workflowState, req protocol.WorkflowRequest, stages []protocol.WorkflowStageResult, inputs []protocol.RemoteAgentRequest, session sessionInput) {
	hub.updateWorkflow(state, func(record *protocol.WorkflowRecord) {
		if ctx.Err() == nil {
			record.Status = protocol.Running
		}
	})

	snapshotCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	base, err := gitsync.PrepareSnapshotContext(snapshotCtx, req.RepoPath, req.IncludeOverlay)
	cancel()
	if err == nil {
		runStage := func(i int, history []protocol.WorkflowStageResult) protocol.WorkflowStageResult {
			stage := hub.runWorkflowStage(ctx, state, req, session, base, stages[i], inputs[i], history)
			hub.updateWorkflow(state, func(record *protocol.WorkflowRecord) { record.Stages[i] = stage })
			return stage
		}
		switch req.Mode {
		case protocol.WorkflowRelay:
			var history []protocol.WorkflowStageResult
			stopOnFailure := req.StopOnFailure == nil || *req.StopOnFailure
			for i := range stages {
				if ctx.Err() != nil {
					break
				}
				stage := runStage(i, history)
				if stage.Status == protocol.Cancelled || (stage.Status == protocol.Failed && stopOnFailure) {
					break
				}
				if stage.JobID != "" {
					if stage.Status == protocol.Failed && stage.Branch == "" && stage.DiffPatch == "" && stage.DiffArtifactID == "" {
						continue
					}
					if len(history) > 0 {
						prev := history[len(history)-1]
						if (prev.NodeID != stage.NodeID || prev.Branch == "") && stage.Branch != "" {
							history = history[:0]
						}
					}
					history = append(history, stage)
				}
			}
		case protocol.WorkflowFanout:
			maxParallel := min(16, max(1, cmp.Or(req.MaxParallel, len(stages))))
			var next int
			var queue sync.Mutex
			var branches sync.WaitGroup
			for range min(maxParallel, len(stages)) {
				branches.Go(func() {
					for ctx.Err() == nil {
						queue.Lock()
						i := next
						next++
						queue.Unlock()
						if i >= len(stages) {
							return
						}
						runStage(i, nil)
					}
				})
			}
			branches.Wait()
		}
	}

	hub.updateWorkflow(state, func(record *protocol.WorkflowRecord) {
		record.Status = protocol.Succeeded
		for i, stage := range record.Stages {
			switch stage.Status {
			case protocol.Dispatched:
				record.Stages[i].Status = protocol.Skipped
			case protocol.Failed, protocol.Cancelled:
				record.Status = protocol.Failed
				if record.Error == "" {
					record.Error = stage.Name + ": " + cmp.Or(stage.Error, stage.Status)
				}
				if stage.Status == protocol.Cancelled && req.Mode == protocol.WorkflowRelay {
					record.Status = protocol.Cancelled
				}
			}
		}
		if err != nil {
			record.Status, record.Error = protocol.Failed, err.Error()
		}
		if ctx.Err() != nil {
			record.Status, record.Error = protocol.Cancelled, ""
		}
		if req.Mode == protocol.WorkflowFanout {
			record.FileOverlaps = workflowFileOverlaps(record.Stages)
		}
	})
}

func (hub *Hub) runWorkflowStage(ctx context.Context, state *workflowState, req protocol.WorkflowRequest, session sessionInput, base *protocol.SyncPayload, stage protocol.WorkflowStageResult, input protocol.RemoteAgentRequest, history []protocol.WorkflowStageResult) protocol.WorkflowStageResult {
	fail := func(err error) protocol.WorkflowStageResult {
		if ctx.Err() != nil {
			stage.Status = protocol.Skipped
		} else {
			stage.Status, stage.Error = protocol.Failed, err.Error()
		}
		return stage
	}

	snapshotCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := snapshotCtx.Err(); err != nil {
		return fail(err)
	}
	var prev protocol.WorkflowStageResult
	if len(history) > 0 {
		prev = history[len(history)-1]
	}
	node, err := hub.selectSnapshotNode(input.Selector, false, base, protocol.RemoteAgent)
	if prev.Branch != "" && (input.Selector.TargetNode == "" || input.Selector.TargetNode == protocol.Auto) {
		selector := input.Selector
		selector.TargetNode = prev.NodeID
		if local, localErr := hub.selectJobNode(selector, false); localErr == nil {
			node, err = local, nil
		}
	}
	if err != nil {
		return fail(err)
	}

	input.IncludeOverlay = req.IncludeOverlay
	snapshot := base
	if prev.JobID != "" {
		patch := []byte(nil)
		input.IncludeOverlay = false
		if node.NodeID == prev.NodeID && prev.Branch != "" {
			input.ContinueJobID, input.BaseBranch = prev.JobID, prev.Branch
		} else {
			patch, err = hub.relayDiff(snapshotCtx, req.RepoPath, base, history)
			if err != nil {
				return fail(fmt.Errorf("relay from %s: %w", prev.Name, err))
			}
			input.IncludeOverlay = len(patch) != 0
		}
		snapshot, err = gitsync.WithDiffOverlay(base, patch)
		if err != nil {
			return fail(err)
		}
		if req.PassSummary == nil || *req.PassSummary {
			input.Prompt = workflowHandoff(prev) + input.Prompt
		}
	}
	retry := retrySpec{workflowCtx: ctx}
	if input.BaseBranch != "" {
		retry.relayHistory = slices.Clone(history)
	}
	job, err := hub.dispatchWorkflowStage(snapshotCtx, req, snapshot, input, node.NodeID, prev.JobID, session, retry)
	cancel()
	if err != nil {
		return fail(err)
	}

	var result protocol.JobRecord
	var ok bool
	var waitErr error
	for {
		stage.JobID, stage.NodeID = job.JobID, job.NodeID
		hub.updateWorkflow(state, func(record *protocol.WorkflowRecord) { record.Stages[stage.Index] = stage })
		result, ok, waitErr = hub.waitJobTransition(ctx, job.JobID, true)
		if !ok || (result.Status != protocol.Cancelled && result.Status != protocol.Cancelling) {
			break
		}
		replacementID := hub.waitWatchdogReplacement(job.JobID)
		replacement, found := hub.store.Get(replacementID)
		if !found {
			break
		}
		job = replacement
	}
	if !ok {
		stage.Status, stage.Error = protocol.Failed, "child job not found"
		return stage
	}
	if !result.Terminal() && ctx.Err() != nil {
		cancelled, found, err := hub.cancel(job.JobID)
		if err != nil {
			stage.Error = fmt.Sprintf("cancel child job: %v", err)
			hub.logger.Printf("workflow child job %s: %s", job.JobID, stage.Error)
		}
		if found && err == nil {
			result = cancelled
		}
		if !result.Terminal() {
			result.Status = protocol.Cancelled
		}
	} else if waitErr != nil && !result.Terminal() {
		stage.Status, stage.Error = protocol.Failed, waitErr.Error()
		return stage
	}
	stage.Status, stage.DurationMS = result.Status, result.DurationMS
	stage.ChangedFiles = result.ChangedFiles
	stage.DiffPatch, stage.DiffPatchEncoding, stage.DiffArtifactID = result.DiffPatch, result.DiffPatchEncoding, result.DiffArtifactID
	stage.DiffBytes = result.DiffBytes
	if stage.DiffBytes == 0 && (stage.DiffPatch != "" || stage.DiffArtifactID != "") && ctx.Err() == nil {
		patch, err := hub.workflowDiff(ctx, stage)
		if err == nil {
			stage.DiffBytes = len(patch)
		}
	}
	stage.Model, stage.Summary, stage.ErrorHighlights = cmp.Or(result.Model, stage.Model), result.Summary, result.ErrorHighlights
	if result.Sync != nil {
		stage.Branch = result.Sync.Branch
	}
	if stage.Status == protocol.Failed {
		stage.Error = fmt.Sprintf("agent job failed (exit code %d)", result.ExitCode)
		if len(stage.ErrorHighlights) > 0 {
			stage.Error = stage.ErrorHighlights[0]
		} else if stage.Summary != "" {
			stage.Error = stage.Summary
		}
	}
	return stage
}

func (hub *Hub) dispatchWorkflowStage(ctx context.Context, req protocol.WorkflowRequest, snapshot *protocol.SyncPayload, input protocol.RemoteAgentRequest, nodeID, parentID string, session sessionInput, retry retrySpec) (protocol.JobRecord, error) {
	attempted := make(map[string]bool)
	input.RepoPath = req.RepoPath
	for {
		var err error
		input.Snapshot, _, err = hub.snapshotForNode(ctx, req.RepoPath, snapshot, nodeID)
		if err != nil {
			return protocol.JobRecord{}, err
		}
		if err := ctx.Err(); err != nil {
			return protocol.JobRecord{}, err
		}
		job, status, err := hub.dispatchAgentJob(input, nodeID, parentID, session.ThreadRef, session, retry)
		if status != http.StatusConflict || req.Mode != protocol.WorkflowFanout {
			return job, err
		}
		// Another branch can claim the selected worker while Git is syncing.
		// A replacement worker needs its own probe and bundle.
		attempted[nodeID] = true
		alternate, selectErr := hub.selectJobNode(input.Selector, false)
		if selectErr != nil || attempted[alternate.NodeID] {
			return job, err
		}
		nodeID = alternate.NodeID
	}
}

func inlineWorkflowDiff(stage protocol.WorkflowStageResult) ([]byte, error) {
	switch stage.DiffPatchEncoding {
	case "":
		return []byte(stage.DiffPatch), nil
	case "base64":
		return base64.StdEncoding.Strict().DecodeString(stage.DiffPatch)
	default:
		return nil, fmt.Errorf("unknown diff encoding %q", stage.DiffPatchEncoding)
	}
}

func (hub *Hub) workflowDiff(ctx context.Context, stage protocol.WorkflowStageResult) ([]byte, error) {
	if stage.DiffPatch != "" || stage.DiffArtifactID == "" {
		return inlineWorkflowDiff(stage)
	}
	if !logclean.ValidArtifactID(stage.DiffArtifactID) {
		return nil, errors.New("invalid diff artifact ID")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	envelope, err := hub.callWorker(ctx, stage.NodeID, protocol.ReadArtifact, protocol.ArtifactResult,
		protocol.ReadArtifactRequest{ArtifactID: stage.DiffArtifactID, Kind: "image"})
	if err != nil {
		return nil, err
	}
	var result protocol.ReadArtifactResponse
	if json.Unmarshal(envelope.Payload, &result) != nil || result.ArtifactID != stage.DiffArtifactID {
		return nil, errors.New("worker returned an invalid diff artifact response")
	}
	if result.NotFound || result.Error != "" {
		return nil, fmt.Errorf("diff artifact unavailable: %s", cmp.Or(result.Error, "not found"))
	}
	return decodeRawArtifact(result)
}

func (hub *Hub) relayDiff(ctx context.Context, repoPath string, base *protocol.SyncPayload, history []protocol.WorkflowStageResult) ([]byte, error) {
	// Jobs continuing a local branch report incremental diffs. Collect every
	// non-empty patch across history so a no-op review stage never drops prior work.
	var patches [][]byte
	for _, stage := range history {
		patch, err := hub.workflowDiff(ctx, stage)
		if err != nil {
			return nil, err
		}
		if len(patch) != 0 {
			patches = append(patches, patch)
		}
	}
	if len(patches) == 0 {
		return nil, nil
	}
	if len(patches) == 1 {
		return patches[0], nil
	}
	return gitsync.CombineDiffs(ctx, repoPath, base.HEAD, patches)
}

func workflowHandoff(stage protocol.WorkflowStageResult) string {
	var files strings.Builder
	for _, path := range stage.ChangedFiles {
		if files.Len()+len(path)+2 > 576 {
			files.WriteString("...")
			break
		}
		if files.Len() > 0 {
			files.WriteString(", ")
		}
		files.WriteString(protocol.CleanSessionText(path, 576))
	}
	summary := protocol.CleanSessionText(strings.Join(strings.Fields(stage.Summary), " "), 640)
	return fmt.Sprintf("Handoff from %s (%s, %s)\nChanged files: %s\nSummary: %s\n\n",
		clipWorkflowText(stage.Name, 120), stage.Agent, stage.Status, cmp.Or(files.String(), "none"),
		cmp.Or(clipWorkflowText(summary, 640), "none"))
}

func clipWorkflowText(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	for !utf8.RuneStart(value[limit]) {
		limit--
	}
	return value[:limit]
}

func workflowFileOverlaps(stages []protocol.WorkflowStageResult) []protocol.FileOverlap {
	touched := make(map[string][]string)
	for _, stage := range stages {
		seen := make(map[string]bool, len(stage.ChangedFiles))
		for _, path := range stage.ChangedFiles {
			if !seen[path] {
				seen[path] = true
				touched[path] = append(touched[path], stage.Name)
			}
		}
	}
	var overlaps []protocol.FileOverlap
	for path, names := range touched {
		if len(names) > 1 {
			overlaps = append(overlaps, protocol.FileOverlap{Path: path, Stages: names})
		}
	}
	slices.SortFunc(overlaps, func(a, b protocol.FileOverlap) int { return strings.Compare(a.Path, b.Path) })
	return overlaps
}
