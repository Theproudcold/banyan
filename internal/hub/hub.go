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

	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
	"banyan/internal/sshhost"
	"banyan/internal/transport"
	"banyan/internal/version"
	"banyan/internal/web"
	"banyan/internal/ws"
)

const (
	workerTimeout      = 30 * time.Second
	writeTimeout       = 60 * time.Second
	authLimit          = 20
	authLockout        = 60 * time.Second
	authAttemptTTL     = 10 * authLockout
	maxAuthAttempts    = 4096
	maxJobPayloadBytes = transport.MaxMessageSize - (16 << 10)
	// JSON may need six bytes to encode each byte of stdin.
	maxCommandRequestBytes = 1<<20 + 6*protocol.MaxStdinBytes
)

type Hub struct {
	management        Management
	maintenance       maintenance
	links             map[string]*linkHistory
	resumeCache       transport.ResumeCache
	token             [sha256.Size]byte
	endpoint          *bridge.Endpoint
	bridgeAddr        string
	invites           map[string]bridge.Invite
	sessionsByDevice  map[string]map[*http.Request]context.CancelFunc
	hubName           string
	handler           http.Handler
	store             *JobStore
	tokens            *TokenStore
	sshHosts          *sshhost.Manager
	logger            *log.Logger
	workerTimeout     time.Duration
	pathRetryInterval time.Duration
	now               func() time.Time
	fetchWrite        chan struct{}

	// Serialize each job's Hub side effects with its durable transitions. Store
	// stripes and mu are acquired separately, never while holding each other.
	jobTransitions  [64]sync.Mutex
	nodeTransitions sync.Map // node ID -> *sync.Mutex, for registration and job frames
	pauseMu         sync.Mutex
	tokensMu        sync.Mutex

	mu              sync.Mutex
	pairing         pairState
	authAttempts    map[string]authAttempt
	nodes           map[string]protocol.NodeInfo
	workers         map[string]*peer
	registered      chan struct{} // closed on the next registration, under mu
	inflight        map[string]map[string]bool
	pendingDispatch map[string]protocol.JobRecord
	pendingAuto     map[autoOwnerKey][]storedJob
	connections     map[*workerConnection]struct{}
	waiters         map[string]map[chan struct{}]struct{}
	logStreams      map[string]*jobLogStream
	jobTelemetry    map[string]jobTelemetry
	events          map[chan protocol.ClusterEvent]struct{}
	closedLogs      []string
	globalPaused    bool
	restarting      bool
	closed          bool
	closedCh        chan struct{}
	gcDone          chan struct{}
	workflows       *workflowStore
	router          *residentRouter
	watchdog        *watchdogState
	watchdogDone    chan struct{}
	nodeOfflineAt   map[string]time.Time
}

var _ transport.Conn = (*ws.Conn)(nil)

type workerConnection struct {
	conn       transport.Conn
	credential workerCredential
}

type peer struct {
	nextPaths      time.Time // owned by this registration's receive loop
	conn           transport.Conn
	out            interface{ Send(protocol.Envelope) error }
	done           chan struct{}
	calls          map[string]chan protocol.Envelope
	credential     workerCredential
	configRevision uint64 // Guarded by hub.mu and scoped to this registration.
	overloaded     bool   // Guarded by hub.mu.
}

type authAttempt struct {
	failures    int
	lastFailure time.Time
	lockedUntil time.Time
}

type Status struct {
	ConnectionPath string                 `json:"connection_path,omitempty"`
	Version        string                 `json:"version,omitempty"`
	BridgeRegions  []bridge.RegionStatus  `json:"bridge_regions,omitempty"`
	BridgeReady    bool                   `json:"bridge_ready,omitempty"`
	Access         Access                 `json:"access,omitzero"`
	GlobalDrain    bool                   `json:"global_drain,omitempty"`
	Drained        bool                   `json:"drained,omitempty"`
	HubPin         string                 `json:"hub_pin,omitempty"`
	BridgeAddr     string                 `json:"bridge_addr,omitempty"`
	HubName        string                 `json:"hub_name,omitempty"`
	GlobalPaused   bool                   `json:"global_paused"`
	Nodes          []protocol.NodeInfo    `json:"nodes"`
	DeviceGroups   map[string]DeviceGroup `json:"device_groups"`
	Stats          JobStats               `json:"stats"`
}

type WorkerSelf struct {
	HubName      string             `json:"hub_name"`
	GlobalPaused bool               `json:"global_paused"`
	NodeID       string             `json:"node_id"`
	Node         *protocol.NodeInfo `json:"node"`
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
	watchdog, err := openWatchdog(cfg.DataDir, cfg.Watchdog)
	if err != nil {
		return nil, err
	}
	started := false
	router, err := openRouter(cfg.DataDir, cfg.Router)
	if err != nil {
		watchdog.cancel()
		return nil, fmt.Errorf("initialize router: %w", err)
	}
	defer func() {
		if !started {
			watchdog.cancel()
			router.close()
		}
	}()
	adminDigest := sha256.Sum256([]byte(cfg.Token))
	tokens, err := openTokenStore(cfg.DataDir, cfg.WorkerTokens, adminDigest)
	if err != nil {
		return nil, err
	}
	store, err := OpenJobStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	workflows, err := openWorkflowStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !started {
			workflows.close()
		}
	}()
	hub := &Hub{
		pathRetryInterval: 30 * time.Second,
		management:        Management{Defaults: SettingsFrom(cfg)},
		token:             adminDigest, store: store, tokens: tokens, workflows: workflows, router: router,
		bridgeAddr: cfg.BridgeAddr, hubName: pairHubName(cfg), invites: make(map[string]bridge.Invite), sessionsByDevice: make(map[string]map[*http.Request]context.CancelFunc),
		authAttempts: make(map[string]authAttempt),
		nodes:        make(map[string]protocol.NodeInfo), workers: make(map[string]*peer),
		inflight:        make(map[string]map[string]bool),
		pendingDispatch: make(map[string]protocol.JobRecord), pendingAuto: make(map[autoOwnerKey][]storedJob),
		connections: make(map[*workerConnection]struct{}), globalPaused: cfg.GlobalPaused,
		waiters:      make(map[string]map[chan struct{}]struct{}),
		logStreams:   make(map[string]*jobLogStream),
		jobTelemetry: make(map[string]jobTelemetry),
		events:       make(map[chan protocol.ClusterEvent]struct{}),
		closedCh:     make(chan struct{}), gcDone: make(chan struct{}),
		logger: log.New(io.Discard, "", 0), workerTimeout: workerTimeout,
		now:        time.Now,
		fetchWrite: make(chan struct{}, 1),
		watchdog:   watchdog, watchdogDone: make(chan struct{}), nodeOfflineAt: make(map[string]time.Time),
	}
	for _, option := range options {
		option(hub)
	}
	for _, job := range store.List() {
		if !job.Terminal() {
			hub.trackInflight(job)
			hub.nodeOfflineAt[job.NodeID] = hub.now().UTC()
		}
	}
	maxAge := config.RetentionAge(cmp.Or(cfg.JobRetentionDays, 30))
	maxTerminal := cmp.Or(cfg.MaxStoredJobs, 1000)
	now := time.Now()
	if err := hub.pruneJobs(now, maxAge, maxTerminal); err != nil {
		return nil, fmt.Errorf("prune stored jobs: %w", err)
	}
	if err := hub.pruneWorkflows(now, maxAge, maxTerminal); err != nil {
		return nil, fmt.Errorf("prune stored workflows: %w", err)
	}
	hub.sshHosts, err = sshhost.New(cfg, hub)
	if err != nil {
		return nil, fmt.Errorf("initialize SSH hosts: %w", err)
	}
	mux := http.NewServeMux()
	hub.maintenance, err = openMaintenance(cfg.DataDir)
	if err != nil {
		hub.sshHosts.Close()
		return nil, err
	}
	hub.links = make(map[string]*linkHistory)
	hub.endpoint, err = bridge.NewEndpoint(cfg)
	if err != nil {
		hub.sshHosts.Close()
		return nil, err
	}
	mux.Handle("GET "+bridge.UpgradePath, hub.endpoint)
	mux.HandleFunc("GET "+bridge.PairIdentityPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]string{"hub_pin": hub.endpoint.Pin()})
	})
	mux.HandleFunc("POST /api/invites/claim", hub.claimInvite)
	mux.Handle("GET /{$}", web.Handler())
	mux.HandleFunc("/ws/worker", hub.authWorker)
	mux.HandleFunc("GET /api/worker/self", hub.serveWorkerSelf)
	api := http.NewServeMux()
	api.HandleFunc("GET /api/management/config", hub.manageConfig)
	api.HandleFunc("PATCH /api/management/config", hub.manageConfig)
	api.HandleFunc("GET /api/management/system", hub.manageSystem)
	api.HandleFunc("POST /api/management/system", hub.manageSystem)
	api.HandleFunc("POST /api/maintenance", hub.serveMaintenance)
	api.HandleFunc("POST /api/devices/group", hub.serveDeviceGroup)
	api.HandleFunc("POST /api/invites", hub.createInvite)
	api.HandleFunc("GET /api/status", hub.serveStatus)
	hub.registerSSHHostRoutes(api)
	api.HandleFunc("GET /api/events", hub.serveEvents)
	api.HandleFunc("GET /api/router", hub.serveRouterStatus)
	api.HandleFunc("GET /api/router/threads", hub.serveRouterThreads)
	api.HandleFunc("GET /api/router/thread", hub.serveRouterThread)
	api.HandleFunc("POST /api/router/thread/state", hub.serveRouterThreadState)
	api.HandleFunc("GET /api/triggers", hub.serveTriggers)
	api.HandleFunc("POST /api/triggers", hub.serveTrigger)
	mux.HandleFunc("POST /api/triggers/github", hub.authenticateWebhook(
		cfg.Router.GitHubWebhookSecret, "X-Hub-Signature-256", hub.serveGitHubTrigger))
	mux.HandleFunc("POST /api/triggers/im", hub.authenticateWebhook(
		cfg.Router.IMWebhookSecret, "X-Banyan-Signature-256", hub.serveIMTrigger))
	api.HandleFunc("POST /api/nodes/{id}/refresh", hub.serveRefreshNode)
	api.HandleFunc("DELETE /api/nodes/{id}", hub.removeNode)
	api.HandleFunc("GET /api/nodes/{id}/config", hub.serveGetNodeConfig)
	api.HandleFunc("PUT /api/nodes/{id}/config", hub.serveUpdateNodeConfig)
	api.HandleFunc("GET /api/jobs", hub.serveJobs)
	api.HandleFunc("POST /api/history/redact", hub.serveRedactHistory)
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
	api.HandleFunc("POST /api/files/fetch", hub.serveFetchFiles)
	api.HandleFunc("POST /api/jobs/codex", hub.serveCodex)
	api.HandleFunc("POST /api/jobs/agent", hub.serveAgent)
	api.HandleFunc("POST /api/workflows", hub.serveStartWorkflow)
	api.HandleFunc("GET /api/workflows", hub.serveWorkflows)
	api.HandleFunc("GET /api/workflows/{id}", hub.serveWorkflow)
	api.HandleFunc("GET /api/workflows/{id}/wait", hub.serveWorkflowWait)
	api.HandleFunc("POST /api/workflows/{id}/cancel", hub.serveWorkflowCancel)
	api.HandleFunc("GET /api/watchdog", hub.serveWatchdog)
	api.HandleFunc("POST /api/watchdog/scan", hub.serveWatchdogScan)
	api.HandleFunc("POST /api/watchdog/alerts/{id}/ack", hub.serveWatchdogAck)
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
	hub.endpoint.Start(cfg, mux, hub.pairedDevice)
	go hub.runJobGC(maxAge, maxTerminal)
	if watchdog.status.Enabled {
		go hub.runWatchdog()
	} else {
		close(hub.watchdogDone)
	}
	started = true
	hub.sshHosts.Start()
	if router.enabled && len(router.schedules) > 0 {
		router.runs.Go(hub.runRouterSchedules)
	}
	return hub, nil
}

func (hub *Hub) pruneJobs(now time.Time, maxAge time.Duration, maxTerminal int) error {
	pruned, err := hub.store.Prune(now, maxAge, maxTerminal)
	if pruned > 0 {
		hub.logger.Printf("pruned %d stored jobs", pruned)
	}
	return err
}

func (hub *Hub) pruneWorkflows(now time.Time, maxAge time.Duration, maxTerminal int) error {
	pruned, err := hub.workflows.Prune(now, maxAge, maxTerminal)
	if pruned > 0 {
		hub.logger.Printf("pruned %d stored workflows", pruned)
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
				lockedExpired := !attempt.lockedUntil.IsZero() && !now.Before(attempt.lockedUntil)
				idleExpired := attempt.lockedUntil.IsZero() && !attempt.lastFailure.IsZero() && now.Sub(attempt.lastFailure) > authAttemptTTL
				if lockedExpired || idleExpired {
					delete(hub.authAttempts, ip)
				}
			}
			hub.mu.Unlock()
			if err := hub.pruneJobs(now, maxAge, maxTerminal); err != nil {
				hub.logger.Printf("could not prune stored jobs: %v", err)
			}
			if err := hub.pruneWorkflows(now, maxAge, maxTerminal); err != nil {
				hub.logger.Printf("could not prune stored workflows: %v", err)
			}
		}
	}
}

func (hub *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hub.handler.ServeHTTP(w, r)
}

// Close releases worker connections, which are outside http.Server shutdown.
func (hub *Hub) Close() {
	if hub.endpoint != nil {
		hub.endpoint.Stop()
	}
	if hub.router != nil {
		hub.router.close()
	}
	hub.stopWatchdog()
	if hub.workflows != nil {
		hub.workflows.close()
	}
	if hub.sshHosts != nil {
		hub.sshHosts.Close()
	}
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
		for subscriber := range hub.events {
			close(subscriber)
			delete(hub.events, subscriber)
		}
		for worker := range hub.connections {
			closeWithCode(worker.conn, ws.CloseMaintenance)
		}
	}
	hub.mu.Unlock()
	<-hub.gcDone
}

// Avoid blocking the Hub lock on a slow WebSocket writer.
func closeWithCode(conn transport.Conn, code uint16) {
	if socket, ok := conn.(interface{ WriteCloseCode(uint16) error }); ok {
		go func() {
			timer := time.AfterFunc(250*time.Millisecond, func() { _ = conn.Close() })
			defer timer.Stop()
			_ = socket.WriteCloseCode(code)
			_ = conn.Close()
		}()
		return
	}
	_ = conn.Close()
}

func (hub *Hub) IsNodeOnline(nodeID string) bool {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return hub.nodes[nodeID].Online
}

func (hub *Hub) notifyJobLocked(id string) {
	for ch := range hub.waiters[id] {
		close(ch)
	}
	delete(hub.waiters, id)
}

func (hub *Hub) waitJob(ctx context.Context, id string) (protocol.JobRecord, bool, error) {
	return hub.waitJobTransition(ctx, id, false)
}

func (hub *Hub) waitJobTransition(ctx context.Context, id string, followRetry bool) (protocol.JobRecord, bool, error) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	for {
		job, ok := hub.store.Get(id)
		if !ok || job.Terminal() || hub.closed || (followRetry && hub.watchdogReplacementLocked(id) != "") {
			return hub.withJobTelemetryLocked(job), ok, nil
		}
		if err := ctx.Err(); err != nil {
			return hub.withJobTelemetryLocked(job), true, err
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

func (hub *Hub) pairedDevice(pin string) bool {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	for _, token := range hub.tokens.issued {
		if pin != "" && token.DevicePin == pin {
			return true
		}
	}
	return false
}

func (hub *Hub) authAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if cred, ok := hub.authenticate(w, r, false); ok {
			hub.authorizeDevice(w, r, cred, next)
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
	if status == http.StatusOK && credential.DevicePin != "" && (bridge.Path(r) == "" || bridge.PeerPin(r.TLS) != credential.DevicePin) {
		status = http.StatusUnauthorized
	}
	if path := bridge.Path(r); status == http.StatusOK && (path == "bridge" || path == "p2p") && credential.DevicePin == "" {
		status = http.StatusUnauthorized
	}
	if status == http.StatusUnauthorized && credential.nodeID != "" && isNodeConfigRequest(r) {
		writeError(w, http.StatusForbidden, "node configuration requires an admin token")
		return workerCredential{}, false
	}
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
	now := hub.now()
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
	if credential, ok := hub.tokens.match(digest); ok {
		isWorker := credential.Scope == "" || credential.Scope == PairScopeWorker
		if allowWorker == isWorker {
			delete(hub.authAttempts, ip)
			return credential, http.StatusOK
		}
		// Valid worker credentials cannot consume the IP's authentication budget.
		return credential, http.StatusUnauthorized
	}
	attempt.failures++
	attempt.lastFailure = now
	if _, exists := hub.authAttempts[ip]; !exists && len(hub.authAttempts) >= maxAuthAttempts {
		hub.pruneAuthAttemptsLocked(now)
	}
	if attempt.failures >= authLimit {
		attempt.lockedUntil = now.Add(authLockout)
		hub.authAttempts[ip] = attempt
		return workerCredential{}, http.StatusTooManyRequests
	}
	hub.authAttempts[ip] = attempt
	return workerCredential{}, http.StatusUnauthorized
}

func (hub *Hub) pruneAuthAttemptsLocked(now time.Time) {
	for key, entry := range hub.authAttempts {
		lockedExpired := !entry.lockedUntil.IsZero() && !now.Before(entry.lockedUntil)
		idleExpired := !entry.lastFailure.IsZero() && now.Sub(entry.lastFailure) > authAttemptTTL
		if lockedExpired || idleExpired {
			delete(hub.authAttempts, key)
		}
	}
	if len(hub.authAttempts) < maxAuthAttempts {
		return
	}
	var victim string
	var victimLocked bool
	var victimTime time.Time
	for key, entry := range hub.authAttempts {
		locked := now.Before(entry.lockedUntil)
		if victim == "" || (victimLocked && !locked) || (victimLocked == locked && entry.lastFailure.Before(victimTime)) {
			victim, victimLocked, victimTime = key, locked, entry.lastFailure
		}
	}
	if victim != "" {
		delete(hub.authAttempts, victim)
	}
}

func (hub *Hub) serveWorker(w http.ResponseWriter, r *http.Request, credential workerCredential) {
	pathHeader := r.Header.Get(ws.PathHeader)
	if pathHeader != "" && pathHeader != ws.PathRequest {
		hub.attachPath(w, r, credential, pathHeader)
		return
	}
	conn, err := ws.Upgrade(w, r)
	if err != nil {
		return
	}
	var stream transport.Conn = conn
	if pathHeader == ws.PathRequest && credential.DevicePin != "" && bridge.Path(r) == "bridge" {
		stream = ws.NewPathConn(conn, rand.Text())
	}
	_ = hub.serveWorkerConn(r.Context(), stream, r.RemoteAddr, pairClientIP(r.RemoteAddr), credential)
}

// AttachTrustedWorker serves a connection authenticated outside the Hub and
// takes ownership of it. The worker must register with the exact expected ID.
func (hub *Hub) AttachTrustedWorker(ctx context.Context, conn transport.Conn, expectedNodeID, remoteAddr string) error {
	if strings.TrimSpace(expectedNodeID) == "" {
		_ = conn.Close()
		return errors.New("expected worker node ID is required")
	}
	err := hub.serveWorkerConn(ctx, conn, "trusted worker "+expectedNodeID, pairClientIP(remoteAddr), workerCredential{
		nodeID: expectedNodeID, trusted: true,
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	select {
	case <-hub.closedCh:
		return nil
	default:
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
}

func (hub *Hub) serveWorkerConn(ctx context.Context, conn transport.Conn, remoteLabel, remoteAddr string, credential workerCredential) error {
	defer conn.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	hub.logger.Printf("worker connection from %q", remoteLabel)
	tracked := &workerConnection{conn: conn, credential: credential}
	hub.mu.Lock()
	if hub.closed || !hub.tokens.accepts(credential) {
		hub.mu.Unlock()
		return errors.New("worker connection no longer accepted")
	}
	hub.connections[tracked] = struct{}{}
	hub.mu.Unlock()
	defer func() {
		hub.mu.Lock()
		delete(hub.connections, tracked)
		hub.mu.Unlock()
	}()

	_ = conn.SetReadDeadline(time.Now().Add(hub.workerTimeout))
	envelope, err := readEnvelope(conn)
	if err != nil {
		return fmt.Errorf("read worker registration: %w", err)
	}
	var node protocol.NodeInfo
	if envelope.Type != protocol.Register ||
		json.Unmarshal(envelope.Payload, &node) != nil ||
		strings.TrimSpace(node.NodeID) == "" || envelope.NodeID != node.NodeID || node.MaxConcurrentJobs < 0 {
		return errors.New("invalid worker registration")
	}
	if credential.nodeID != "" && node.NodeID != credential.nodeID {
		return fmt.Errorf("worker node ID %q does not match expected ID %q", node.NodeID, credential.nodeID)
	}
	switch node.Role {
	case protocol.Workstation, protocol.Runner, protocol.Server:
	default:
		return fmt.Errorf("invalid worker role %q", node.Role)
	}
	node.RemoteAddr = remoteAddr
	node.Network = protocol.NetworkMetrics{Path: connectionPath(ctx, credential, remoteAddr), Region: bridge.Region(ctx), PunchFailure: bridge.PunchFailure(ctx)}
	_, node.Network.AutoRetry = conn.(*ws.PathConn)
	node.Draining, node.Drained, node.NodeDrain = false, false, false
	node.TransportStats = nil
	node.Negotiation, err = node.Negotiation.Select(transport.SupportsBinary(conn))
	if err != nil {
		if socket, ok := conn.(interface{ WriteCloseCode(uint16) error }); ok {
			_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
			_ = socket.WriteCloseCode(ws.CloseIncompatible)
		}
		return err
	}
	link := transport.NewLink(conn, node.Negotiation, &hub.resumeCache, fmt.Sprintf("%s/%t/%x", node.NodeID, credential.trusted, credential.digest))
	worker := hub.register(conn, node, credential, link)
	if worker == nil {
		return errors.New("worker registration rejected")
	}
	names := make([]string, 0, len(node.Plugins))
	for _, plugin := range node.Plugins {
		names = append(names, plugin.Name)
	}
	hub.logger.Printf("worker registered node=%q role=%s desktop=%t warning=%q plugins=%q", node.NodeID, node.Role, node.Metrics.InteractiveDesktopOK, node.Metrics.DesktopWarning, names)
	defer hub.logger.Printf("worker disconnected node=%q", node.NodeID)
	defer hub.disconnect(node.NodeID, worker)
	reader := transport.Reader{Link: link}
	defer reader.Release()
	for {
		envelope, err := reader.Read()
		if err != nil {
			return fmt.Errorf("read worker frame: %w", err)
		}
		if envelope.NodeID != node.NodeID || !hub.receive(node.NodeID, worker, envelope) {
			return errors.New("invalid worker frame")
		}
	}
}

func (hub *Hub) register(conn transport.Conn, node protocol.NodeInfo, credential workerCredential, link *transport.Link) *peer {
	var paths *protocol.PathOffer
	if c, ok := conn.(*ws.PathConn); ok && hub.endpoint != nil {
		paths = hub.endpoint.Paths(c.Session())
	}
	transition := hub.nodeTransition(node.NodeID)
	transition.Lock()
	defer transition.Unlock()

	hub.mu.Lock()
	// Revocation may race with a registration frame already read from the socket.
	accepted := !hub.closed && hub.acceptsNodeLocked(node.NodeID, credential)
	hub.mu.Unlock()
	if !accepted {
		return nil
	}
	var reconciled []protocol.JobRecord
	var err error
	if node.KnownJobs != nil {
		reconciled, err = hub.reconcileOrphans(node.NodeID, *node.KnownJobs)
		node.KnownJobs = nil
	}
	if err == nil {
		hub.ensureHardwareFingerprint(node.NodeID, node.HardwareFingerprint, credential)
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	for _, job := range reconciled {
		hub.finishTerminalJobLocked(job)
	}
	if err != nil || hub.closed || !hub.acceptsNodeLocked(node.NodeID, credential) {
		return nil
	}
	_ = hub.applyIdentityLocked(&node, credential)
	resume := hub.store.activeFor(node.NodeID, hub.inflight[node.NodeID])
	worker := &peer{
		conn: conn, out: link, done: make(chan struct{}),
		calls: make(map[string]chan protocol.Envelope), credential: credential,
	}
	if old := hub.workers[node.NodeID]; old != nil {
		closeWithCode(old.conn, ws.CloseReplaced)
	}
	node.Online, node.LastSeen = true, time.Now().UTC()
	hub.recordConnectLocked(node.NodeID)
	_ = conn.SetReadDeadline(node.LastSeen.Add(hub.workerTimeout))
	node.Paused = hub.nodes[node.NodeID].Paused
	hub.nodes[node.NodeID], hub.workers[node.NodeID] = node, worker
	if hub.registered != nil {
		close(hub.registered)
		hub.registered = nil
	}
	delete(hub.nodeOfflineAt, node.NodeID)
	hub.publishEventLocked(protocol.ClusterEvent{Type: "node.online", NodeID: node.NodeID, CapabilityRev: node.CapabilityRev})
	state := protocol.PauseState{Negotiation: node.Negotiation, GlobalPaused: hub.globalPaused, NodePaused: node.Paused, Paths: paths}
	worker.nextPaths = time.Now().Add(hub.pathRetryInterval)
	for _, job := range resume {
		if job.NodeID == node.NodeID && job.Status == protocol.Cancelling {
			state.CancelJobs = append(state.CancelJobs, job.JobID)
		}
	}
	// Replay only commands whose execution had not been acknowledged.
	replay := slices.DeleteFunc(resume, func(job protocol.JobRecord) bool {
		_, pending := hub.pendingDispatch[job.JobID]
		return pending || job.Status != protocol.Dispatched
	})
	link.ReserveReplay(len(replay))
	go worker.writeLoop(node.NodeID, state, replay, link)
	return worker
}

func (hub *Hub) nodeTransition(id string) *sync.Mutex {
	if lock, ok := hub.nodeTransitions.Load(id); ok {
		return lock.(*sync.Mutex)
	}
	lock, _ := hub.nodeTransitions.LoadOrStore(id, new(sync.Mutex))
	return lock.(*sync.Mutex)
}

// Registration holds the node transition lock while reconciling, so mutable
// job frames from an older connection cannot race with its orphan snapshot.
func (hub *Hub) reconcileOrphans(nodeID string, knownJobs []string) ([]protocol.JobRecord, error) {
	known := make(map[string]struct{}, len(knownJobs))
	for _, id := range knownJobs {
		if protocol.ValidJobID(id) {
			known[id] = struct{}{}
		}
	}
	var reconciled []protocol.JobRecord
	defer func() {
		if len(reconciled) > 0 {
			hub.logger.Printf("reconciled %d orphaned jobs for node=%q", len(reconciled), nodeID)
		}
	}()
	hub.mu.Lock()
	active := hub.store.activeFor(nodeID, hub.inflight[nodeID])
	hub.mu.Unlock()
	for _, job := range active {
		if _, ok := known[job.JobID]; ok || job.NodeID != nodeID ||
			(job.Status != protocol.Running && job.Status != protocol.Cancelling) {
			continue
		}
		stripe := &hub.jobTransitions[jobStripe(job.JobID)]
		stripe.Lock()
		hub.mu.Lock()
		telemetry := hub.jobTelemetry[job.JobID]
		now := hub.now().UTC()
		hub.mu.Unlock()
		updated, _, changed, err := hub.store.Update(job.JobID, func(current protocol.JobRecord) (protocol.JobRecord, bool) {
			if current.NodeID != nodeID {
				return current, false
			}
			switch current.Status {
			case protocol.Running:
				current.Status, current.FailureKind, current.Summary = protocol.Failed, protocol.FailureTransport, "worker restarted before job completed"
			case protocol.Cancelling:
				current.Status, current.Summary = protocol.Cancelled, "job cancelled while worker was disconnected or restarted"
			default:
				return current, false
			}
			current.ExitCode = -1
			return prepareTerminalJob(current, now, telemetry), true
		})
		stripe.Unlock()
		if err != nil {
			hub.logger.Printf("could not reconcile orphaned job %q for node=%q: %v", job.JobID, nodeID, err)
			return reconciled, err
		}
		if changed {
			reconciled = append(reconciled, updated)
		}
	}
	return reconciled, nil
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
		if hub.nodeOfflineAt != nil {
			hub.nodeOfflineAt[id] = hub.now().UTC()
		}
		hub.publishEventLocked(protocol.ClusterEvent{Type: "node.offline", NodeID: id, CapabilityRev: node.CapabilityRev})
	}
}

func readEnvelope(conn transport.Conn) (protocol.Envelope, error) {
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
	worker.enqueue(envelope)
}

func (worker *peer) enqueue(envelope protocol.Envelope) {
	if worker.overloaded {
		return
	}
	if worker.out.Send(envelope) != nil {
		worker.overloaded = true
		closeWithCode(worker.conn, ws.CloseOverload)
	}
}

func jobEnvelope(nodeID string, request protocol.JobRequest) (protocol.Envelope, error) {
	kind := protocol.DispatchJob
	if request.Kind == protocol.PluginJob {
		kind = protocol.PluginCall
	}
	return protocol.NewEnvelope(kind, request.JobID, nodeID, request)
}

func (worker *peer) writeLoop(nodeID string, state protocol.PauseState, replay []protocol.JobRecord, link *transport.Link) {
	defer worker.conn.Close()
	ack, err := protocol.NewEnvelope(protocol.RegisterAck, "", nodeID, state)
	if err != nil || worker.writeEnvelope(ack) != nil {
		return
	}
	slices.SortFunc(replay, compareJobs)
	_ = link.WriteLoop(worker.done, func() (protocol.Envelope, bool, error) {
		if len(replay) == 0 {
			replay = nil
			return protocol.Envelope{}, false, nil
		}
		i := len(replay) - 1
		envelope, err := jobEnvelope(nodeID, replay[i].Request)
		replay[i] = protocol.JobRecord{}
		replay = replay[:i]
		return envelope, true, err
	})
}

func (worker *peer) writeEnvelope(envelope protocol.Envelope) error {
	raw, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	_ = worker.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	defer worker.conn.SetWriteDeadline(time.Time{})
	return worker.conn.WriteText(raw)
}

func (hub *Hub) receive(id string, worker *peer, envelope protocol.Envelope) bool {
	var metrics protocol.NodeMetrics
	var offer *protocol.PathOffer
	var failure string
	var update *protocol.NodeUpdatePayload
	var chunk protocol.JobLogPayload
	var rawLogLen uint64
	var cleanLogChunk string
	switch envelope.Type {
	case protocol.Heartbeat:
		if json.Unmarshal(envelope.Payload, &metrics) != nil {
			return false
		}
		if c, ok := worker.conn.(*ws.PathConn); ok && !c.Switched() && time.Now().After(worker.nextPaths) {
			worker.nextPaths = time.Now().Add(hub.pathRetryInterval)
			offer = hub.endpoint.Paths(c.Session())
		}
	case protocol.PathFailure:
		if _, ok := worker.conn.(*ws.PathConn); !ok || json.Unmarshal(envelope.Payload, &failure) != nil || !validPathFailure(failure) {
			return false
		}
	case protocol.NodeUpdate:
		if json.Unmarshal(envelope.Payload, &update) != nil || update == nil {
			return false
		}
	case protocol.JobAckMessage:
		var ack protocol.JobAck
		if json.Unmarshal(envelope.Payload, &ack) != nil || ack.JobID != envelope.RequestID {
			return false
		}
		return hub.receiveJobTransition(id, worker, ack.JobID, nil)
	case protocol.JobResultMessage:
		var result protocol.JobResult
		if json.Unmarshal(envelope.Payload, &result) != nil || result.JobID != envelope.RequestID || !result.Terminal() {
			return false
		}
		result.Ready, result.ReadyPort, result.MatchedLine, result.LiveTail = nil, 0, "", ""
		return hub.receiveJobTransition(id, worker, result.JobID, &result)
	case protocol.JobLogChunk:
		if json.Unmarshal(envelope.Payload, &chunk) != nil || chunk.JobID != envelope.RequestID ||
			!protocol.ValidJobID(chunk.JobID) || len(chunk.Chunk) == 0 || len(chunk.Chunk) > protocol.MaxJobLogChunkBytes ||
			(chunk.Stream != "" && chunk.Stream != "stdout" && chunk.Stream != "stderr") {
			return false
		}
		rawLogLen = uint64(len(chunk.Chunk))
		cleanLogChunk = logclean.Limit(logclean.Redact(chunk.Chunk), maxJobLogBytes)
		transition := hub.nodeTransition(id)
		transition.Lock()
		defer transition.Unlock()
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.workers[id] != worker || envelope.Type == "" {
		return false
	}
	node := hub.nodes[id]
	switch envelope.Type {
	case protocol.Heartbeat:
		hub.activityLocked(id, metrics.Activity)
		metrics.Activity = nil
		node.Metrics = metrics
		worker.send(protocol.Heartbeat, envelope.RequestID, id, offer)
	case protocol.PathFailure:
		if node.Network.Path == "bridge" {
			node.Network.PunchFailure = failure
		}
	case protocol.NodeUpdate:
		hub.applyNodeUpdateLocked(&node, *update)
	case protocol.JobLogChunk:
		if job, ok := hub.store.Get(chunk.JobID); ok && job.NodeID == id && !job.Terminal() && !hub.closed {
			telemetry := hub.jobTelemetry[chunk.JobID]
			telemetry.lastOutputAt = hub.now().UTC()
			telemetry.outputBytes += rawLogLen
			hub.jobTelemetry[chunk.JobID] = telemetry
			chunk.Chunk = cleanLogChunk
			hub.jobLogLocked(chunk.JobID).append(chunk)
		}
	case protocol.SyncResult, protocol.ArtifactResult, protocol.PluginResult, protocol.FetchFilesResult, protocol.RefreshNodeResult, protocol.ProbeReadyResult,
		protocol.NodeConfigResult, protocol.UpdateNodeConfigResult:
		if response := worker.calls[envelope.RequestID]; response != nil {
			delete(worker.calls, envelope.RequestID)
			response <- envelope
		}
	}
	hub.touchWorkerLocked(id, worker, node)
	return true
}

func (hub *Hub) receiveJobTransition(id string, worker *peer, jobID string, result *protocol.JobResult) bool {
	transition := hub.nodeTransition(id)
	transition.Lock()
	defer transition.Unlock()
	stripe := &hub.jobTransitions[jobStripe(jobID)]
	stripe.Lock()
	defer stripe.Unlock()

	hub.mu.Lock()
	if hub.workers[id] != worker || hub.closed {
		hub.mu.Unlock()
		return false
	}
	now := hub.now().UTC()
	telemetry := hub.jobTelemetry[jobID]
	net := hub.nodes[id].Network
	hub.mu.Unlock()

	job, ok, changed, err := hub.store.Update(jobID, func(job protocol.JobRecord) (protocol.JobRecord, bool) {
		if job.NodeID != id || job.Terminal() {
			return job, false
		}
		if result != nil {
			res := *result
			res.NormalizeOutcome()
			if res.Status == protocol.Failed && res.FailureKind == "" {
				if res.ExitCode > 0 {
					res.FailureKind = protocol.FailureExitCode
				} else {
					res.FailureKind = protocol.FailureExecError
				}
			}
			job.JobResult = res
			job.DeliveryPath = cmp.Or(net.Path, job.DeliveryPath)
			job.DeliveryRegion = cmp.Or(net.Region, job.DeliveryRegion)
			job.Request.Payload = nil
			return prepareTerminalJob(job, now, telemetry), true
		}
		if job.Status != protocol.Dispatched {
			return job, false
		}
		job.Status, job.UpdatedAt, job.StartedAt = protocol.Running, now, now
		job.DeliveryPath = cmp.Or(net.Path, job.DeliveryPath)
		job.DeliveryRegion = cmp.Or(net.Region, job.DeliveryRegion)
		if job.ArtifactID == "" && protocol.HasJobLog(job.Request.Kind) {
			job.ArtifactID = job.JobID
		}
		return job, true
	})
	if err != nil {
		return false
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	// Publish a committed transition even if the connection disappeared during the write.
	if changed {
		if job.Terminal() {
			hub.finishTerminalJobLocked(job)
		} else {
			hub.jobChangedLocked(job)
		}
	}
	if hub.workers[id] != worker || hub.closed {
		return false
	}
	if result != nil && ok && job.NodeID == id {
		worker.send(protocol.JobAckMessage, jobID, id, protocol.JobAck{JobID: jobID})
	}
	hub.touchWorkerLocked(id, worker, hub.nodes[id])
	return true
}

func (hub *Hub) touchWorkerLocked(id string, worker *peer, node protocol.NodeInfo) {
	node.LastSeen = time.Now().UTC()
	hub.nodes[id] = node
	_ = worker.conn.SetReadDeadline(node.LastSeen.Add(hub.workerTimeout))
}

func (hub *Hub) statusNodesLocked() []protocol.NodeInfo {
	nodes := hub.nodeList()
	for i := range nodes {
		nodes[i].Paused = nodes[i].Paused || hub.globalPaused
	}
	return nodes
}

func (hub *Hub) Status() Status {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	nodes := hub.statusNodesLocked()
	result := Status{Version: version.Version, HubName: hub.hubName, GlobalPaused: hub.globalPaused, Nodes: nodes, Stats: hub.store.Stats(), GlobalDrain: hub.maintenance.Global, BridgeAddr: hub.bridgeAddr}
	result.Drained = result.GlobalDrain && len(hub.inflight) == 0 && !slices.ContainsFunc(nodes, func(n protocol.NodeInfo) bool { return !n.Drained })
	result.Nodes, result.DeviceGroups = hub.groupDevicesLocked(nodes)
	if hub.endpoint != nil {
		result.HubPin = hub.endpoint.Pin()
		result.BridgeRegions = hub.endpoint.Status()
		result.BridgeReady = hub.endpoint.Ready()
	}
	return result
}

func (hub *Hub) serveWorkerSelf(w http.ResponseWriter, r *http.Request) {
	credential, ok := hub.authenticate(w, r, true)
	if !ok {
		return
	}
	hub.mu.Lock()
	if !hub.tokens.accepts(credential) {
		hub.mu.Unlock()
		writeError(w, http.StatusUnauthorized, "valid bearer token required")
		return
	}
	result := WorkerSelf{HubName: hub.hubName, GlobalPaused: hub.globalPaused, NodeID: credential.nodeID}
	if node, exists := hub.nodes[credential.nodeID]; credential.nodeID != "" && exists {
		node.Paused = node.Paused || hub.globalPaused
		node = hub.enrichLocked(node)
		result.Node = &node
	}
	hub.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, result)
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
		nodes = append(nodes, hub.enrichLocked(node))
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

func (hub *Hub) untrackInflight(job protocol.JobRecord) bool {
	jobs := hub.inflight[job.NodeID]
	if _, tracked := jobs[job.JobID]; !tracked {
		return false
	}
	delete(jobs, job.JobID)
	if len(jobs) == 0 {
		delete(hub.inflight, job.NodeID)
	}
	return true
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
	if !node.Online {
		node.Metrics.ActiveJobs = 0
		node.Metrics.GUIBusy = false
	}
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
	return hub.dispatchWithRetry(request, fixedNode, session, retrySpec{})
}

func (hub *Hub) dispatchWithRetry(request protocol.JobRequest, fixedNode string, session sessionInput, retry retrySpec) (protocol.JobRecord, int, error) {
	if err := request.WatchOptions.Validate(); err != nil {
		return protocol.JobRecord{}, http.StatusBadRequest, err
	}
	if request.Kind == "" {
		request.Kind = protocol.Command
	}
	switch request.Kind {
	case protocol.Command:
		if strings.TrimSpace(request.Command) == "" {
			return protocol.JobRecord{}, http.StatusBadRequest, errors.New("a command job with an executable is required")
		}
	case protocol.SyncRepoJob, protocol.Pipeline, protocol.RemoteCodex, protocol.RemoteAgent, protocol.PluginJob, protocol.TransferFilesJob:
	default:
		return protocol.JobRecord{}, http.StatusBadRequest, fmt.Errorf("unsupported job kind %q", request.Kind)
	}
	if len(request.Payload) > maxJobPayloadBytes {
		return protocol.JobRecord{}, http.StatusRequestEntityTooLarge, errors.New("snapshot exceeds the 64 MiB worker transport limit")
	}
	id := requestID()
	stripe := &hub.jobTransitions[jobStripe(id)]
	stripe.Lock()
	defer stripe.Unlock()
	hub.mu.Lock()
	if hub.globalPaused || hub.closed {
		hub.mu.Unlock()
		return protocol.JobRecord{}, http.StatusConflict, errPaused
	}
	nodes := hub.schedulingNodes()
	selector := request.Selector
	if fixedNode != "" {
		_, ok := hub.nodes[fixedNode]
		if !ok {
			hub.mu.Unlock()
			return protocol.JobRecord{}, http.StatusConflict, errUnknownNode
		}
		selector.TargetNode = fixedNode
	}
	if selector.InputBytes == 0 {
		selector.InputBytes = uint64(len(request.Payload) + len(request.Stdin))
	}
	hub.predictLocked(nodes, selector, request.Kind, request.GUIExclusive)
	node, err := selectNode(nodes, selector, request.GUIExclusive)
	if err != nil {
		hub.mu.Unlock()
		return protocol.JobRecord{}, http.StatusConflict, err
	}
	request.GUIExclusive = nodeRequiresGUI(node, selector, request.GUIExclusive)
	request.JobID = id
	now := hub.now().UTC()
	session.ThreadRef = cmp.Or(session.ThreadRef, protocol.CleanSessionText(request.ThreadRef, 128))
	request.ThreadRef = session.ThreadRef
	if retry.lineageRetries == 0 {
		session = hub.assignSessionLocked(id, now, session)
	}
	job := protocol.JobRecord{
		JobResult:      protocol.JobResult{JobID: id, Status: protocol.Dispatched},
		NodeID:         node.NodeID,
		DeliveryPath:   node.Network.Path,
		DeliveryRegion: node.Network.Region,
		Request:        request, CreatedAt: now, UpdatedAt: now,
		Session: &session.JobSession,
	}
	pending := storedJob{JobRecord: job, sessionMetadata: session.sessionMetadata}
	hub.trackInflight(job)
	hub.pendingDispatch[id] = job
	hub.addPendingAutoLocked(pending)
	hub.mu.Unlock()

	envelope, err := jobEnvelope(node.NodeID, request)
	if err == nil {
		err = hub.store.save(job, session.sessionMetadata)
	}

	hub.mu.Lock()
	defer hub.mu.Unlock()
	delete(hub.pendingDispatch, id)
	hub.removePendingAutoLocked(pending)
	if err != nil {
		hub.untrackInflight(job)
		return protocol.JobRecord{}, http.StatusInternalServerError, err
	}
	hub.rememberRetryLocked(job, session, retry)
	hub.jobChangedLocked(job)
	if worker := hub.workers[node.NodeID]; worker != nil && !hub.closed {
		envelope.Timestamp = time.Now().UTC()
		worker.enqueue(envelope)
	}
	return job, http.StatusAccepted, nil
}

func requestID() string {
	var nonce [16]byte
	rand.Read(nonce[:])
	return hex.EncodeToString(nonce[:])
}

func (hub *Hub) cancel(id string) (protocol.JobRecord, bool, error) {
	job, ok, _, err := hub.cancelJob(id, true)
	return job, ok, err
}

func (hub *Hub) cancelJob(id string, notifyWorker bool) (protocol.JobRecord, bool, bool, error) {
	stripe := &hub.jobTransitions[jobStripe(id)]
	stripe.Lock()
	defer stripe.Unlock()
	hub.mu.Lock()
	now := hub.now().UTC()
	hub.mu.Unlock()
	job, ok, changed, err := hub.store.Update(id, func(job protocol.JobRecord) (protocol.JobRecord, bool) {
		if job.Terminal() || job.Status == protocol.Cancelling {
			return job, false
		}
		job.Status, job.UpdatedAt = protocol.Cancelling, now
		return job, true
	})
	if err != nil || !ok {
		return job, ok, changed, err
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if changed {
		hub.jobChangedLocked(job)
	}
	if worker := hub.workers[job.NodeID]; notifyWorker && !job.Terminal() && worker != nil && !hub.closed {
		worker.send(protocol.CancelJob, id, job.NodeID, protocol.JobAck{JobID: id})
	}
	return hub.withJobTelemetryLocked(job), ok, changed, nil
}

func (hub *Hub) SetGlobalPaused(paused bool) error {
	hub.pauseMu.Lock()
	defer hub.pauseMu.Unlock()
	hub.mu.Lock()
	hub.globalPaused = paused
	jobs := hub.pauseJobsLocked("")
	hub.mu.Unlock()
	return hub.broadcastPause("", jobs)
}

func (hub *Hub) SetNodePaused(nodeID string, paused bool) error {
	hub.pauseMu.Lock()
	defer hub.pauseMu.Unlock()
	hub.mu.Lock()
	node, ok := hub.nodes[nodeID]
	if !ok || nodeID == "" {
		hub.mu.Unlock()
		return errUnknownNode
	}
	node.Paused = paused
	hub.nodes[nodeID] = node
	jobs := hub.pauseJobsLocked(nodeID)
	hub.mu.Unlock()
	return hub.broadcastPause(nodeID, jobs)
}

func (hub *Hub) pauseJobsLocked(onlyNode string) []string {
	var ids []string
	candidate := func(job protocol.JobRecord) bool {
		return (job.Request.GUIExclusive || job.Request.Kind == protocol.PluginJob) && !job.Terminal() && job.Status != protocol.Cancelling &&
			(onlyNode == "" || job.NodeID == onlyNode) && (hub.globalPaused || hub.nodes[job.NodeID].Paused)
	}
	for _, job := range hub.store.Active() {
		if _, pending := hub.pendingDispatch[job.JobID]; !pending && candidate(job) {
			ids = append(ids, job.JobID)
		}
	}
	// A dispatch admitted before the pause may still be persisting its record.
	for id, job := range hub.pendingDispatch {
		if candidate(job) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (hub *Hub) broadcastPause(onlyNode string, jobs []string) error {
	var saveErrors []error
	cancelled := make(map[string][]string)
	for _, id := range jobs {
		if job, ok, _, err := hub.cancelJob(id, false); err != nil {
			saveErrors = append(saveErrors, err)
		} else if ok && !job.Terminal() {
			cancelled[job.NodeID] = append(cancelled[job.NodeID], id)
		}
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	for id, worker := range hub.workers {
		if onlyNode == "" || onlyNode == id {
			worker.send(protocol.KillSwitch, "", id, protocol.PauseState{
				GlobalPaused: hub.globalPaused, NodePaused: hub.nodes[id].Paused, CancelJobs: cancelled[id],
			})
		}
	}
	return errors.Join(saveErrors...)
}

func (hub *Hub) serveStatus(w http.ResponseWriter, r *http.Request) {
	status := hub.Status()
	status.ConnectionPath = connectionPath(r.Context(), workerCredential{}, pairClientIP(r.RemoteAddr))
	status.Access, _ = r.Context().Value(accessKey{}).(Access)
	writeJSON(w, http.StatusOK, status)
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
	var jobs []protocol.JobRecord
	if filterSession {
		matches := hub.store.jobsBySession(sessionID)
		jobs = make([]protocol.JobRecord, len(matches))
		for i, job := range matches {
			jobs[i] = job.JobRecord
		}
		// Keep the jobs endpoint's job-ID tie break for identical creation times.
		slices.SortFunc(jobs, compareJobs)
	} else {
		jobs = hub.store.List()
	}
	filterNode, filterStatus := query.Has("node_id"), query.Has("status")
	if filterNode || filterStatus {
		jobs = slices.DeleteFunc(jobs, func(job protocol.JobRecord) bool {
			return (filterNode && job.NodeID != nodeID) || (filterStatus && job.Status != status)
		})
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(len(jobs)))
	jobs = jobs[min(offset, len(jobs)):]
	if limit > 0 {
		jobs = jobs[:min(limit, len(jobs))]
	}
	hub.mu.Lock()
	for i := range jobs {
		if !jobs[i].Terminal() {
			jobs[i] = hub.withJobTelemetryLocked(jobs[i])
		}
	}
	hub.mu.Unlock()
	for i := range jobs {
		jobs[i] = publicJob(jobs[i])
	}
	writeJSON(w, http.StatusOK, jobs)
}

func (hub *Hub) serveJob(w http.ResponseWriter, r *http.Request) {
	job, ok := hub.jobWithTelemetry(r.PathValue("id"))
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
	request.Payload = nil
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
	if a, ok := r.Context().Value(accessKey{}).(Access); ok && a.Scope == "operator" && a.Target != "*" {
		if target := request.Selector.TargetNode; target != "" && target != protocol.Auto && target != a.Target {
			writeError(w, 403, "operator target denied")
			return
		}
		job, status, err := hub.dispatchWithRetry(request, a.Target, session, retrySpec{pinnedNode: a.Target})
		if err != nil {
			writeError(w, status, err.Error())
			return
		}
		writeJSON(w, status, publicJob(job))
		return
	}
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
	return cleanJob(job)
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
