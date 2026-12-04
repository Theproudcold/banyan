// Package hub coordinates workers, schedules jobs, and serves the Banyan API.
package hub

import (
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
	"slices"
	"strings"
	"sync"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/web"
	"banyan/internal/ws"
)

const (
	workerTimeout = 30 * time.Second
	writeTimeout  = 60 * time.Second
)

type Hub struct {
	token         [sha256.Size]byte
	handler       http.Handler
	store         *JobStore
	logger        *log.Logger
	workerTimeout time.Duration

	mu           sync.Mutex
	nodes        map[string]protocol.NodeInfo
	workers      map[string]*peer
	connections  map[*ws.Conn]struct{}
	globalPaused bool
	closed       bool
}

type peer struct {
	conn  *ws.Conn
	out   chan protocol.Envelope
	done  chan struct{}
	calls map[string]chan protocol.Envelope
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
	store, err := OpenJobStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	hub := &Hub{
		token: sha256.Sum256([]byte(cfg.Token)), store: store,
		nodes: make(map[string]protocol.NodeInfo), workers: make(map[string]*peer),
		connections: make(map[*ws.Conn]struct{}), globalPaused: cfg.GlobalPaused,
		logger: log.New(io.Discard, "", 0), workerTimeout: workerTimeout,
	}
	for _, option := range options {
		option(hub)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", web.Handler())
	mux.HandleFunc("/ws/worker", hub.auth(hub.serveWorker))
	api := http.NewServeMux()
	api.HandleFunc("GET /api/status", hub.serveStatus)
	api.HandleFunc("GET /api/jobs", hub.serveJobs)
	api.HandleFunc("GET /api/jobs/{id}", hub.serveJob)
	api.HandleFunc("POST /api/jobs/run", hub.serveRun)
	api.HandleFunc("POST /api/sync", hub.serveSync)
	api.HandleFunc("POST /api/jobs/pipeline", hub.servePipeline)
	api.HandleFunc("POST /api/jobs/codex", hub.serveCodex)
	api.HandleFunc("POST /api/plugins/discover", hub.servePluginDiscover)
	api.HandleFunc("POST /api/plugins/call", hub.servePluginCall)
	api.HandleFunc("GET /api/artifacts/{nodeID}/{artifactID}", hub.serveArtifact)
	api.HandleFunc("POST /api/jobs/{id}/cancel", hub.serveCancel)
	api.HandleFunc("POST /api/kill-switch", hub.serveKillSwitch)
	mux.HandleFunc("/api/", hub.auth(api.ServeHTTP))
	hub.handler = mux
	return hub, nil
}

func (hub *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hub.handler.ServeHTTP(w, r)
}

// Close releases upgraded connections, which are outside http.Server shutdown.
func (hub *Hub) Close() {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	hub.closed = true
	for conn := range hub.connections {
		_ = conn.Close()
	}
}

func (hub *Hub) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scheme, value, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		token := ""
		if ok && strings.EqualFold(scheme, "Bearer") {
			token = strings.TrimSpace(value)
		}
		digest := sha256.Sum256([]byte(token))
		if subtle.ConstantTimeCompare(hub.token[:], digest[:]) != 1 {
			hub.logger.Printf("warning: rejected authentication from %q", r.RemoteAddr)
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "valid bearer token required")
			return
		}
		next(w, r)
	}
}

func (hub *Hub) serveWorker(w http.ResponseWriter, r *http.Request) {
	conn, err := ws.Upgrade(w, r)
	if err != nil {
		return
	}
	defer conn.Close()
	hub.logger.Printf("worker connection from %q", r.RemoteAddr)
	hub.mu.Lock()
	if hub.closed {
		hub.mu.Unlock()
		return
	}
	hub.connections[conn] = struct{}{}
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
		strings.TrimSpace(node.NodeID) == "" || envelope.NodeID != node.NodeID {
		return
	}
	switch node.Role {
	case protocol.Workstation, protocol.Runner, protocol.Server:
	default:
		return
	}
	worker := hub.register(conn, node)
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

func (hub *Hub) register(conn *ws.Conn, node protocol.NodeInfo) *peer {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.closed {
		return nil
	}
	resume := hub.store.List()
	worker := &peer{
		conn: conn, out: make(chan protocol.Envelope, 64+len(resume)), done: make(chan struct{}),
		calls: make(map[string]chan protocol.Envelope),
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

func (hub *Hub) disconnect(id string, worker *peer) {
	close(worker.done)
	_ = worker.conn.Close()
	hub.mu.Lock()
	defer hub.mu.Unlock()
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
			job.Status, job.UpdatedAt = protocol.Running, time.Now().UTC()
			if hub.store.Save(job) != nil {
				return false
			}
		}
	case protocol.JobResultMessage:
		var result protocol.JobResult
		if json.Unmarshal(envelope.Payload, &result) != nil || result.JobID != envelope.RequestID || !result.Terminal() {
			return false
		}
		job, ok := hub.store.Get(result.JobID)
		if ok && job.NodeID == id {
			if !job.Terminal() {
				job.JobResult, job.UpdatedAt = result, time.Now().UTC()
				if job.Request.Kind != protocol.Command {
					job.Request.Payload = nil
				}
				if hub.store.Save(job) != nil {
					return false
				}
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

var (
	errPaused      = errors.New("hub is paused")
	errUnknownNode = errors.New("unknown node")
)

func (hub *Hub) dispatch(request protocol.JobRequest, fixedNode string) (protocol.JobRecord, int, error) {
	if request.Kind == "" {
		request.Kind = protocol.Command
	}
	switch request.Kind {
	case protocol.Command:
		if strings.TrimSpace(request.Command) == "" {
			return protocol.JobRecord{}, http.StatusBadRequest, errors.New("a command job with an executable is required")
		}
	case protocol.SyncRepoJob, protocol.Pipeline, protocol.RemoteCodex, protocol.PluginJob:
	default:
		return protocol.JobRecord{}, http.StatusBadRequest, fmt.Errorf("unsupported job kind %q", request.Kind)
	}
	if len(request.Payload) > ws.MaxMessageSize-(16<<10) {
		return protocol.JobRecord{}, http.StatusRequestEntityTooLarge, errors.New("snapshot exceeds the 64 MiB worker transport limit")
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.globalPaused || hub.closed {
		return protocol.JobRecord{}, http.StatusConflict, errPaused
	}
	nodes := hub.nodeList()
	selector := request.Selector
	request.GUIExclusive = request.GUIExclusive || requiresGUI(nodes, selector)
	if fixedNode != "" {
		node, ok := hub.nodes[fixedNode]
		if !ok {
			return protocol.JobRecord{}, http.StatusConflict, errUnknownNode
		}
		nodes = []protocol.NodeInfo{node}
		selector.TargetNode = ""
	}
	node, err := selectNode(nodes, selector, request.GUIExclusive)
	if err != nil {
		return protocol.JobRecord{}, http.StatusConflict, err
	}
	id := requestID()
	request.JobID = id
	now := time.Now().UTC()
	job := protocol.JobRecord{
		JobResult: protocol.JobResult{JobID: id, Status: protocol.Dispatched},
		NodeID:    node.NodeID, Request: request, CreatedAt: now, UpdatedAt: now,
	}
	if err := hub.store.Save(job); err != nil {
		return protocol.JobRecord{}, http.StatusInternalServerError, err
	}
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
	job.Status, job.UpdatedAt = protocol.Cancelling, time.Now().UTC()
	if err := hub.store.Save(job); err != nil {
		return job, true, err
	}
	if worker := hub.workers[job.NodeID]; worker != nil {
		worker.send(protocol.CancelJob, id, job.NodeID, protocol.JobAck{JobID: id})
	}
	return job, true, nil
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
		job.Status, job.UpdatedAt = protocol.Cancelling, time.Now().UTC()
		if err := hub.store.Save(job); err != nil {
			saveErrors = append(saveErrors, err)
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

func (hub *Hub) serveJobs(w http.ResponseWriter, _ *http.Request) {
	jobs := hub.store.List()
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
	var request protocol.JobRequest
	if err := readJSON(w, r, &request); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if request.Kind != "" && request.Kind != protocol.Command {
		writeError(w, http.StatusBadRequest, "the run endpoint accepts command jobs")
		return
	}
	hub.acceptJob(w, request, "")
}

func (hub *Hub) acceptJob(w http.ResponseWriter, request protocol.JobRequest, fixedNode string) {
	job, status, err := hub.dispatch(request, fixedNode)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, status, publicJob(job))
}

func publicJob(job protocol.JobRecord) protocol.JobRecord {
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
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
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
