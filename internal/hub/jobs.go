package hub

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"banyan/internal/gitsync"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
	"banyan/internal/transport"
)

var (
	errWorkerUnavailable = errors.New("worker is offline or disconnected")
	agentNamePattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

const headerParentJobID = "X-Banyan-Parent-Job-Id"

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

type jobTelemetry struct {
	progressAt         time.Time
	progress           uint64
	running, portReady bool
	lastOutputAt       time.Time
	outputBytes        uint64
}

func (hub *Hub) withJobTelemetryLocked(job protocol.JobRecord) protocol.JobRecord {
	if live, ok := hub.jobTelemetry[job.JobID]; ok {
		job.LastOutputAt, job.OutputBytes = live.lastOutputAt, live.outputBytes
	}
	return job
}

func (hub *Hub) jobWithTelemetry(id string) (protocol.JobRecord, bool) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	job, ok := hub.store.Get(id)
	return hub.withJobTelemetryLocked(job), ok
}

func prepareTerminalJob(job protocol.JobRecord, now time.Time, live jobTelemetry) protocol.JobRecord {
	job.NormalizeOutcome()
	job.UpdatedAt = now
	job.Request.Stdin = ""
	if job.Request.Kind != protocol.Command {
		job.Request.Payload = nil
	}
	if !live.lastOutputAt.IsZero() || live.outputBytes != 0 {
		job.LastOutputAt, job.OutputBytes = live.lastOutputAt, live.outputBytes
	}
	return job
}

func (hub *Hub) finishTerminalJobLocked(job protocol.JobRecord) {
	hub.observeCostLocked(job)
	if job.Sync != nil && job.Status == protocol.Succeeded {
		hub.rememberHEADLocked(job.NodeID, job.Sync.RepoID, job.Sync.HEAD)
	}
	if hub.watchdog != nil {
		if retry, ok := hub.watchdog.retries[job.JobID]; ok {
			retry.terminalAt = job.UpdatedAt
			hub.watchdog.retries[job.JobID] = retry
		}
	}
	delete(hub.jobTelemetry, job.JobID)
	if hub.untrackInflight(job) {
		if node, ok := hub.nodes[job.NodeID]; ok && node.Metrics.ActiveJobs > 0 {
			node.Metrics.ActiveJobs--
			hub.nodes[job.NodeID] = node
		}
	}
	hub.onJobTerminalLocked(job)
	hub.jobChangedLocked(job)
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
	for stream.count > 0 && (stream.count == len(stream.chunks) || stream.bytes+len(chunk.Chunk) > maxJobLogBytes) {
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

func (hub *Hub) liveLogTail(jobID string, maxLines, maxBytes int) string {
	if maxLines <= 0 || maxBytes <= 0 {
		return ""
	}
	hub.mu.Lock()
	var chunks []protocol.JobLogPayload
	if stream := hub.logStreams[jobID]; stream != nil {
		chunks = stream.replay()
	}
	hub.mu.Unlock()

	var log strings.Builder
	for _, chunk := range chunks {
		log.WriteString(chunk.Chunk)
	}
	tail := strings.TrimRight(strings.ToValidUTF8(log.String(), "\uFFFD"), "\r\n")
	start := len(tail)
	for range maxLines {
		start = strings.LastIndexByte(tail[:start], '\n')
		if start == -1 {
			break
		}
	}
	start = max(start+1, len(tail)-maxBytes)
	for start < len(tail) && !utf8.RuneStart(tail[start]) {
		start++
	}
	return strings.Clone(tail[start:])
}

func (hub *Hub) jobChangedLocked(job protocol.JobRecord) {
	hub.publishEventLocked(protocol.ClusterEvent{
		Type: "job.updated", JobID: job.JobID, NodeID: job.NodeID, SessionID: jobSessionID(job),
		Status: job.Status, Summary: logclean.Redact(job.Summary),
	})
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

func (hub *Hub) subscribeJobLog(id string) (protocol.JobRecord, bool, []protocol.JobLogPayload, *jobLogSubscriber) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	job, ok := hub.store.Get(id)
	if !ok {
		return job, false, nil, nil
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
	return hub.withJobTelemetryLocked(job), true, buffered, subscriber
}

func (hub *Hub) unsubscribeJobLog(id string, subscriber *jobLogSubscriber) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if stream := hub.logStreams[id]; stream != nil {
		delete(stream.subscribers, subscriber)
	}
}

func (hub *Hub) serveJobStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	job, ok, buffered, subscriber := hub.subscribeJobLog(id)
	if !ok {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	if subscriber != nil {
		defer hub.unsubscribeJobLog(id, subscriber)
	}

	write := newEventStream(w)
	event := write.event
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

	keepalive := time.NewTicker(eventKeepalive)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case chunk, ok := <-subscriber.logs:
			if !ok {
				if subscriber.terminal != nil {
					job = *subscriber.terminal
				} else if current, exists := hub.jobWithTelemetry(id); exists {
					job = current
				}
				_ = event("done", publicJob(job))
				return
			}
			if event("log", chunk) != nil {
				return
			}
		case <-subscriber.status:
			if current, ok := hub.jobWithTelemetry(id); ok && !current.Terminal() && current.Status != job.Status {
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
	pattern := query.Get("wait_for_log")
	if len(pattern) > 4096 {
		writeError(w, http.StatusBadRequest, "wait_for_log must be at most 4096 bytes")
		return
	}
	var port int
	if query.Has("wait_for_port") {
		port, err = strconv.Atoi(query.Get("wait_for_port"))
		if err != nil || port < 1 || port > 65535 {
			writeError(w, http.StatusBadRequest, "wait_for_port must be an integer between 1 and 65535")
			return
		}
		if query.Has("wait_for_log") {
			writeError(w, http.StatusBadRequest, "wait_for_log and wait_for_port cannot be combined")
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(timeout)*time.Second)
	defer cancel()
	id := r.PathValue("id")
	var job protocol.JobRecord
	var ok, workerEnded bool
	switch {
	case pattern != "":
		job, ok = hub.waitForJobLog(ctx, id, pattern)
	case port != 0:
		job, ok, workerEnded, err = hub.waitForJobPort(ctx, id, port, timeout)
	default:
		job, ok, _ = hub.waitJob(ctx, id)
	}
	if job.Ready == nil && (pattern != "" || port != 0) {
		job.Ready = new(false)
	}
	switch {
	case r.Context().Err() != nil:
		return
	case !ok:
		writeError(w, http.StatusNotFound, "job not found")
	case err != nil:
		writeError(w, http.StatusBadGateway, err.Error())
	case job.Ready != nil && *job.Ready:
		job.LiveTail = hub.liveLogTail(id, 20, 2048)
		writeJSON(w, http.StatusOK, publicJob(job))
	case job.Terminal() || workerEnded:
		writeJSON(w, http.StatusOK, publicJob(job))
	default:
		job.LiveTail = hub.liveLogTail(id, 20, 2048)
		writeJSON(w, http.StatusAccepted, publicJob(job))
	}
}

func (hub *Hub) waitForJobLog(ctx context.Context, id, pattern string) (protocol.JobRecord, bool) {
	re, err := regexp.Compile(pattern)
	matches := func(line string) bool {
		if err == nil {
			return re.MatchString(line)
		}
		return strings.Contains(line, pattern)
	}
	job, ok, buffered, subscriber := hub.subscribeJobLog(id)
	if !ok {
		return job, false
	}
	if subscriber != nil {
		defer hub.unsubscribeJobLog(id, subscriber)
	}

	fragments := make(map[string]*strings.Builder)
	appendFragment := func(stream, text string) {
		frag := fragments[stream]
		if frag == nil {
			frag = &strings.Builder{}
			fragments[stream] = frag
		}
		remaining := maxJobLogBytes - frag.Len()
		if remaining <= 0 {
			return
		}
		if len(text) > remaining {
			text = text[:remaining]
		}
		frag.WriteString(text)
	}
	var lastSeq uint64
	scan := func(chunk protocol.JobLogPayload) (string, bool) {
		if lastSeq != 0 && chunk.Seq != 0 && chunk.Seq != lastSeq+1 {
			clear(fragments)
		}
		lastSeq = chunk.Seq
		for text := chunk.Chunk; text != ""; {
			head, rest, complete := strings.Cut(text, "\n")
			if !complete {
				appendFragment(chunk.Stream, head)
				break
			}
			line := head
			if frag := fragments[chunk.Stream]; frag != nil && frag.Len() > 0 {
				appendFragment(chunk.Stream, head)
				line = frag.String()
				frag.Reset()
			}
			line = strings.TrimSuffix(line, "\r")
			if matches(line) {
				return line, true
			}
			text = rest
		}
		return "", false
	}
	for _, chunk := range buffered {
		if line, matched := scan(chunk); matched {
			job.Ready, job.MatchedLine = new(true), line
			return job, true
		}
	}
	if subscriber != nil {
	reading:
		for {
			select {
			case chunk, open := <-subscriber.logs:
				if !open {
					if subscriber.terminal != nil {
						job = *subscriber.terminal
					}
					break reading
				}
				if line, matched := scan(chunk); matched {
					job, ok = hub.jobWithTelemetry(id)
					job.Ready, job.MatchedLine = new(true), line
					return job, ok
				}
			case <-subscriber.status:
				job, ok = hub.jobWithTelemetry(id)
				if !ok {
					return job, false
				}
			case <-ctx.Done():
				job, ok = hub.jobWithTelemetry(id)
				break reading
			}
		}
	}
	if job.Terminal() {
		for _, stream := range slices.Sorted(maps.Keys(fragments)) {
			frag := fragments[stream]
			if frag == nil || frag.Len() == 0 {
				continue
			}
			if line := strings.TrimSuffix(frag.String(), "\r"); matches(line) {
				job.Ready, job.MatchedLine = new(true), line
				break
			}
		}
	}
	return job, ok
}

func (hub *Hub) waitForJobPort(ctx context.Context, id string, port, timeout int) (job protocol.JobRecord, ok, workerEnded bool, err error) {
	job, ok = hub.jobWithTelemetry(id)
	if !ok || job.Terminal() {
		return job, ok, false, nil
	}

	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type observedJob struct {
		job protocol.JobRecord
		ok  bool
	}
	finished := make(chan observedJob, 1)
	go func() {
		job, ok, _ := hub.waitJob(probeCtx, id)
		finished <- observedJob{job, ok}
	}()

	type probeResult struct {
		response protocol.ProbeReadyResponse
		err      error
	}
	probed := make(chan probeResult, 1)
	go func(nodeID string) {
		request := protocol.ProbeReadyRequest{JobID: id, Port: port, TimeoutSec: timeout}
		envelope, err := hub.callWorker(probeCtx, nodeID, protocol.ProbeReady, protocol.ProbeReadyResult, request)
		var response protocol.ProbeReadyResponse
		if err == nil {
			err = json.Unmarshal(envelope.Payload, &response)
		}
		probed <- probeResult{response, err}
	}(job.NodeID)

	select {
	case result := <-finished:
		return result.job, result.ok, false, nil
	case probe := <-probed:
		job, ok = hub.jobWithTelemetry(id)
		if !ok || job.Terminal() || ctx.Err() != nil {
			return job, ok, false, nil
		}
		switch {
		case probe.err != nil:
			return job, ok, false, probe.err
		case probe.response.JobID != id:
			return job, ok, false, errors.New("worker replied with an unexpected job_id")
		case probe.response.Error != "":
			return job, ok, false, errors.New(probe.response.Error)
		case probe.response.Ready:
			job.Ready, job.ReadyPort = new(true), port
			return job, ok, false, nil
		case probe.response.JobEnded:
			grace, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			select {
			case result := <-finished:
				return result.job, result.ok, true, nil
			case <-grace.Done():
				// The Worker confirmed exit. The latest Hub record may still
				// be nonterminal when the grace period expires.
				job, ok = hub.jobWithTelemetry(id)
				return job, ok, true, nil
			}
		default:
			result := <-finished
			return result.job, result.ok, false, nil
		}
	}
}

func (hub *Hub) callWorker(ctx context.Context, nodeID string, kind, want protocol.MessageType, payload any) (protocol.Envelope, error) {
	envelope, _, err := hub.callWorkerPeer(ctx, nodeID, kind, want, payload)
	return envelope, err
}

// callWorkerPeer also identifies the registration that produced the reply.
func (hub *Hub) callWorkerPeer(ctx context.Context, nodeID string, kind, want protocol.MessageType, payload any) (protocol.Envelope, *peer, error) {
	id := requestID()
	reply, worker, err := hub.callOnce(ctx, nodeID, kind, want, payload, id, nil)
	if worker == nil || !errors.Is(err, errWorkerUnavailable) || (kind != protocol.FetchFiles && kind != protocol.ReadArtifact) {
		return reply, worker, err
	}
	// Retry only read-only requests and only on a new registration of the
	// same credential. Stable request IDs allow identical bodies to resume.
	wait := time.NewTimer(5 * time.Second)
	defer wait.Stop()
	for {
		hub.mu.Lock()
		if hub.closed || !hub.tokens.accepts(worker.credential) || !slices.Contains(hub.nodes[nodeID].Features, protocol.Resume) {
			hub.mu.Unlock()
			return protocol.Envelope{}, nil, errWorkerUnavailable
		}
		if next := hub.workers[nodeID]; next != nil && next != worker {
			hub.mu.Unlock()
			return hub.callOnce(ctx, nodeID, kind, want, payload, id, &worker.credential)
		}
		if hub.registered == nil {
			hub.registered = make(chan struct{})
		}
		wake := hub.registered
		hub.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return protocol.Envelope{}, nil, ctx.Err()
		case <-hub.closedCh:
			return protocol.Envelope{}, nil, errWorkerUnavailable
		case <-wait.C:
			return protocol.Envelope{}, nil, errWorkerUnavailable
		}
	}
}

func (hub *Hub) callOnce(ctx context.Context, nodeID string, kind, want protocol.MessageType, payload any, id string, expected *workerCredential) (protocol.Envelope, *peer, error) {
	response := make(chan protocol.Envelope, 1)
	hub.mu.Lock()
	worker := hub.workers[nodeID]
	if worker == nil || hub.closed || expected != nil && worker.credential != *expected {
		hub.mu.Unlock()
		return protocol.Envelope{}, nil, errWorkerUnavailable
	}
	if len(worker.calls) >= 32 {
		hub.mu.Unlock()
		return protocol.Envelope{}, nil, errors.New("worker has too many pending requests")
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
		return protocol.Envelope{}, nil, ctx.Err()
	case <-worker.done:
		return protocol.Envelope{}, worker, errWorkerUnavailable
	case envelope := <-response:
		if envelope.Type != want {
			return protocol.Envelope{}, nil, errors.New("worker replied with an unexpected message type")
		}
		return envelope, worker, nil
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
	snapshot, nodeID, ok := hub.snapshotFor(w, r, input.RepoPath, input.IncludeOverlay, input.Selector, false, protocol.SyncRepoJob)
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
		snapshot, selected, ok := hub.snapshotFor(w, r, input.RepoPath, input.IncludeOverlay, input.Selector, input.GUIExclusive, protocol.Pipeline)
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
	snapshot, nodeID, ok := hub.snapshotFor(w, r, input.RepoPath, false, input.Selector, false, protocol.RemoteCodex)
	if !ok {
		return
	}
	input.RepoPath, input.Snapshot = "", snapshot
	hub.acceptPayload(w, protocol.RemoteCodex, input.Selector, false, nodeID, input, session)
}

func (hub *Hub) serveAgent(w http.ResponseWriter, r *http.Request) {
	var input struct {
		protocol.RemoteAgentRequest
		ParentJobID  string          `json:"parent_job_id"`
		ThreadRef    string          `json:"thread_ref"`
		SessionID    json.RawMessage `json:"session_id"`
		SessionTitle string          `json:"session_title"`
	}
	if err := readJSON(w, r, &input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	session, ok := readJobSession(w, r, input.SessionID, input.SessionTitle)
	if !ok {
		return
	}
	if err := validateAgentJob(input.RemoteAgentRequest); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if input.ParentJobID != "" && !protocol.ValidJobID(input.ParentJobID) {
		writeError(w, http.StatusBadRequest, "invalid parent_job_id")
		return
	}
	for _, id := range r.Header.Values(headerParentJobID) {
		if id != "" && !protocol.ValidJobID(id) {
			writeError(w, http.StatusBadRequest, "invalid parent_job_id")
			return
		}
	}
	parentID := cmp.Or(r.Header.Get(headerParentJobID), input.ParentJobID)
	if input.ContinueJobID != "" {
		if !protocol.ValidJobID(input.ContinueJobID) {
			writeError(w, http.StatusBadRequest, "invalid continue_job_id")
			return
		}
		prior, ok := hub.store.Get(input.ContinueJobID)
		if !ok {
			writeError(w, http.StatusNotFound, "continuation job not found")
			return
		}
		if prior.Sync != nil {
			input.BaseBranch = cmp.Or(input.BaseBranch, prior.Sync.Branch)
		}
		if input.BaseBranch == "" {
			writeError(w, http.StatusConflict, "continuation job has no saved branch")
			return
		}
		input.Selector.TargetNode = cmp.Or(input.Selector.TargetNode, prior.NodeID)
		parentID = cmp.Or(parentID, prior.JobID)
	}
	input.Selector = agentSelector(input.Agent, input.Selector)
	titleHint := strings.TrimSpace(input.Prompt)
	if end := strings.IndexAny(titleHint, "\r\n"); end >= 0 {
		titleHint = titleHint[:end]
	}
	session.setHints(input.RepoPath, titleHint)
	snapshot, nodeID, ok := hub.snapshotFor(w, r, input.RepoPath, input.IncludeOverlay, input.Selector, false, protocol.RemoteAgent)
	if !ok {
		return
	}
	input.Snapshot = snapshot
	job, status, err := hub.dispatchAgentJob(input.RemoteAgentRequest, nodeID, parentID, input.ThreadRef, session, retrySpec{})
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, status, publicJob(job))
}

func validateAgentJob(input protocol.RemoteAgentRequest) error {
	if !agentNamePattern.MatchString(input.Agent) || strings.Contains(input.Agent, "..") {
		return errors.New("agent must be a valid identifier")
	}
	if strings.TrimSpace(input.Prompt) == "" || input.TimeoutSec < 0 || input.TimeoutSec > 86400 {
		return errors.New("remote agent requires a prompt and a timeout between 0 and 86400 seconds")
	}
	_, err := input.SandboxMode()
	return err
}

func agentSelector(agent string, selector protocol.ScheduleSelector) protocol.ScheduleSelector {
	capability := "agent:" + agent
	if !slices.Contains(selector.RequireCaps, capability) {
		selector.RequireCaps = append(slices.Clone(selector.RequireCaps), capability)
	}
	return selector
}

func (hub *Hub) dispatchAgentJob(input protocol.RemoteAgentRequest, nodeID, parentID, threadRef string, session sessionInput, retry retrySpec) (protocol.JobRecord, int, error) {
	retry.agent = new(input)
	input.RepoPath = ""
	payload, err := json.Marshal(input)
	if err != nil {
		return protocol.JobRecord{}, http.StatusInternalServerError, err
	}
	return hub.dispatchWithRetry(protocol.JobRequest{
		Kind: protocol.RemoteAgent, Selector: input.Selector, Payload: payload,
		ParentJobID: parentID, ThreadRef: threadRef,
	}, nodeID, session, retry)
}

func (hub *Hub) serveRefreshNode(w http.ResponseWriter, r *http.Request) {
	request := &protocol.RefreshNodeRequest{Deep: true}
	if err := readJSON(w, r, &request); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if request == nil {
		writeError(w, http.StatusBadRequest, "refresh requires a JSON object")
		return
	}
	nodeID := r.PathValue("id")
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	envelope, worker, err := hub.callWorkerPeer(ctx, nodeID, protocol.RefreshNode, protocol.RefreshNodeResult, request)
	if err != nil {
		writeRPCError(w, err)
		return
	}
	var response protocol.RefreshNodeResponse
	if json.Unmarshal(envelope.Payload, &response) != nil || response.NodeID != nodeID {
		writeError(w, http.StatusBadGateway, "worker returned an invalid refresh response")
		return
	}
	if response.Error != "" {
		writeError(w, http.StatusBadGateway, response.Error)
		return
	}
	hub.mu.Lock()
	if hub.closed || hub.workers[nodeID] != worker {
		hub.mu.Unlock()
		writeRPCError(w, errWorkerUnavailable)
		return
	}
	node := hub.nodes[nodeID]
	hub.applyNodeUpdateLocked(&node, protocol.NodeUpdatePayload{
		Capabilities: response.Capabilities, Agents: response.Agents, Env: response.Env, CapabilityRev: response.CapabilityRev,
	})
	hub.nodes[nodeID] = node
	node.Paused = node.Paused || hub.globalPaused
	hub.mu.Unlock()
	writeJSON(w, http.StatusOK, node)
}

func (hub *Hub) acceptPayload(w http.ResponseWriter, kind string, selector protocol.ScheduleSelector, gui bool, nodeID string, input any, session sessionInput) {
	payload, err := json.Marshal(input)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	request := protocol.JobRequest{Kind: kind, Selector: selector, GUIExclusive: gui, Payload: payload}
	if p, ok := input.(protocol.PipelineRequest); ok {
		request.WatchOptions = p.WatchOptions
	}
	hub.acceptJob(w, request, nodeID, session)
}

func (hub *Hub) selectJobNode(selector protocol.ScheduleSelector, gui bool) (protocol.NodeInfo, error) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.closed || hub.globalPaused {
		return protocol.NodeInfo{}, errPaused
	}
	nodes := hub.schedulingNodes()
	return selectNode(nodes, selector, gui)
}

func (hub *Hub) snapshotFor(w http.ResponseWriter, r *http.Request, path string, overlay bool, selector protocol.ScheduleSelector, gui bool, kind string) (*protocol.SyncPayload, string, bool) {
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
	node, err = hub.selectSnapshotNode(selector, gui, snapshot, kind)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return nil, "", false
	}
	snapshot, status, err := hub.snapshotForNode(ctx, path, snapshot, node.NodeID)
	if err != nil {
		writeError(w, status, err.Error())
		return nil, "", false
	}
	return snapshot, node.NodeID, true
}

// snapshotForNode shares the immutable base snapshot and attaches a node-specific bundle.
func (hub *Hub) snapshotForNode(ctx context.Context, path string, base *protocol.SyncPayload, nodeID string) (*protocol.SyncPayload, int, error) {
	snapshot := *base
	probeCtx, stopProbe := context.WithTimeout(ctx, 15*time.Second)
	envelope, err := hub.callWorker(probeCtx, nodeID, protocol.SyncRepo, protocol.SyncResult,
		protocol.SyncProbe{RepoID: snapshot.RepoID, HEAD: snapshot.HEAD})
	stopProbe()
	if err != nil {
		return nil, rpcErrorStatus(err), err
	}
	var response protocol.SyncResponse
	if json.Unmarshal(envelope.Payload, &response) != nil || response.RepoID != snapshot.RepoID || response.HEAD != snapshot.HEAD {
		return nil, http.StatusBadGateway, errors.New("worker returned an invalid Git probe response")
	}
	if response.Error != "" {
		return nil, http.StatusBadGateway, errors.New(response.Error)
	}
	if !response.HasHEAD {
		if err := gitsync.AddIncrementalBundle(ctx, path, &snapshot, response.KnownCommits); err != nil {
			return nil, http.StatusBadRequest, err
		}
	}
	hub.recordProbe(nodeID, snapshot.RepoID, snapshot.HEAD, response.HasHEAD, len(snapshot.Bundle))
	estimate := len(snapshot.Bundle) + len(snapshot.DiffPatch)*4/3
	for _, file := range snapshot.Untracked {
		estimate += len(file.Data)*4/3 + len(file.Path) + 32
	}
	if estimate > transport.MaxMessageSize {
		return nil, http.StatusRequestEntityTooLarge, errors.New("snapshot exceeds the 64 MiB worker transport limit")
	}
	return &snapshot, http.StatusOK, nil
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
		for i, line := range result.Lines {
			result.Lines[i] = logclean.Redact(line)
		}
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
	data, err := decodeRawArtifact(result)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", logclean.RawArtifactMIME(result.MIMEType))
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func decodeRawArtifact(result protocol.ReadArtifactResponse) ([]byte, error) {
	if result.Lines == nil && result.SizeBytes >= 0 && result.SizeBytes <= logclean.MaxRawArtifactBytes &&
		len(result.Data) == base64.StdEncoding.EncodedLen(result.SizeBytes) {
		if data, err := base64.StdEncoding.Strict().DecodeString(result.Data); err == nil && len(data) == result.SizeBytes {
			return data, nil
		}
	}
	return nil, errors.New("worker returned invalid raw artifact data")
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
	writeError(w, rpcErrorStatus(err), err.Error())
}

func rpcErrorStatus(err error) int {
	status := http.StatusBadGateway
	if errors.Is(err, context.DeadlineExceeded) {
		status = http.StatusGatewayTimeout
	}
	if errors.Is(err, errWorkerUnavailable) {
		status = http.StatusServiceUnavailable
	}
	return status
}
