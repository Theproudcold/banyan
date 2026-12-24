// Package worker runs commands and reports results to the Hub.
package worker

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/gitsync"
	"banyan/internal/logclean"
	"banyan/internal/metrics"
	"banyan/internal/plugin"
	"banyan/internal/protocol"
	"banyan/internal/tlsutil"
	"banyan/internal/transport"
	"banyan/internal/ws"
)

const (
	initialBackoff   = time.Second
	maxBackoff       = 15 * time.Second
	handshakeTimeout = 10 * time.Second
)

type Worker struct {
	resumeCache       transport.ResumeCache
	cfg               config.Config
	configSaver       func(config.Config) error
	configUpdate      sync.Mutex
	configRevision    uint64
	url               string
	tlsConfig         *tls.Config
	info              protocol.NodeInfo
	collect           func() protocol.NodeMetrics
	interval          time.Duration
	artifacts         *logclean.ArtifactStore
	workspaces        *gitsync.Manager
	plugins           *plugin.Host
	discovery         *capabilityWatcher
	logger            *log.Logger
	transferWorkspace string
	transferRoots     []transferRoot
	transferSlot      chan struct{}

	GUIExclusive sync.Mutex
	mu           sync.Mutex // Protects config, registration, workspace, discovery and job state.
	paused       bool
	restarting   bool
	guiRunning   bool
	active       map[string]activeJob
	pending      map[string]protocol.JobResult
	wake         chan struct{}
	logCh        chan protocol.JobLogPayload
	logConnected atomic.Bool
	logDrops     atomic.Uint64
	connection   atomic.Pointer[ConnectionStatus]
	jobs         sync.WaitGroup
	rpcs         sync.WaitGroup
	heavyRPC     chan struct{}
}

type activeJob struct {
	activity protocol.ProcessActivity
	port     int
	cancel   context.CancelFunc
	gui      bool
	plugin   bool
	agent    string
	rescan   bool
	probe    bool
}

type Option func(*Worker)

func WithLogger(logger *log.Logger) Option {
	return func(worker *Worker) {
		if logger != nil {
			worker.logger = logger
		}
	}
}

// WithConfigSaver persists remote changes before the worker applies them.
func WithConfigSaver(save func(config.Config) error) Option {
	return func(worker *Worker) { worker.configSaver = save }
}

func New(cfg config.Config, options ...Option) (*Worker, error) {
	return newWorker(cfg, false, options...)
}

// NewStdio creates a worker whose connection is established by its caller.
func NewStdio(cfg config.Config, options ...Option) (*Worker, error) {
	return newWorker(cfg, true, options...)
}

func newWorker(cfg config.Config, stdio bool, options ...Option) (*Worker, error) {
	if !stdio && (strings.TrimSpace(cfg.NodeID) == "" || cfg.Token == "") {
		return nil, errors.New("worker node ID and bearer token are required")
	}
	if strings.TrimSpace(cfg.NodeID) == "" {
		return nil, errors.New("worker node ID is required")
	}
	switch cfg.Role {
	case protocol.Workstation, protocol.Runner, protocol.Server:
	default:
		return nil, fmt.Errorf("invalid worker role %q", cfg.Role)
	}
	if cfg.HeartbeatIntervalMS < 1 || cfg.HeartbeatIntervalMS >= 10000 {
		return nil, errors.New("heartbeat interval must be between 1 and 9999 milliseconds")
	}
	if cfg.MaxConcurrentJobs < 0 {
		return nil, errors.New("max_concurrent_jobs must be non-negative")
	}
	if cfg.MaxWorktreesPerRepo < 0 {
		return nil, errors.New("max_worktrees_per_repo must be non-negative")
	}
	for _, root := range cfg.AllowedTransferRoots {
		if strings.TrimSpace(root) == "" {
			return nil, errors.New("allowed_transfer_roots must not contain a blank path")
		}
	}
	if cfg.ArtifactRetentionDays < 0 || cfg.ArtifactMaxBytes < 0 || cfg.BranchRetentionDays < 0 || cfg.MaxBranchesPerRepo < 0 {
		return nil, errors.New("artifact_retention_days, artifact_max_bytes, branch_retention_days and max_branches_per_repo must be non-negative")
	}
	for _, plugin := range cfg.Plugins {
		if plugin.IdleTimeoutSec < 0 {
			return nil, fmt.Errorf("plugin %q: idle_timeout_sec must be non-negative", plugin.Name)
		}
	}
	var address string
	var tlsCfg *tls.Config
	if !stdio {
		var err error
		address, err = workerURL(cfg.HubURL)
		if err != nil {
			return nil, err
		}
		tlsCfg, err = tlsutil.ClientConfig(cfg.TLSCA)
		if err != nil {
			return nil, err
		}
	}
	artifacts, err := logclean.NewArtifactStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	workspaces, err := gitsync.NewManagerWithWorktrees(cfg.WorkspaceRoot, cfg.MaxWorktreesPerRepo)
	if err != nil {
		return nil, err
	}
	workspace, roots, err := configureTransferRoots(cfg.WorkspaceRoot, cfg.AllowedTransferRoots)
	if err != nil {
		return nil, err
	}
	if cfg.MaxOutputBytes <= 0 {
		cfg.MaxOutputBytes = logclean.DefaultMaxOutputBytes
	}
	cfg.MaxOutputBytes = min(cfg.MaxOutputBytes, 1<<20)
	if cfg.CodexBin == "" {
		cfg.CodexBin = "codex"
	}
	cfg = cloneWorkerConfig(cfg)
	info := protocol.NodeInfo{NodeID: cfg.NodeID, OS: runtime.GOOS, Arch: runtime.GOARCH, Role: cfg.Role, Labels: cfg.Labels}
	if !stdio && bridge.ValidPin(cfg.HubPin) {
		info.HardwareFingerprint = hardwareFingerprint(cfg.HubPin, hardwareUUID())
	}
	applyNodeSettings(&info, cfg)
	collector := new(metrics.Collector)
	worker := &Worker{
		cfg: cfg, url: address, tlsConfig: tlsCfg, info: info, collect: collector.Collect,
		configRevision: 1,
		artifacts:      artifacts, workspaces: workspaces,
		transferWorkspace: workspace, transferRoots: roots, transferSlot: make(chan struct{}, 1),
		interval: time.Duration(cfg.HeartbeatIntervalMS) * time.Millisecond,
		active:   make(map[string]activeJob), pending: make(map[string]protocol.JobResult),
		wake:     make(chan struct{}, 1),
		logCh:    make(chan protocol.JobLogPayload, 128),
		heavyRPC: make(chan struct{}, 8),
		logger:   log.New(io.Discard, "", 0),
	}
	worker.discovery = newCapabilityWatcher(worker)
	for _, option := range options {
		option(worker)
	}
	worker.plugins = plugin.New(cfg, artifacts, worker.lockGUI)
	_ = worker.discovery.refresh(context.Background(), false)
	return worker, nil
}

func preferredShells() []string {
	if runtime.GOOS == "windows" {
		return []string{"pwsh", "powershell", "cmd"}
	}
	return []string{"bash", "sh"}
}

func nodeEnvironment(workspace string, roots []transferRoot, codexBin string) *protocol.NodeEnvironment {
	hostname, _ := os.Hostname()
	env := &protocol.NodeEnvironment{WorkspaceRoot: workspace, Hostname: hostname}
	for _, root := range roots {
		if !slices.Contains(env.AllowedTransferRoots, root.declared) {
			env.AllowedTransferRoots = append(env.AllowedTransferRoots, root.declared)
		}
	}
	preferred := preferredShells()
	shells := []string{"zsh", "pwsh"}
	if runtime.GOOS == "windows" {
		shells = []string{"bash"}
	}
	for i, shell := range append(preferred, shells...) {
		if _, err := exec.LookPath(shell); err == nil {
			env.Shells = append(env.Shells, shell)
			if env.DefaultShell == "" && i < len(preferred) {
				env.DefaultShell = shell
			}
		}
	}
	for _, tool := range []string{"git", "go", "node", "npm", "npx", "pnpm", "python", "python3", "uv", "uvx", "docker", "adb", "ego-browser", "java", "javac"} {
		if _, err := exec.LookPath(tool); err == nil {
			env.Tools = append(env.Tools, tool)
		}
	}
	if _, err := exec.LookPath(codexBin); err == nil {
		env.Tools = append(env.Tools, "codex")
	}
	return env
}

func workerURL(base string) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return "", errors.New("invalid hub URL")
	}
	switch u.Scheme {
	case "http", "ws":
		u.Scheme = "ws"
	case "https", "wss":
		u.Scheme = "wss"
	default:
		return "", errors.New("hub URL must use http, https, ws or wss")
	}
	if !strings.HasSuffix(u.Path, "/ws/worker") {
		u = u.JoinPath("ws", "worker")
	}
	return u.String(), nil
}

// Run reconnects until ctx is cancelled. Commands inherit this lifetime.
func (worker *Worker) Run(ctx context.Context) error {
	if worker.url == "" {
		return errors.New("worker has no WebSocket URL, use RunStdio")
	}
	defer worker.jobs.Wait()
	defer worker.plugins.Close()
	defer worker.rpcs.Wait()
	waitMaintenance := worker.startMaintenance(ctx)
	defer waitMaintenance()
	backoff := initialBackoff
	for ctx.Err() == nil {
		target, _, _ := strings.Cut(worker.url, "?")
		worker.logf("dialing %q", target)
		last := worker.ConnectionStatus()
		if last.LastReason != "" {
			last.Retries++
		}
		last.NextRetry = time.Time{}
		worker.connection.Store(&last)
		started := time.Now()
		registered, err := worker.session(ctx)
		if ctx.Err() != nil {
			break
		}
		if registered && time.Since(started) >= maxBackoff {
			backoff = initialBackoff
		}
		reason, delay := reconnectPolicy(err, backoff)
		status := ConnectionStatus{LastReason: reason, Retries: last.Retries}
		if delay == 0 {
			status.Stopped = true
			worker.connection.Store(&status)
			worker.logf("%v, %s, automatic reconnect stopped", err, reason)
			// Keep the supervisor alive until explicitly restarted with new credentials.
			<-ctx.Done()
			break
		}
		status.NextRetry = time.Now().Add(delay)
		worker.connection.Store(&status)
		worker.logf("%v, %s, retrying in %s", err, reason, delay)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
	return ctx.Err()
}

// RunStdio runs one worker session. It owns the streams and closes any that
// implement io.Closer, which must interrupt pending I/O on blocking streams.
func (worker *Worker) RunStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	sessionCtx, cancel := context.WithCancel(ctx)
	defer worker.jobs.Wait()
	defer worker.plugins.Close()
	defer worker.rpcs.Wait()
	defer cancel()

	conn, err := transport.DialStdio(sessionCtx, in, out, func() error {
		var readErr, writeErr error
		if stream, ok := in.(io.Closer); ok {
			readErr = stream.Close()
		}
		if stream, ok := out.(io.Closer); ok {
			writeErr = stream.Close()
		}
		return errors.Join(readErr, writeErr)
	})
	if err != nil {
		return err
	}
	waitMaintenance := worker.startMaintenance(sessionCtx)
	_, err = worker.runSession(sessionCtx, conn)
	cancel()
	waitMaintenance()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
		return nil
	}
	return err
}

func (worker *Worker) startMaintenance(ctx context.Context) func() {
	var maintenance sync.WaitGroup
	maintenance.Go(func() { worker.discovery.run(ctx) })
	maintenance.Go(func() {
		ticker := time.NewTicker(30 * time.Minute)
		defer ticker.Stop()
		for ctx.Err() == nil {
			worker.runMaintenance(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	return maintenance.Wait
}

func (worker *Worker) runMaintenance(ctx context.Context) {
	now := time.Now()
	state := worker.runtimeConfig()
	artifactAge := config.RetentionAge(cmp.Or(state.cfg.ArtifactRetentionDays, 14))
	artifactBytes := cmp.Or(state.cfg.ArtifactMaxBytes, 512<<20)
	worker.mu.Lock()
	protected := make(map[string]struct{}, len(worker.active)+len(worker.pending))
	for id := range worker.active {
		protected[id] = struct{}{}
	}
	for id := range worker.pending {
		protected[id] = struct{}{}
	}
	worker.mu.Unlock()
	// Snapshot protected jobs and prune artifacts outside worker.mu.
	removed, freed, err := worker.artifacts.Prune(now, artifactAge, artifactBytes, protected)
	if removed > 0 {
		worker.logf("pruned %d artifacts (%d bytes)", removed, freed)
	}
	if err != nil {
		worker.logf("could not prune artifacts: %v", err)
	}
	if ctx.Err() != nil {
		return
	}

	branchAge := config.RetentionAge(cmp.Or(state.cfg.BranchRetentionDays, 14))
	maxBranches := cmp.Or(state.cfg.MaxBranchesPerRepo, 20)
	pruned, err := state.workspaces.PruneBranches(ctx, now, branchAge, maxBranches, protected)
	if pruned > 0 {
		worker.logf("pruned %d Git branches", pruned)
	}
	if err != nil && ctx.Err() == nil {
		worker.logf("could not prune Git branches: %v", err)
	}
}

func (worker *Worker) logf(format string, args ...any) {
	message := fmt.Sprintf(format, args...)
	if token := worker.runtimeConfig().cfg.Token; token != "" {
		message = strings.ReplaceAll(message, token, "[redacted]")
	}
	worker.logger.Print(message)
}

func (worker *Worker) session(ctx context.Context) (bool, error) {
	dialCtx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+worker.runtimeConfig().cfg.Token)
	cfg := worker.runtimeConfig().cfg
	var conn *ws.Conn
	var err error
	if cfg.HubPin != "" {
		headers.Set(ws.PathHeader, ws.PathRequest)
		raw, e := bridge.DialWorker(dialCtx, cfg)
		if e != nil {
			cancel()
			return false, e
		}
		conn, err = ws.DialSecure(dialCtx, raw, headers)
	} else {
		conn, err = ws.DialWithTLS(dialCtx, worker.url, headers, worker.tlsConfig)
	}
	cancel()
	if err != nil {
		return false, fmt.Errorf("dial hub: %w", err)
	}
	if cfg.HubPin != "" {
		return worker.runSession(ctx, ws.NewPathConn(conn, ""))
	}
	return worker.runSession(ctx, conn)
}

func (worker *Worker) runSession(ctx context.Context, conn transport.Conn) (bool, error) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	info := worker.sampleRegistration()
	if transport.SupportsBinary(conn) {
		info.Negotiation = protocol.Offer()
	}
	if err := worker.register(conn, info); err != nil {
		return false, fmt.Errorf("send registration: %w", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(handshakeTimeout))
	ack, err := worker.read(conn)
	var state protocol.PauseState
	if err != nil {
		return false, fmt.Errorf("read registration acknowledgement: %w", err)
	}
	if ack.Type != protocol.RegisterAck || json.Unmarshal(ack.Payload, &state) != nil {
		return false, fmt.Errorf("invalid registration acknowledgement (type %q)", ack.Type)
	}
	selected, err := state.Negotiation.Select(transport.SupportsBinary(conn))
	if err != nil || selected.ProtocolVersion != state.ProtocolVersion || selected.ChunkSize != state.ChunkSize {
		return false, protocol.ErrVersion
	}
	worker.applyPause(state)
	connected := worker.ConnectionStatus()
	connected.Connected = true
	worker.connection.Store(&connected)
	signalDiscovery(worker.discovery.probeNow)
	worker.logConnected.Store(true)
	defer worker.logConnected.Store(false)
	worker.logf("registered node %q (role=%s desktop=%t)", info.NodeID, info.Role, info.Metrics.InteractiveDesktopOK)

	rpcCtx, stopRPC := context.WithCancel(ctx)
	defer stopRPC()
	replies := make(chan rpcReply)
	incoming := make(chan protocol.Envelope)
	readFailure := make(chan error, 1)
	done := make(chan struct{})
	link := transport.NewLink(conn, selected, &worker.resumeCache, info.NodeID)
	var loops sync.WaitGroup
	defer func() { stopRPC(); close(done); _ = conn.Close(); loops.Wait() }()
	loops.Go(func() {
		defer conn.Close()
		if err := link.WriteLoop(done, nil); err != nil && ctx.Err() == nil {
			worker.logf("transport writer: %v", err)
		}
	})
	loops.Go(func() {
		defer close(incoming)
		reader := transport.Reader{Link: link}
		defer reader.Release()
		for {
			_ = conn.SetReadDeadline(time.Now().Add(max(45*time.Second, worker.interval*3)))
			envelope, err := reader.Read()
			if err == nil && envelope.NodeID != info.NodeID {
				err = errors.New("received message addressed to a different node")
			}
			if err != nil {
				readFailure <- err
				return
			}
			select {
			case incoming <- envelope:
			case <-done:
				return
			}
		}
	})
	var offers chan protocol.PathOffer
	if path, ok := conn.(*ws.PathConn); ok && state.Paths != nil && state.Paths.Session != "" {
		offers = make(chan protocol.PathOffer, 1)
		offers <- *state.Paths
		loops.Go(func() { worker.improvePath(rpcCtx, path, link, offers, state.Paths.Session) })
	}
	return worker.runRegistered(ctx, rpcCtx, link, info.CapabilityRev, replies, incoming, readFailure, offers)
}

func (worker *Worker) runRegistered(ctx, rpcCtx context.Context, conn *transport.Link, sentRev uint64, replies chan rpcReply, incoming <-chan protocol.Envelope, readFailure <-chan error, offers chan<- protocol.PathOffer) (bool, error) {
	heartbeats := time.NewTicker(worker.interval)
	defer heartbeats.Stop()
	sent := make(map[string]bool)
	var heartbeat time.Time
	var sequence string
	var latency float64
	if err := worker.flush(conn, sent); err != nil {
		return true, fmt.Errorf("send pending results: %w", err)
	}
	for {
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-heartbeats.C:
			sample := worker.sample()
			sample.RTTMillis = latency
			if heartbeat.IsZero() || time.Since(heartbeat) > 10*time.Second {
				heartbeat = time.Now()
				sequence = strconv.FormatInt(heartbeat.UnixNano(), 36)
			}
			stats := conn.Stats()
			stats.Drops += worker.logDrops.Load()
			sample.TransportStats = &stats
			if err := worker.send(conn, protocol.Heartbeat, sequence, sample); err != nil {
				return true, fmt.Errorf("send heartbeat: %w", err)
			}
			if err := worker.flush(conn, sent); err != nil {
				return true, fmt.Errorf("send job results: %w", err)
			}
		case <-worker.wake:
			if err := worker.flush(conn, sent); err != nil {
				return true, fmt.Errorf("send job results: %w", err)
			}
		case <-worker.discovery.changed:
			update := worker.discovery.current()
			if update.CapabilityRev != sentRev {
				if err := worker.send(conn, protocol.NodeUpdate, "", update); err != nil {
					return true, fmt.Errorf("send node update: %w", err)
				}
				sentRev = update.CapabilityRev
			}
		case chunk := <-worker.logCh:
			if err := worker.send(conn, protocol.JobLogChunk, chunk.JobID, chunk); err != nil {
				return true, fmt.Errorf("send live job log: %w", err)
			}
		case reply := <-replies:
			if err := worker.send(conn, reply.kind, reply.id, reply.payload); err != nil {
				return true, fmt.Errorf("send %s result: %w", reply.kind, err)
			}
		case envelope, ok := <-incoming:
			if !ok {
				return true, fmt.Errorf("read hub frame: %w", <-readFailure)
			}
			if envelope.Type == protocol.Heartbeat && !heartbeat.IsZero() && envelope.RequestID == sequence {
				if offers != nil && len(envelope.Payload) > 0 {
					var offer protocol.PathOffer
					if json.Unmarshal(envelope.Payload, &offer) == nil && offer.Session != "" {
						select {
						case offers <- offer:
						default:
						}
					}
				}
				ms := float64(time.Since(heartbeat)) / float64(time.Millisecond)
				if latency > 0 {
					ms = (3*latency + ms) / 4
				}
				latency = ms
				heartbeat = time.Time{}
			}
			if err := worker.receive(ctx, rpcCtx, conn, envelope, replies); err != nil {
				return true, fmt.Errorf("handle hub frame: %w", err)
			}
			if envelope.Type == protocol.JobAckMessage {
				delete(sent, envelope.RequestID)
				if err := worker.flush(conn, sent); err != nil {
					return true, fmt.Errorf("send queued results: %w", err)
				}
			}
		}
	}
}

func (worker *Worker) sample() protocol.NodeMetrics {
	sample := worker.collect()
	worker.mu.Lock()
	defer worker.mu.Unlock()
	sample.ActiveJobs = len(worker.active)
	if len(worker.active) > 0 {
		active := protocol.JobActivity{}
		for id, job := range worker.active {
			if job.activity.Running {
				active[id] = job.activity
			}
		}
		if len(active) > 0 {
			sample.Activity = &active
		}
	}
	sample.GUIBusy = worker.guiRunning
	return sample
}

func (worker *Worker) sampleRegistration() protocol.NodeInfo {
	metrics := worker.collect()
	worker.mu.Lock()
	info := worker.info
	discovery := worker.discovery.snapshot
	info.Capabilities, info.Agents, info.Env, info.CapabilityRev = discovery.Capabilities, discovery.Agents, discovery.Env, discovery.CapabilityRev
	info.Metrics = metrics
	info.Metrics.ActiveJobs = len(worker.active)
	info.Metrics.GUIBusy = worker.guiRunning
	known := make([]string, 0, len(worker.active)+len(worker.pending))
	for id := range worker.active {
		known = append(known, id)
	}
	for id := range worker.pending {
		if _, active := worker.active[id]; !active {
			known = append(known, id)
		}
	}
	worker.mu.Unlock()
	slices.Sort(known)
	info.KnownJobs = &known
	info.Labels = maps.Clone(info.Labels)
	info.Capabilities = slices.Clone(info.Capabilities)
	info.Plugins = slices.Clone(info.Plugins)
	for i := range info.Plugins {
		info.Plugins[i].Capabilities = slices.Clone(info.Plugins[i].Capabilities)
	}
	info.Agents = cloneAgentStatuses(info.Agents)
	if info.Env != nil {
		env := *info.Env
		env.Shells = slices.Clone(env.Shells)
		env.Tools = slices.Clone(env.Tools)
		env.ToolVersions = maps.Clone(env.ToolVersions)
		env.AllowedTransferRoots = slices.Clone(env.AllowedTransferRoots)
		if env.Devices != nil {
			devices := *env.Devices
			devices.GPUs = slices.Clone(devices.GPUs)
			env.Devices = &devices
		}
		info.Env = &env
	}
	return info
}

func (worker *Worker) send(conn *transport.Link, kind protocol.MessageType, id string, payload any) error {
	envelope, err := protocol.NewEnvelope(kind, id, worker.info.NodeID, payload)
	if err != nil {
		return err
	}
	return conn.Send(envelope)
}

func (worker *Worker) register(conn transport.Conn, info protocol.NodeInfo) error {
	envelope, err := protocol.NewEnvelope(protocol.Register, "", info.NodeID, info)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	_ = conn.SetWriteDeadline(time.Now().Add(handshakeTimeout))
	defer conn.SetWriteDeadline(time.Time{})
	return conn.WriteText(raw)
}

func (worker *Worker) read(conn transport.Conn) (protocol.Envelope, error) {
	var envelope protocol.Envelope
	raw, err := conn.ReadText()
	if err == nil {
		err = json.Unmarshal(raw, &envelope)
	}
	if err == nil && envelope.NodeID != worker.runtimeConfig().cfg.NodeID {
		err = errors.New("received message addressed to a different node")
	}
	return envelope, err
}

func (worker *Worker) receive(ctx, rpcCtx context.Context, conn *transport.Link, envelope protocol.Envelope, replies chan<- rpcReply) error {
	switch envelope.Type {
	case protocol.DispatchJob, protocol.PluginCall:
		var request protocol.JobRequest
		if err := json.Unmarshal(envelope.Payload, &request); err != nil ||
			request.JobID != envelope.RequestID || !protocol.ValidJobID(request.JobID) {
			return errors.New("invalid dispatch job")
		}
		worker.start(ctx, request)
		return worker.send(conn, protocol.JobAckMessage, request.JobID, protocol.JobAck{JobID: request.JobID})
	case protocol.CancelJob, protocol.JobAckMessage:
		var ack protocol.JobAck
		if err := json.Unmarshal(envelope.Payload, &ack); err != nil ||
			ack.JobID != envelope.RequestID || !protocol.ValidJobID(ack.JobID) {
			return errors.New("invalid job acknowledgement or cancellation")
		}
		worker.mu.Lock()
		if envelope.Type == protocol.CancelJob {
			worker.cancelLocked(ack.JobID)
		} else {
			delete(worker.pending, ack.JobID)
		}
		worker.mu.Unlock()
	case protocol.KillSwitch:
		var state protocol.PauseState
		if err := json.Unmarshal(envelope.Payload, &state); err != nil {
			return err
		}
		worker.applyPause(state)
	case protocol.ReadArtifact, protocol.SyncRepo, protocol.PluginDiscover, protocol.FetchFiles, protocol.RefreshNode, protocol.ProbeReady,
		protocol.GetNodeConfig, protocol.UpdateNodeConfig:
		worker.rpcs.Go(func() { worker.reply(rpcCtx, envelope, replies) })
	}
	return nil
}

func (worker *Worker) flush(conn *transport.Link, sent map[string]bool) error {
	// Keep space for RPCs and logs even after a long offline interval.
	const resultWindow = 8
	if len(sent) >= resultWindow {
		return nil
	}
	worker.mu.Lock()
	results := make([]protocol.JobResult, 0, min(resultWindow, len(worker.pending)))
	for _, result := range worker.pending {
		if sent[result.JobID] {
			continue
		}
		results = append(results, result)
		if len(results)+len(sent) >= resultWindow {
			break
		}
	}
	worker.mu.Unlock()
	if len(results) > 0 {
		// Each result was queued after its final log chunk. Drain the current
		// queue first so the Hub can close the stream without losing that tail.
		for range len(worker.logCh) {
			chunk := <-worker.logCh
			if err := worker.send(conn, protocol.JobLogChunk, chunk.JobID, chunk); err != nil {
				return err
			}
		}
	}
	for _, result := range results {
		if err := worker.send(conn, protocol.JobResultMessage, result.JobID, result); err != nil {
			return err
		}
		sent[result.JobID] = true
	}
	return nil
}

func (worker *Worker) offerLog(chunk protocol.JobLogPayload) {
	if worker.logConnected.Load() {
		select {
		case worker.logCh <- chunk:
		default:
			worker.logDrops.Add(1)
		}
	}
}

func (worker *Worker) applyPause(state protocol.PauseState) {
	worker.mu.Lock()
	worker.paused = state.GlobalPaused || state.NodePaused
	paused := worker.paused
	for _, id := range state.CancelJobs {
		if protocol.ValidJobID(id) {
			worker.cancelLocked(id)
		}
	}
	if worker.paused {
		for _, active := range worker.active {
			if active.gui || active.plugin {
				active.cancel()
			}
		}
	}
	worker.mu.Unlock()
	worker.plugins.SetPaused(paused)
}

func (worker *Worker) cancelLocked(id string) {
	if active, ok := worker.active[id]; ok {
		active.cancel()
	} else if _, pending := worker.pending[id]; !pending {
		worker.queueLocked(protocol.JobResult{
			JobID: id, Status: protocol.Cancelled, ExitCode: -1, Summary: "job cancelled before execution",
		})
	}
}

func (worker *Worker) queueLocked(result protocol.JobResult) {
	worker.pending[result.JobID] = result
	select {
	case worker.wake <- struct{}{}:
	default:
	}
}

// ReserveRestart prevents a new local job from starting between the idle
// check and shutdown, including when the Hub is running on another machine.
func (worker *Worker) ReserveRestart() (undo func(), ok bool) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if worker.restarting || len(worker.active) > 0 || len(worker.pending) > 0 {
		return nil, false
	}
	worker.restarting = true
	return func() { worker.mu.Lock(); worker.restarting = false; worker.mu.Unlock() }, true
}

func (worker *Worker) start(ctx context.Context, request protocol.JobRequest) {
	request.GUIExclusive = request.GUIExclusive || protocol.RequiresGUI(request.Selector.RequireCaps)
	worker.mu.Lock()
	defer worker.mu.Unlock()
	for _, plugin := range worker.info.Plugins {
		if plugin.Name == request.Selector.RequirePlugin && (plugin.GUIExclusive || protocol.RequiresGUI(plugin.Capabilities)) {
			request.GUIExclusive = true
		}
	}
	agentName := jobAgentName(request)
	if _, active := worker.active[request.JobID]; active {
		return
	}
	if _, pending := worker.pending[request.JobID]; pending {
		return
	}
	if worker.paused || worker.restarting {
		worker.cancelLocked(request.JobID)
		return
	}
	jobCtx, cancel := context.WithCancel(ctx)
	worker.active[request.JobID] = activeJob{
		port:   request.HealthPort,
		cancel: cancel, gui: request.GUIExclusive, plugin: request.Kind == protocol.PluginJob,
		agent: agentName,
	}
	worker.jobs.Go(func() {
		defer cancel()
		result := worker.execute(jobCtx, request)
		worker.mu.Lock()
		active := worker.active[request.JobID]
		delete(worker.active, request.JobID)
		worker.queueLocked(result)
		worker.mu.Unlock()
		if active.probe {
			signalDiscovery(worker.discovery.probeNow)
		} else if active.rescan {
			signalDiscovery(worker.discovery.scanNow)
		}
	})
}
