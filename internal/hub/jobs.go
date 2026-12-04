package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"banyan/internal/gitsync"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
	"banyan/internal/ws"
)

var errWorkerUnavailable = errors.New("worker is offline or disconnected")

const (
	maxJobLogBytes   = 64 << 10
	maxJobLogChunks  = 256
	maxClosedJobLogs = 64
)

// A subscription receives best-effort logs and coalesced status notifications.
// terminal is published before logs is closed and read after it is drained.
type jobLogSubscriber struct {
	logs     chan protocol.JobLogPayload
	status   chan struct{}
	terminal *protocol.JobRecord
}

// The Hub mutex protects each stream's buffer and subscriptions.
type jobLogStream struct {
	chunks      []protocol.JobLogPayload
	start       int
	count       int
	bytes       int
	subscribers map[*jobLogSubscriber]struct{}
	closed      bool
}

func (hub *Hub) jobLogLocked(id string) *jobLogStream {
	stream := hub.logStreams[id]
	if stream == nil {
		stream = &jobLogStream{subscribers: make(map[*jobLogSubscriber]struct{})}
		hub.logStreams[id] = stream
	}
	return stream
}

func (stream *jobLogStream) append(chunk protocol.JobLogPayload) {
	if stream.chunks == nil {
		stream.chunks = make([]protocol.JobLogPayload, maxJobLogChunks)
	}
	for stream.count == len(stream.chunks) || stream.bytes+len(chunk.Chunk) > maxJobLogBytes {
		stream.bytes -= len(stream.chunks[stream.start].Chunk)
		stream.chunks[stream.start] = protocol.JobLogPayload{}
		stream.start = (stream.start + 1) % len(stream.chunks)
		stream.count--
	}
	stream.chunks[(stream.start+stream.count)%len(stream.chunks)] = chunk
	stream.count++
	stream.bytes += len(chunk.Chunk)
	for subscriber := range stream.subscribers {
		select {
		case subscriber.logs <- chunk:
		default:
		}
	}
}

func (stream *jobLogStream) replay() []protocol.JobLogPayload {
	chunks := make([]protocol.JobLogPayload, stream.count)
	for i := range chunks {
		chunks[i] = stream.chunks[(stream.start+i)%len(stream.chunks)]
	}
	return chunks
}

func (hub *Hub) jobChangedLocked(job protocol.JobRecord) {
	hub.notifyJobLocked(job.JobID)
	if job.Terminal() {
		job = publicJob(job)
		hub.closeJobLogLocked(job.JobID, &job)
	} else if stream := hub.logStreams[job.JobID]; stream != nil {
		for subscriber := range stream.subscribers {
			select {
			case subscriber.status <- struct{}{}:
			default:
			}
		}
	}
}

func (hub *Hub) closeJobLogLocked(id string, final *protocol.JobRecord) {
	stream := hub.logStreams[id]
	if stream == nil || stream.closed {
		return
	}
	stream.closed = true
	for subscriber := range stream.subscribers {
		subscriber.terminal = final
		close(subscriber.logs)
	}
	stream.subscribers = nil
	hub.closedLogs = append(hub.closedLogs, id)
	if len(hub.closedLogs) > maxClosedJobLogs {
		delete(hub.logStreams, hub.closedLogs[0])
		hub.closedLogs = hub.closedLogs[1:]
	}
}

func (hub *Hub) serveJobStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	hub.mu.Lock()
	job, ok := hub.store.Get(id)
	if !ok {
		hub.mu.Unlock()
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	var subscriber *jobLogSubscriber
	stream := hub.logStreams[id]
	if !job.Terminal() && !hub.closed {
		stream = hub.jobLogLocked(id)
		subscriber = &jobLogSubscriber{logs: make(chan protocol.JobLogPayload, 64), status: make(chan struct{}, 1)}
		stream.subscribers[subscriber] = struct{}{}
	}
	var buffered []protocol.JobLogPayload
	if stream != nil {
		buffered = stream.replay()
	}
	hub.mu.Unlock()
	if subscriber != nil {
		defer func() {
			hub.mu.Lock()
			delete(stream.subscribers, subscriber)
			hub.mu.Unlock()
		}()
	}

	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	write := func(frame string) error {
		// Idle streams have no deadline. Bound individual writes to slow clients.
		_ = controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
		defer controller.SetWriteDeadline(time.Time{})
		if _, err := fmt.Fprint(w, frame); err != nil {
			return err
		}
		return controller.Flush()
	}
	event := func(kind string, payload any) error {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		return write("event: " + kind + "\ndata: " + string(data) + "\n\n")
	}
	if event("status", publicJob(job)) != nil {
		return
	}
	for _, chunk := range buffered {
		if event("log", chunk) != nil {
			return
		}
	}
	if subscriber == nil {
		_ = event("done", publicJob(job))
		return
	}

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case chunk, ok := <-subscriber.logs:
			if !ok {
				if subscriber.terminal != nil {
					job = *subscriber.terminal
				} else if current, exists := hub.store.Get(id); exists {
					job = current
				}
				_ = event("done", publicJob(job))
				return
			}
			if event("log", chunk) != nil {
				return
			}
		case <-subscriber.status:
			if current, ok := hub.store.Get(id); ok && !current.Terminal() && current.Status != job.Status {
				job = current
				if event("status", publicJob(job)) != nil {
					return
				}
			}
		case <-keepalive.C:
			if write(": keepalive\n\n") != nil {
				return
			}
		}
	}
}

func (hub *Hub) serveJobWait(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid job wait query")
		return
	}
	timeout := 30
	if query.Has("timeout_sec") {
		n, err := strconv.Atoi(query.Get("timeout_sec"))
		if err != nil || n < 1 || n > 120 {
			writeError(w, http.StatusBadRequest, "timeout_sec must be an integer between 1 and 120")
			return
		}
		timeout = n
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(timeout)*time.Second)
	defer cancel()
	job, ok, _ := hub.waitJob(ctx, r.PathValue("id"))
	switch {
	case r.Context().Err() != nil:
		return
	case !ok:
		writeError(w, http.StatusNotFound, "job not found")
	case job.Terminal():
		writeJSON(w, http.StatusOK, publicJob(job))
	default:
		writeJSON(w, http.StatusAccepted, publicJob(job))
	}
}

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
	session, ok := readJobSession(w, r, nil, "")
	if !ok {
		return
	}
	session.setHints(input.RepoPath, workspaceName(input.RepoPath))
	snapshot, nodeID, ok := hub.snapshotFor(w, r, input.RepoPath, input.IncludeOverlay, input.Selector, false)
	if !ok {
		return
	}
	input.RepoPath, input.Snapshot = "", snapshot
	hub.acceptPayload(w, protocol.SyncRepoJob, input.Selector, false, nodeID, input, session)
}

func (hub *Hub) servePipeline(w http.ResponseWriter, r *http.Request) {
	var input protocol.PipelineRequest
	if err := readJSONLimit(w, r, &input, maxJobPayloadBytes); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	session, ok := readJobSession(w, r, nil, "")
	if !ok {
		return
	}
	if len(input.Steps) == 0 || len(input.Steps) > 64 {
		writeError(w, http.StatusBadRequest, "pipeline requires between 1 and 64 steps")
		return
	}
	if input.TimeoutSec < 0 || input.TimeoutSec > 86400 {
		writeError(w, http.StatusBadRequest, "pipeline timeout_sec must be between 0 and 86400")
		return
	}
	var titleHint string
	workspaceHint := strings.TrimSpace(input.RepoPath)
	for i, step := range input.Steps {
		if strings.TrimSpace(step.Command) == "" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("pipeline step %d requires an executable", i+1))
			return
		}
		if step.TimeoutSec < 0 || step.TimeoutSec > 86400 {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("pipeline step %d timeout_sec must be between 0 and 86400", i+1))
			return
		}
		if err := protocol.ValidateCommandOptions(step.Shell, step.Args, step.Stdin); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("pipeline step %d: %s", i+1, err))
			return
		}
		if titleHint == "" {
			titleHint = protocol.CleanSessionText(step.Name, 120)
		}
		if workspaceHint == "" {
			workspaceHint = strings.TrimSpace(step.Dir)
		}
	}
	if titleHint == "" {
		titleHint = workspaceName(input.RepoPath)
	}
	session.setHints(workspaceHint, titleHint)
	var nodeID string
	input.Snapshot = nil
	if strings.TrimSpace(input.RepoPath) != "" {
		snapshot, selected, ok := hub.snapshotFor(w, r, input.RepoPath, input.IncludeOverlay, input.Selector, input.GUIExclusive)
		if !ok {
			return
		}
		input.RepoPath, input.Snapshot, nodeID = "", snapshot, selected
	}
	hub.acceptPayload(w, protocol.Pipeline, input.Selector, input.GUIExclusive, nodeID, input, session)
}

func (hub *Hub) serveCodex(w http.ResponseWriter, r *http.Request) {
	var input protocol.RemoteCodexRequest
	if err := readJSON(w, r, &input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	session, ok := readJobSession(w, r, nil, "")
	if !ok {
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
	titleHint := strings.TrimSpace(input.Prompt)
	if lineEnd := strings.IndexAny(titleHint, "\r\n"); lineEnd >= 0 {
		titleHint = titleHint[:lineEnd]
	}
	session.setHints(input.RepoPath, titleHint)
	snapshot, nodeID, ok := hub.snapshotFor(w, r, input.RepoPath, false, input.Selector, false)
	if !ok {
		return
	}
	input.RepoPath, input.Snapshot = "", snapshot
	hub.acceptPayload(w, protocol.RemoteCodex, input.Selector, false, nodeID, input, session)
}

func (hub *Hub) acceptPayload(w http.ResponseWriter, kind string, selector protocol.ScheduleSelector, gui bool, nodeID string, input any, session sessionInput) {
	payload, err := json.Marshal(input)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hub.acceptJob(w, protocol.JobRequest{Kind: kind, Selector: selector, GUIExclusive: gui, Payload: payload}, nodeID, session)
}

func (hub *Hub) selectJobNode(selector protocol.ScheduleSelector, gui bool) (protocol.NodeInfo, error) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.closed || hub.globalPaused {
		return protocol.NodeInfo{}, errPaused
	}
	nodes := hub.schedulingNodes()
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
		if err := gitsync.AddIncrementalBundle(ctx, path, snapshot, response.KnownCommits); err != nil {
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
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid artifact query")
		return
	}
	input := protocol.ReadArtifactRequest{
		ArtifactID: r.PathValue("artifactID"), OffsetLine: 1, LimitLines: 80, Grep: query.Get("grep"),
	}
	if !logclean.ValidArtifactID(input.ArtifactID) || len(input.Grep) > 4096 {
		writeError(w, http.StatusBadRequest, "invalid artifact ID or grep pattern")
		return
	}
	if query.Has("tail") {
		input.Tail, err = strconv.ParseBool(query.Get("tail"))
		if err != nil {
			writeError(w, http.StatusBadRequest, "tail must be a boolean")
			return
		}
		if input.Tail && query.Has("offset") {
			writeError(w, http.StatusBadRequest, "offset and tail cannot be combined")
			return
		}
	}
	for _, param := range []struct {
		key   string
		value *int
	}{{"offset", &input.OffsetLine}, {"limit", &input.LimitLines}} {
		if raw := query.Get(param.key); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 {
				writeError(w, http.StatusBadRequest, param.key+" must be a positive integer")
				return
			}
			*param.value = n
		}
	}
	input.LimitLines = min(input.LimitLines, logclean.MaxSliceLines)
	if result, ok := hub.readArtifact(w, r, input, 15*time.Second); ok {
		writeJSON(w, http.StatusOK, result)
	}
}

func (hub *Hub) serveArtifactRaw(w http.ResponseWriter, r *http.Request) {
	input := protocol.ReadArtifactRequest{ArtifactID: r.PathValue("artifactID"), Kind: "image"}
	if !logclean.ValidArtifactID(input.ArtifactID) {
		writeError(w, http.StatusBadRequest, "invalid artifact ID")
		return
	}
	result, ok := hub.readArtifact(w, r, input, 30*time.Second)
	if !ok {
		return
	}
	if result.Lines != nil || result.SizeBytes < 0 || result.SizeBytes > logclean.MaxRawArtifactBytes ||
		len(result.Data) != base64.StdEncoding.EncodedLen(result.SizeBytes) {
		writeError(w, http.StatusBadGateway, "worker returned invalid raw artifact data")
		return
	}
	data, err := base64.StdEncoding.Strict().DecodeString(result.Data)
	if err != nil || len(data) != result.SizeBytes {
		writeError(w, http.StatusBadGateway, "worker returned invalid raw artifact data")
		return
	}
	w.Header().Set("Content-Type", logclean.RawArtifactMIME(result.MIMEType))
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (hub *Hub) readArtifact(w http.ResponseWriter, r *http.Request, input protocol.ReadArtifactRequest, timeout time.Duration) (protocol.ReadArtifactResponse, bool) {
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	nodeID := r.PathValue("nodeID")
	envelope, err := hub.callWorker(ctx, nodeID, protocol.ReadArtifact, protocol.ArtifactResult, input)
	if err != nil {
		writeRPCError(w, err)
		return protocol.ReadArtifactResponse{}, false
	}
	var result protocol.ReadArtifactResponse
	if json.Unmarshal(envelope.Payload, &result) != nil || result.ArtifactID != input.ArtifactID {
		writeError(w, http.StatusBadGateway, "worker returned an invalid artifact response")
		return protocol.ReadArtifactResponse{}, false
	}
	if result.NotFound {
		if input.Kind == "" {
			if job, ok := hub.store.Get(input.ArtifactID); ok && job.NodeID == nodeID && protocol.HasJobLog(job.Request.Kind) {
				switch job.Status {
				case protocol.Dispatched, protocol.Running, protocol.Cancelling:
					return protocol.ReadArtifactResponse{ArtifactID: input.ArtifactID, Lines: []string{}}, true
				}
			}
		}
		writeError(w, http.StatusNotFound, "artifact not found")
		return protocol.ReadArtifactResponse{}, false
	}
	if result.Error != "" {
		writeError(w, http.StatusBadGateway, result.Error)
		return protocol.ReadArtifactResponse{}, false
	}
	return result, true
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
