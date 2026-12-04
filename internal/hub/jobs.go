package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"banyan/internal/gitsync"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
	"banyan/internal/ws"
)

var errWorkerUnavailable = errors.New("worker is offline or disconnected")

func (hub *Hub) callWorker(ctx context.Context, nodeID string, kind, want protocol.MessageType, payload any) (protocol.Envelope, error) {
	id := requestID()
	response := make(chan protocol.Envelope, 1)
	hub.mu.Lock()
	worker := hub.workers[nodeID]
	if worker == nil || hub.closed {
		hub.mu.Unlock()
		return protocol.Envelope{}, errWorkerUnavailable
	}
	if len(worker.calls) >= 32 {
		hub.mu.Unlock()
		return protocol.Envelope{}, errors.New("worker has too many pending requests")
	}
	worker.calls[id] = response
	worker.send(kind, id, nodeID, payload)
	hub.mu.Unlock()
	defer func() {
		hub.mu.Lock()
		delete(worker.calls, id)
		hub.mu.Unlock()
	}()

	select {
	case <-ctx.Done():
		return protocol.Envelope{}, ctx.Err()
	case <-worker.done:
		return protocol.Envelope{}, errWorkerUnavailable
	case envelope := <-response:
		if envelope.Type != want {
			return protocol.Envelope{}, errors.New("worker replied with an unexpected message type")
		}
		return envelope, nil
	}
}

func (hub *Hub) serveSync(w http.ResponseWriter, r *http.Request) {
	var input protocol.SyncRequest
	if err := readJSON(w, r, &input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	snapshot, nodeID, ok := hub.snapshotFor(w, r, input.RepoPath, input.IncludeOverlay, input.Selector, false)
	if !ok {
		return
	}
	input.RepoPath, input.Snapshot = "", snapshot
	hub.acceptPayload(w, protocol.SyncRepoJob, input.Selector, false, nodeID, input)
}

func (hub *Hub) servePipeline(w http.ResponseWriter, r *http.Request) {
	var input protocol.PipelineRequest
	if err := readJSON(w, r, &input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(input.Steps) == 0 || len(input.Steps) > 64 {
		writeError(w, http.StatusBadRequest, "pipeline requires between 1 and 64 steps")
		return
	}
	for i, step := range input.Steps {
		if strings.TrimSpace(step.Command) == "" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("pipeline step %d requires an executable", i+1))
			return
		}
	}
	var nodeID string
	input.Snapshot = nil
	if strings.TrimSpace(input.RepoPath) != "" {
		snapshot, selected, ok := hub.snapshotFor(w, r, input.RepoPath, input.IncludeOverlay, input.Selector, input.GUIExclusive)
		if !ok {
			return
		}
		input.RepoPath, input.Snapshot, nodeID = "", snapshot, selected
	}
	hub.acceptPayload(w, protocol.Pipeline, input.Selector, input.GUIExclusive, nodeID, input)
}

func (hub *Hub) serveCodex(w http.ResponseWriter, r *http.Request) {
	var input protocol.RemoteCodexRequest
	if err := readJSON(w, r, &input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(input.Prompt) == "" || input.TimeoutSec < 0 || input.TimeoutSec > 86400 {
		writeError(w, http.StatusBadRequest, "Codex requires a prompt and a timeout between 0 and 86400 seconds")
		return
	}
	if _, err := input.SandboxMode(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	snapshot, nodeID, ok := hub.snapshotFor(w, r, input.RepoPath, false, input.Selector, false)
	if !ok {
		return
	}
	input.RepoPath, input.Snapshot = "", snapshot
	hub.acceptPayload(w, protocol.RemoteCodex, input.Selector, false, nodeID, input)
}

func (hub *Hub) acceptPayload(w http.ResponseWriter, kind string, selector protocol.ScheduleSelector, gui bool, nodeID string, input any) {
	payload, err := json.Marshal(input)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.acceptJob(w, protocol.JobRequest{Kind: kind, Selector: selector, GUIExclusive: gui, Payload: payload}, nodeID)
}

func (hub *Hub) selectJobNode(selector protocol.ScheduleSelector, gui bool) (protocol.NodeInfo, error) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.closed || hub.globalPaused {
		return protocol.NodeInfo{}, errPaused
	}
	nodes := hub.nodeList()
	return selectNode(nodes, selector, gui || requiresGUI(nodes, selector))
}

func (hub *Hub) snapshotFor(w http.ResponseWriter, r *http.Request, path string, overlay bool, selector protocol.ScheduleSelector, gui bool) (*protocol.SyncPayload, string, bool) {
	if strings.TrimSpace(path) == "" {
		writeError(w, http.StatusBadRequest, "repo_path is required")
		return nil, "", false
	}
	node, err := hub.selectJobNode(selector, gui)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return nil, "", false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	snapshot, err := gitsync.PrepareSnapshotContext(ctx, path, overlay)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return nil, "", false
	}
	probeCtx, stopProbe := context.WithTimeout(ctx, 15*time.Second)
	envelope, err := hub.callWorker(probeCtx, node.NodeID, protocol.SyncRepo, protocol.SyncResult,
		protocol.SyncProbe{RepoID: snapshot.RepoID, HEAD: snapshot.HEAD})
	stopProbe()
	if err != nil {
		writeRPCError(w, err)
		return nil, "", false
	}
	var response protocol.SyncResponse
	if json.Unmarshal(envelope.Payload, &response) != nil || response.RepoID != snapshot.RepoID || response.HEAD != snapshot.HEAD {
		writeError(w, http.StatusBadGateway, "worker returned an invalid Git probe response")
		return nil, "", false
	}
	if response.Error != "" {
		writeError(w, http.StatusBadGateway, response.Error)
		return nil, "", false
	}
	if !response.HasHEAD {
		if err := gitsync.AddBundle(ctx, path, snapshot); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return nil, "", false
		}
	}
	estimate := len(snapshot.Bundle) + len(snapshot.DiffPatch)*4/3
	for _, file := range snapshot.Untracked {
		estimate += len(file.Data)*4/3 + len(file.Path) + 32
	}
	if estimate > ws.MaxMessageSize {
		writeError(w, http.StatusRequestEntityTooLarge, "snapshot exceeds the 64 MiB worker transport limit")
		return nil, "", false
	}
	return snapshot, node.NodeID, true
}

func (hub *Hub) serveArtifact(w http.ResponseWriter, r *http.Request) {
	input := protocol.ReadArtifactRequest{
		ArtifactID: r.PathValue("artifactID"), OffsetLine: 1, LimitLines: 80, Grep: r.URL.Query().Get("grep"),
	}
	if !logclean.ValidArtifactID(input.ArtifactID) || len(input.Grep) > 4096 {
		writeError(w, http.StatusBadRequest, "invalid artifact ID or grep pattern")
		return
	}
	for _, param := range []struct {
		key   string
		value *int
	}{{"offset", &input.OffsetLine}, {"limit", &input.LimitLines}} {
		if raw := r.URL.Query().Get(param.key); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 {
				writeError(w, http.StatusBadRequest, param.key+" must be a positive integer")
				return
			}
			*param.value = n
		}
	}
	input.LimitLines = min(input.LimitLines, logclean.MaxSliceLines)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	envelope, err := hub.callWorker(ctx, r.PathValue("nodeID"), protocol.ReadArtifact, protocol.ArtifactResult, input)
	if err != nil {
		writeRPCError(w, err)
		return
	}
	var result protocol.ReadArtifactResponse
	if json.Unmarshal(envelope.Payload, &result) != nil || result.ArtifactID != input.ArtifactID {
		writeError(w, http.StatusBadGateway, "worker returned an invalid artifact response")
		return
	}
	if result.NotFound {
		writeError(w, http.StatusNotFound, "artifact not found")
		return
	}
	if result.Error != "" {
		writeError(w, http.StatusBadGateway, result.Error)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func writeRPCError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	if errors.Is(err, context.DeadlineExceeded) {
		status = http.StatusGatewayTimeout
	}
	if errors.Is(err, errWorkerUnavailable) {
		status = http.StatusServiceUnavailable
	}
	writeError(w, status, err.Error())
}
