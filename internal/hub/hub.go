// Package hub coordinates workers, schedules jobs, and serves the Banyan API.
package hub

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/web"
	"banyan/internal/ws"
)

const (
	workerTimeout      = 30 * time.Second
	writeTimeout       = 60 * time.Second
	authLimit          = 20
	authLockout        = 60 * time.Second
	maxJobPayloadBytes = ws.MaxMessageSize - (16 << 10)
	// JSON may need six bytes to encode each byte of stdin.
	maxCommandRequestBytes = 1<<20 + 6*protocol.MaxStdinBytes
)

type Hub struct {
	token         [sha256.Size]byte
	rawToken      string
	hubName       string
	handler       http.Handler
	store         *JobStore
	tokens        *TokenStore
	logger        *log.Logger
	workerTimeout time.Duration
	now           func() time.Time

	mu           sync.Mutex
	pairing      pairState
	authAttempts map[string]authAttempt
	nodes        map[string]protocol.NodeInfo
	workers      map[string]*peer
	inflight     map[string]map[string]bool
	connections  map[*ws.Conn]workerCredential
	waiters      map[string]map[chan struct{}]struct{}
	logStreams   map[string]*jobLogStream
	closedLogs   []string
	globalPaused bool
	closed       bool
	closedCh     chan struct{}
	gcDone       chan struct{}
}

type peer struct {
	conn       *ws.Conn
	out        chan protocol.Envelope
	done       chan struct{}
	calls      map[string]chan protocol.Envelope
	credential workerCredential
}

type authAttempt struct {
	failures    int
	lockedUntil time.Time
}

type Status struct {
	GlobalPaused bool                `json:"global_paused"`
	Nodes        []protocol.NodeInfo `json:"nodes"`
	Stats        JobStats            `json:"stats"`
}

type Option func(*Hub)

func WithLogger(logger *log.Logger) Option {
	return func(hub *Hub) {
		if logger != nil {
			hub.logger = logger
		}
	}
}

func New(cfg config.Config, options ...Option) (*Hub, error) {
	if cfg.Token == "" {
		return nil, errors.New("hub bearer token is required")
	}
	if cfg.JobRetentionDays < 0 || cfg.MaxStoredJobs < 0 {
		return nil, errors.New("job_retention_days and max_stored_jobs must be non-negative")
	}
	adminDigest := sha256.Sum256([]byte(cfg.Token))
	tokens, err := openTokenStore(cfg.DataDir, cfg.WorkerTokens, adminDigest)
	if err != nil {
		return nil, err
	}
	store, err := OpenJobStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	hub := &Hub{
		token: adminDigest, store: store, tokens: tokens,
		rawToken: cfg.Token, hubName: pairHubName(cfg),
		authAttempts: make(map[string]authAttempt),
		nodes:        make(map[string]protocol.NodeInfo), workers: make(map[string]*peer),
		inflight:    make(map[string]map[string]bool),
		connections: make(map[*ws.Conn]workerCredential), globalPaused: cfg.GlobalPaused,
		waiters:    make(map[string]map[chan struct{}]struct{}),
		logStreams: make(map[string]*jobLogStream),
		closedCh:   make(chan struct{}), gcDone: make(chan struct{}),
		logger: log.New(io.Discard, "", 0), workerTimeout: workerTimeout,
		now: time.Now,
	}
	for _, job := range store.List() {
		if !job.Terminal() {
			hub.trackInflight(job)
		}
	}
	for _, option := range options {
		option(hub)
	}
	maxAge := config.RetentionAge(cmp.Or(cfg.JobRetentionDays, 30))
	maxTerminal := cmp.Or(cfg.MaxStoredJobs, 1000)
	if err := hub.pruneJobs(time.Now(), maxAge, maxTerminal); err != nil {
		return nil, fmt.Errorf("prune stored jobs: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", web.Handler())
	mux.HandleFunc("/ws/worker", hub.authWorker)
	api := http.NewServeMux()
	api.HandleFunc("GET /api/status", hub.serveStatus)
	api.HandleFunc("GET /api/jobs", hub.serveJobs)
	api.HandleFunc("GET /api/jobs/{id}", hub.serveJob)
	api.HandleFunc("GET /api/jobs/{id}/wait", hub.serveJobWait)
	api.HandleFunc("GET /api/jobs/{id}/stream", hub.serveJobStream)
	api.HandleFunc("GET /api/sessions", hub.serveSessions)
	api.HandleFunc("GET /api/sessions/{id}", hub.serveSession)
	api.HandleFunc("POST /api/sessions/{id}/cancel", hub.serveCancelSession)
	api.HandleFunc("POST /api/jobs/run", hub.serveRun)
	api.HandleFunc("POST /api/sync", hub.serveSync)
	api.HandleFunc("POST /api/jobs/pipeline", hub.servePipeline)
	api.HandleFunc("POST /api/jobs/transfer", hub.serveTransfer)
	api.HandleFunc("POST /api/jobs/codex", hub.serveCodex)
	api.HandleFunc("POST /api/plugins/discover", hub.servePluginDiscover)
	api.HandleFunc("POST /api/plugins/call", hub.servePluginCall)
	api.HandleFunc("GET /api/artifacts/{nodeID}/{artifactID}", hub.serveArtifact)
	api.HandleFunc("GET /api/artifacts/{nodeID}/{artifactID}/raw", hub.serveArtifactRaw)
	api.HandleFunc("POST /api/jobs/{id}/cancel", hub.serveCancel)
	api.HandleFunc("POST /api/kill-switch", hub.serveKillSwitch)
	api.HandleFunc("GET /api/tokens", hub.listTokens)
	api.HandleFunc("POST /api/tokens", hub.issueToken)
	api.HandleFunc("DELETE /api/tokens/{nodeID}", hub.revokeToken)
	api.HandleFunc("POST /api/pair/create", hub.servePairCreate)
	claimWithBearer := hub.authAdmin(hub.servePairClaim)
	mux.HandleFunc("POST /api/pair/claim", func(w http.ResponseWriter, r *http.Request) {
		// Clients without a bearer token authenticate with the pairing code.
		if len(r.Header.Values("Authorization")) == 0 {
			hub.servePairClaim(w, r)
			return
		}
		claimWithBearer(w, r)
	})
	mux.HandleFunc("/api/", hub.authAdmin(api.ServeHTTP))
	hub.handler = mux
	go hub.runJobGC(maxAge, maxTerminal)
	return hub, nil
}

func (hub *Hub) pruneJobs(now time.Time, maxAge time.Duration, maxTerminal int) error {
	pruned, err := hub.store.Prune(now, maxAge, maxTerminal)
	if pruned > 0 {
		hub.logger.Printf("pruned %d stored jobs", pruned)
	}
	return err
}

func (hub *Hub) runJobGC(maxAge time.Duration, maxTerminal int) {
	defer close(hub.gcDone)
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-hub.closedCh:
			return
		case now := <-ticker.C:
			hub.mu.Lock()
			for ip, attempt := range hub.authAttempts {
				if !attempt.lockedUntil.IsZero() && !now.Before(attempt.lockedUntil) {
					delete(hub.authAttempts, ip)
				}
			}
			hub.mu.Unlock()
			if err := hub.pruneJobs(now, maxAge, maxTerminal); err != nil {
				hub.logger.Printf("could not prune stored jobs: %v", err)
			}
		}
	}
}

func (hub *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hub.handler.ServeHTTP(w, r)
}

// Close releases upgraded connections, which are outside http.Server shutdown.
func (hub *Hub) Close() {
	hub.mu.Lock()
	if !hub.closed {
		hub.closed = true
		close(hub.closedCh)
		for id := range hub.waiters {
			hub.notifyJobLocked(id)
		}
		for id := range hub.logStreams {
			hub.closeJobLogLocked(id, nil)
		}
		for conn := range hub.connections {
			_ = conn.Close()
		}
	}
	hub.mu.Unlock()
	<-hub.gcDone
}

func (hub *Hub) notifyJobLocked(id string) {
	for ch := range hub.waiters[id] {
		close(ch)
	}
	delete(hub.waiters, id)
}

func (hub *Hub) waitJob(ctx context.Context, id string) (protocol.JobRecord, bool, error) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	for {
		job, ok := hub.store.Get(id)
		if !ok || job.Terminal() || hub.closed {
			return job, ok, nil
		}
		if err := ctx.Err(); err != nil {
			return job, true, err
		}
		ch := make(chan struct{})
		if hub.waiters[id] == nil {
			hub.waiters[id] = make(map[chan struct{}]struct{})
		}
		hub.waiters[id][ch] = struct{}{}
		hub.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
		}
		hub.mu.Lock()
		delete(hub.waiters[id], ch)
		if len(hub.waiters[id]) == 0 {
			delete(hub.waiters, id)
		}
	}
}

func (hub *Hub) authAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := hub.authenticate(w, r, false); ok {
			next(w, r)
		}
	}
}

func (hub *Hub) authWorker(w http.ResponseWriter, r *http.Request) {
	if credential, ok := hub.authenticate(w, r, true); ok {
		hub.serveWorker(w, r, credential)
	}
}

func (hub *Hub) authenticate(w http.ResponseWriter, r *http.Request, allowWorker bool) (workerCredential, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		token = ""
	}
	digest := sha256.Sum256([]byte(strings.TrimSpace(token)))
	credential, status := hub.checkAuth(pairClientIP(r.RemoteAddr), digest, allowWorker)
	switch status {
	case http.StatusOK:
		return credential, true
	case http.StatusTooManyRequests:
		w.Header().Set("Retry-After", strconv.Itoa(int(authLockout/time.Second)))
		writeError(w, status, "too many authentication failures, try again later")
	default:
		hub.logger.Printf("warning: rejected authentication from %q", r.RemoteAddr)
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, status, "valid bearer token required")
	}
	return workerCredential{}, false
}

func (hub *Hub) checkAuth(ip string, digest [sha256.Size]byte, allowWorker bool) (workerCredential, int) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	now := time.Now()
	attempt := hub.authAttempts[ip]
	if now.Before(attempt.lockedUntil) {
		return workerCredential{}, http.StatusTooManyRequests
	}
	if !attempt.lockedUntil.IsZero() {
		attempt = authAttempt{}
	}
	if subtle.ConstantTimeCompare(hub.token[:], digest[:]) == 1 {
		delete(hub.authAttempts, ip)
		return workerCredential{}, http.StatusOK
	}
	if allowWorker {
		if credential, ok := hub.tokens.match(digest); ok {
			delete(hub.authAttempts, ip)
			return credential, http.StatusOK
		}
	}
	attempt.failures++
	if attempt.failures >= authLimit {
		attempt.lockedUntil = now.Add(authLockout)
		hub.authAttempts[ip] = attempt
		return workerCredential{}, http.StatusTooManyRequests
	}
	hub.authAttempts[ip] = attempt
	return workerCredential{}, http.StatusUnauthorized
}

func (hub *Hub) serveWorker(w http.ResponseWriter, r *http.Request, credential workerCredential) {
	conn, err := ws.Upgrade(w, r)
	if err != nil {
		return
	}
	defer conn.Close()
	hub.logger.Printf("worker connection from %q", r.RemoteAddr)
	hub.mu.Lock()
	if hub.closed || !hub.tokens.accepts(credential) {
		hub.mu.Unlock()
		return
	}
	hub.connections[conn] = credential
	hub.mu.Unlock()
	defer func() {
		hub.mu.Lock()
		delete(hub.connections, conn)
		hub.mu.Unlock()
	}()

	_ = conn.SetReadDeadline(time.Now().Add(hub.workerTimeout))
	envelope, err := readEnvelope(conn)
	var node protocol.NodeInfo
	if err != nil || envelope.Type != protocol.Register ||
		json.Unmarshal(envelope.Payload, &node) != nil ||
		strings.TrimSpace(node.NodeID) == "" || envelope.NodeID != node.NodeID || node.MaxConcurrentJobs < 0 ||
		(credential.nodeID != "" && node.NodeID != credential.nodeID) {
		return
	}
	switch node.Role {
	case protocol.Workstation, protocol.Runner, protocol.Server:
	default:
		return
	}
	worker := hub.register(conn, node, credential)
	if worker == nil {
		return
	}
	names := make([]string, 0, len(node.Plugins))
	for _, plugin := range node.Plugins {
		names = append(names, plugin.Name)
	}
	hub.logger.Printf("worker registered node=%q role=%s desktop=%t warning=%q plugins=%q", node.NodeID, node.Role, node.Metrics.InteractiveDesktopOK, node.Metrics.DesktopWarning, names)
	defer hub.logger.Printf("worker disconnected node=%q", node.NodeID)
	defer hub.disconnect(node.NodeID, worker)
	for {
		envelope, err := readEnvelope(conn)
		if err != nil || envelope.NodeID != node.NodeID || !hub.receive(node.NodeID, worker, envelope) {
			return
		}
	}
}

func (hub *Hub) register(conn *ws.Conn, node protocol.NodeInfo, credential workerCredential) *peer {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	// Revocation may race with a registration frame already read from the socket.
	if hub.closed || !hub.tokens.accepts(credential) {
		return nil
	}
	knownJobs := node.KnownJobs
	node.KnownJobs = nil
	resume := hub.store.List()
	if knownJobs != nil && !hub.reconcileOrphans(node.NodeID, *knownJobs, resume, hub.now().UTC()) {
		return nil
	}
	worker := &peer{
		conn: conn, out: make(chan protocol.Envelope, 64+len(resume)), done: make(chan struct{}),
		calls: make(map[string]chan protocol.Envelope), credential: credential,
	}
	if old := hub.workers[node.NodeID]; old != nil {
		_ = old.conn.Close()
	}
	node.Online, node.LastSeen = true, time.Now().UTC()
	_ = conn.SetReadDeadline(node.LastSeen.Add(hub.workerTimeout))
	node.Paused = hub.nodes[node.NodeID].Paused
	hub.nodes[node.NodeID], hub.workers[node.NodeID] = node, worker
	state := protocol.PauseState{GlobalPaused: hub.globalPaused, NodePaused: node.Paused}
	for _, job := range resume {
		if job.NodeID == node.NodeID && job.Status == protocol.Cancelling {
			state.CancelJobs = append(state.CancelJobs, job.JobID)
		}
	}
	worker.send(protocol.RegisterAck, "", node.NodeID, state)
	// Replay only commands whose execution had not been acknowledged.
	for _, job := range slices.Backward(resume) {
		if job.NodeID == node.NodeID && job.Status == protocol.Dispatched {
			worker.sendJob(node.NodeID, job.Request)
		}
	}
	go worker.writeLoop()
	return worker
}

// reconcileOrphans runs with hub.mu held and updates resume for the registration acknowledgement.
func (hub *Hub) reconcileOrphans(nodeID string, knownJobs []string, resume []protocol.JobRecord, now time.Time) bool {
	known := make(map[string]struct{}, len(knownJobs))
	for _, id := range knownJobs {
		if protocol.ValidJobID(id) {
			known[id] = struct{}{}
		}
	}
	count := 0
	defer func() {
		if count > 0 {
			hub.logger.Printf("reconciled %d orphaned jobs for node=%q", count, nodeID)
		}
	}()
	for i, job := range resume {
		if _, ok := known[job.JobID]; ok || job.NodeID != nodeID {
			continue
		}
		switch job.Status {
		case protocol.Running:
			job.Status, job.Summary = protocol.Failed, "worker restarted before job completed"
		case protocol.Cancelling:
			job.Status, job.Summary = protocol.Cancelled, "job cancelled while worker was disconnected or restarted"
		default:
			continue
		}
		job.ExitCode, job.UpdatedAt = -1, now
		job.Request.Stdin = ""
		if job.Request.Kind != protocol.Command {
			job.Request.Payload = nil
		}
		if err := hub.store.Save(job); err != nil {
			hub.logger.Printf("could not reconcile orphaned job %q for node=%q: %v", job.JobID, nodeID, err)
			return false
		}
		resume[i] = job
		hub.untrackInflight(job)
		hub.jobChangedLocked(job)
		count++
	}
	return true
}

func (hub *Hub) disconnect(id string, worker *peer) {
	close(worker.done)
	_ = worker.conn.Close()
	hub.mu.Lock()
	defer hub.mu.Unlock()
	hub.removeWorkerLocked(id, worker)
}

func (hub *Hub) removeWorkerLocked(id string, worker *peer) {
	if hub.workers[id] == worker {
		delete(hub.workers, id)
		node := hub.nodes[id]
		node.Online = false
		hub.nodes[id] = node
	}
}

func readEnvelope(conn *ws.Conn) (protocol.Envelope, error) {
	var envelope protocol.Envelope
	raw, err := conn.ReadText()
	if err == nil {
		err = json.Unmarshal(raw, &envelope)
	}
	return envelope, err
}

// send is called with hub.mu held to preserve dispatch and pause ordering.
func (worker *peer) send(kind protocol.MessageType, requestID, nodeID string, payload any) {
	envelope, err := protocol.NewEnvelope(kind, requestID, nodeID, payload)
	if err != nil {
		_ = worker.conn.Close()
		return
	}
	select {
	case worker.out <- envelope:
	default:
		_ = worker.conn.Close()
	}
}

func (worker *peer) sendJob(nodeID string, request protocol.JobRequest) {
	kind := protocol.DispatchJob
	if request.Kind == protocol.PluginJob {
		kind = protocol.PluginCall
	}
	worker.send(kind, request.JobID, nodeID, request)
}

func (worker *peer) writeLoop() {
	for {
		select {
		case <-worker.done:
			return
		case envelope := <-worker.out:
			raw, err := json.Marshal(envelope)
			if err == nil {
				_ = worker.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
				err = worker.conn.WriteText(raw)
				_ = worker.conn.SetWriteDeadline(time.Time{})
			}
			if err != nil {
				_ = worker.conn.Close()
				return
			}
		}
	}
}

func (hub *Hub) receive(id string, worker *peer, envelope protocol.Envelope) bool {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.workers[id] != worker || envelope.Type == "" {
		return false
	}
	node := hub.nodes[id]
	switch envelope.Type {
	case protocol.Heartbeat:
		var metrics protocol.NodeMetrics
		if json.Unmarshal(envelope.Payload, &metrics) != nil {
			return false
		}
		node.Metrics = metrics
		worker.send(protocol.Heartbeat, "", id, nil)
	case protocol.JobAckMessage:
		var ack protocol.JobAck
		if json.Unmarshal(envelope.Payload, &ack) != nil || ack.JobID != envelope.RequestID {
			return false
		}
		job, ok := hub.store.Get(ack.JobID)
		if ok && job.NodeID == id && job.Status == protocol.Dispatched {
			job.Status, job.UpdatedAt = protocol.Running, hub.now().UTC()
			job.StartedAt = job.UpdatedAt
			if job.ArtifactID == "" && protocol.HasJobLog(job.Request.Kind) {
				job.ArtifactID = job.JobID
			}
			if hub.store.Save(job) != nil {
				return false
			}
			hub.jobChangedLocked(job)
		}
	case protocol.JobLogChunk:
		var chunk protocol.JobLogPayload
		if json.Unmarshal(envelope.Payload, &chunk) != nil || chunk.JobID != envelope.RequestID ||
			!protocol.ValidJobID(chunk.JobID) || len(chunk.Chunk) == 0 || len(chunk.Chunk) > protocol.MaxJobLogChunkBytes ||
			(chunk.Stream != "" && chunk.Stream != "stdout" && chunk.Stream != "stderr") {
			return false
		}
		if job, ok := hub.store.Get(chunk.JobID); ok && job.NodeID == id && !job.Terminal() && !hub.closed {
			hub.jobLogLocked(chunk.JobID).append(chunk)
		}
	case protocol.JobResultMessage:
		var result protocol.JobResult
		if json.Unmarshal(envelope.Payload, &result) != nil || result.JobID != envelope.RequestID || !result.Terminal() {
			return false
		}
		job, ok := hub.store.Get(result.JobID)
		if ok && job.NodeID == id {
			if !job.Terminal() {
				job.JobResult, job.UpdatedAt = result, hub.now().UTC()
				job.Request.Stdin = ""
				if job.Request.Kind != protocol.Command {
					job.Request.Payload = nil
				}
				if hub.store.Save(job) != nil {
					return false
				}
				hub.untrackInflight(job)
				hub.jobChangedLocked(job)
			}
			worker.send(protocol.JobAckMessage, result.JobID, id, protocol.JobAck{JobID: result.JobID})
		}
	case protocol.SyncResult, protocol.ArtifactResult, protocol.PluginResult:
		if response := worker.calls[envelope.RequestID]; response != nil {
			delete(worker.calls, envelope.RequestID)
			response <- envelope
		}
	}
	node.LastSeen = time.Now().UTC()
	hub.nodes[id] = node
	_ = worker.conn.SetReadDeadline(node.LastSeen.Add(hub.workerTimeout))
	return true
}

func (hub *Hub) Status() Status {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	nodes := hub.nodeList()
	for i := range nodes {
		nodes[i].Paused = nodes[i].Paused || hub.globalPaused
	}
	return Status{GlobalPaused: hub.globalPaused, Nodes: nodes, Stats: hub.store.Stats()}
}

// OnlineNodeCount returns the current number of connected workers.
func (hub *Hub) OnlineNodeCount() int {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return len(hub.workers)
}

func (hub *Hub) nodeList() []protocol.NodeInfo {
	nodes := make([]protocol.NodeInfo, 0, len(hub.nodes))
	for _, node := range hub.nodes {
		nodes = append(nodes, node)
	}
	slices.SortFunc(nodes, func(a, b protocol.NodeInfo) int {
		return strings.Compare(a.NodeID, b.NodeID)
	})
	return nodes
}

func (hub *Hub) trackInflight(job protocol.JobRecord) {
	if hub.inflight[job.NodeID] == nil {
		hub.inflight[job.NodeID] = make(map[string]bool)
	}
	hub.inflight[job.NodeID][job.JobID] = job.Request.GUIExclusive
}

func (hub *Hub) untrackInflight(job protocol.JobRecord) {
	jobs := hub.inflight[job.NodeID]
	delete(jobs, job.JobID)
	if len(jobs) == 0 {
		delete(hub.inflight, job.NodeID)
	}
}

func (hub *Hub) schedulingNodes() []protocol.NodeInfo {
	nodes := hub.nodeList()
	for i, node := range nodes {
		nodes[i] = hub.schedulingNode(node)
	}
	return nodes
}

func (hub *Hub) schedulingNode(node protocol.NodeInfo) protocol.NodeInfo {
	jobs := hub.inflight[node.NodeID]
	node.Metrics.ActiveJobs = max(node.Metrics.ActiveJobs, len(jobs))
	for _, gui := range jobs {
		if gui {
			node.Metrics.GUIBusy = true
			break
		}
	}
	return node
}

var (
	errPaused      = errors.New("hub is paused")
	errUnknownNode = errors.New("unknown node")
)

func (hub *Hub) dispatch(request protocol.JobRequest, fixedNode string, session sessionInput) (protocol.JobRecord, int, error) {
	if request.Kind == "" {
		request.Kind = protocol.Command
	}
	switch request.Kind {
	case protocol.Command:
		if strings.TrimSpace(request.Command) == "" {
			return protocol.JobRecord{}, http.StatusBadRequest, errors.New("a command job with an executable is required")
		}
	case protocol.SyncRepoJob, protocol.Pipeline, protocol.RemoteCodex, protocol.PluginJob, protocol.TransferFilesJob:
	default:
		return protocol.JobRecord{}, http.StatusBadRequest, fmt.Errorf("unsupported job kind %q", request.Kind)
	}
	if len(request.Payload) > maxJobPayloadBytes {
		return protocol.JobRecord{}, http.StatusRequestEntityTooLarge, errors.New("snapshot exceeds the 64 MiB worker transport limit")
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.globalPaused || hub.closed {
		return protocol.JobRecord{}, http.StatusConflict, errPaused
	}
	nodes := hub.schedulingNodes()
	selector := request.Selector
	request.GUIExclusive = request.GUIExclusive || requiresGUI(nodes, selector)
	if fixedNode != "" {
		node, ok := hub.nodes[fixedNode]
		if !ok {
			return protocol.JobRecord{}, http.StatusConflict, errUnknownNode
		}
		nodes = []protocol.NodeInfo{hub.schedulingNode(node)}
		selector.TargetNode = ""
	}
	node, err := selectNode(nodes, selector, request.GUIExclusive)
	if err != nil {
		return protocol.JobRecord{}, http.StatusConflict, err
	}
	id := requestID()
	request.JobID = id
	now := hub.now().UTC()
	session = hub.assignSessionLocked(id, now, session)
	job := protocol.JobRecord{
		JobResult: protocol.JobResult{JobID: id, Status: protocol.Dispatched},
		NodeID:    node.NodeID, Request: request, CreatedAt: now, UpdatedAt: now,
		Session: &session.JobSession,
	}
	if err := hub.store.save(job, session.sessionMetadata); err != nil {
		return protocol.JobRecord{}, http.StatusInternalServerError, err
	}
	hub.trackInflight(job)
	hub.workers[node.NodeID].sendJob(node.NodeID, request)
	return job, http.StatusAccepted, nil
}

func requestID() string {
	var nonce [16]byte
	rand.Read(nonce[:])
	return hex.EncodeToString(nonce[:])
}

func (hub *Hub) cancel(id string) (protocol.JobRecord, bool, error) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	job, ok := hub.store.Get(id)
	if !ok || job.Terminal() {
		return job, ok, nil
	}
	job, err := hub.cancelJobLocked(job)
	return job, true, err
}

func (hub *Hub) cancelJobLocked(job protocol.JobRecord) (protocol.JobRecord, error) {
	job.Status, job.UpdatedAt = protocol.Cancelling, hub.now().UTC()
	if err := hub.store.Save(job); err != nil {
		return job, err
	}
	hub.jobChangedLocked(job)
	if worker := hub.workers[job.NodeID]; worker != nil {
		worker.send(protocol.CancelJob, job.JobID, job.NodeID, protocol.JobAck{JobID: job.JobID})
	}
	return job, nil
}

func (hub *Hub) SetGlobalPaused(paused bool) error {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	hub.globalPaused = paused
	return hub.broadcastPause("")
}

func (hub *Hub) SetNodePaused(nodeID string, paused bool) error {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	node, ok := hub.nodes[nodeID]
	if !ok || nodeID == "" {
		return errUnknownNode
	}
	node.Paused = paused
	hub.nodes[nodeID] = node
	return hub.broadcastPause(nodeID)
}

func (hub *Hub) broadcastPause(onlyNode string) error {
	var saveErrors []error
	for _, job := range hub.store.List() {
		if (!job.Request.GUIExclusive && job.Request.Kind != protocol.PluginJob) || job.Terminal() || job.Status == protocol.Cancelling ||
			(onlyNode != "" && job.NodeID != onlyNode) || !(hub.globalPaused || hub.nodes[job.NodeID].Paused) {
			continue
		}
		job.Status, job.UpdatedAt = protocol.Cancelling, hub.now().UTC()
		if err := hub.store.Save(job); err != nil {
			saveErrors = append(saveErrors, err)
		} else {
			hub.jobChangedLocked(job)
		}
	}
	for id, worker := range hub.workers {
		if onlyNode == "" || onlyNode == id {
			worker.send(protocol.KillSwitch, "", id, protocol.PauseState{
				GlobalPaused: hub.globalPaused, NodePaused: hub.nodes[id].Paused,
			})
		}
	}
	return errors.Join(saveErrors...)
}

func (hub *Hub) serveStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, hub.Status())
}

func (hub *Hub) serveJobs(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid jobs query")
		return
	}
	offset, limit, ok := readJobPage(w, query)
	if !ok {
		return
	}
	nodeID, status := query.Get("node_id"), query.Get("status")
	sessionID, filterSession := query.Get("session_id"), query.Has("session_id")
	if filterSession && !protocol.ValidSessionID(sessionID) {
		writeError(w, http.StatusBadRequest, "invalid session_id")
		return
	}
	jobs := hub.store.List()
	filterNode, filterStatus := query.Has("node_id"), query.Has("status")
	if filterNode || filterStatus || filterSession {
		jobs = slices.DeleteFunc(jobs, func(job protocol.JobRecord) bool {
			return (filterNode && job.NodeID != nodeID) || (filterStatus && job.Status != status) ||
				(filterSession && jobSessionID(job) != sessionID)
		})
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(len(jobs)))
	jobs = jobs[min(offset, len(jobs)):]
	if limit > 0 {
		jobs = jobs[:min(limit, len(jobs))]
	}
	for i := range jobs {
		jobs[i] = publicJob(jobs[i])
	}
	writeJSON(w, http.StatusOK, jobs)
}

func (hub *Hub) serveJob(w http.ResponseWriter, r *http.Request) {
	job, ok := hub.store.Get(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	writeJSON(w, http.StatusOK, publicJob(job))
}

func (hub *Hub) serveRun(w http.ResponseWriter, r *http.Request) {
	var input struct {
		protocol.JobRequest
		SessionID json.RawMessage `json:"session_id"`
	}
	if err := readJSONLimit(w, r, &input, maxCommandRequestBytes); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	request := input.JobRequest
	session, ok := readJobSession(w, r, input.SessionID, request.SessionTitle)
	if !ok {
		return
	}
	if request.Kind != "" && request.Kind != protocol.Command {
		writeError(w, http.StatusBadRequest, "the run endpoint accepts command jobs")
		return
	}
	if request.TimeoutSec < 0 || request.TimeoutSec > 86400 {
		writeError(w, http.StatusBadRequest, "timeout_sec must be between 0 and 86400")
		return
	}
	if err := protocol.ValidateCommandOptions(request.Shell, request.Args, request.Stdin); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	session.setHints(request.Dir, "")
	request.SessionTitle = ""
	hub.acceptJob(w, request, "", session)
}

func (hub *Hub) acceptJob(w http.ResponseWriter, request protocol.JobRequest, fixedNode string, session sessionInput) {
	job, status, err := hub.dispatch(request, fixedNode, session)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, status, publicJob(job))
}

func publicJob(job protocol.JobRecord) protocol.JobRecord {
	job.Request.Stdin = ""
	if job.Request.Kind != protocol.Command {
		job.Request.Payload = nil
	}
	return job
}

func (hub *Hub) serveCancel(w http.ResponseWriter, r *http.Request) {
	job, ok, err := hub.cancel(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	writeJSON(w, http.StatusOK, publicJob(job))
}

func (hub *Hub) serveKillSwitch(w http.ResponseWriter, r *http.Request) {
	var request struct {
		NodeID string `json:"node_id"`
		Paused *bool  `json:"paused"`
	}
	if err := readJSON(w, r, &request); err != nil || request.Paused == nil {
		writeError(w, http.StatusBadRequest, "paused boolean required")
		return
	}
	var err error
	if request.NodeID == "" {
		err = hub.SetGlobalPaused(*request.Paused)
	} else {
		err = hub.SetNodePaused(request.NodeID, *request.Paused)
	}
	if errors.Is(err, errUnknownNode) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, hub.Status())
}

func readJSON(w http.ResponseWriter, r *http.Request, destination any) error {
	return readJSONLimit(w, r, destination, 1<<20)
}

func readJSONLimit(w http.ResponseWriter, r *http.Request, destination any, limit int64) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if err := decoder.Decode(destination); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return errors.New("expected one JSON value")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
