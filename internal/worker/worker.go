// Package worker runs commands independently of the reverse WebSocket session.
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"banyan/internal/config"
	"banyan/internal/gitsync"
	"banyan/internal/logclean"
	"banyan/internal/metrics"
	"banyan/internal/plugin"
	"banyan/internal/protocol"
	"banyan/internal/ws"
)

const (
	initialBackoff   = time.Second
	maxBackoff       = 15 * time.Second
	handshakeTimeout = 10 * time.Second
	wsWriteTimeout   = 60 * time.Second
)

type Worker struct {
	cfg        config.Config
	url        string
	info       protocol.NodeInfo
	collect    func() protocol.NodeMetrics
	interval   time.Duration
	artifacts  *logclean.ArtifactStore
	workspaces *gitsync.Manager
	plugins    *plugin.Host
	logger     *log.Logger

	GUIExclusive sync.Mutex
	mu           sync.Mutex
	paused       bool
	guiRunning   bool
	active       map[string]activeJob
	pending      map[string]protocol.JobResult
	wake         chan struct{}
	jobs         sync.WaitGroup
}

type activeJob struct {
	cancel context.CancelFunc
	gui    bool
	plugin bool
}

type Option func(*Worker)

func WithLogger(logger *log.Logger) Option {
	return func(worker *Worker) {
		if logger != nil {
			worker.logger = logger
		}
	}
}

func New(cfg config.Config, options ...Option) (*Worker, error) {
	if strings.TrimSpace(cfg.NodeID) == "" || cfg.Token == "" {
		return nil, errors.New("worker node ID and bearer token are required")
	}
	switch cfg.Role {
	case protocol.Workstation, protocol.Runner, protocol.Server:
	default:
		return nil, fmt.Errorf("invalid worker role %q", cfg.Role)
	}
	if cfg.HeartbeatIntervalMS < 1 || cfg.HeartbeatIntervalMS >= 10000 {
		return nil, errors.New("heartbeat interval must be between 1 and 9999 milliseconds")
	}
	address, err := workerURL(cfg.HubURL)
	if err != nil {
		return nil, err
	}
	artifacts, err := logclean.NewArtifactStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	workspaces, err := gitsync.NewManager(cfg.WorkspaceRoot)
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
	info := protocol.NodeInfo{
		NodeID: cfg.NodeID, Name: cfg.NodeName, OS: runtime.GOOS, Arch: runtime.GOARCH,
		Role: cfg.Role, Labels: cfg.Labels,
		WorkstationMaxCPU: cfg.WorkstationMaxCPU, WorkstationMinFreeMemMB: cfg.WorkstationMinFreeMemMB,
	}
	addCaps := func(capabilities []string) {
		for _, capability := range capabilities {
			if !slices.Contains(info.Capabilities, capability) {
				info.Capabilities = append(info.Capabilities, capability)
			}
		}
	}
	addCaps(cfg.Capabilities)
	for _, plugin := range cfg.Plugins {
		if !plugin.Enabled {
			continue
		}
		info.Plugins = append(info.Plugins, protocol.PluginSummary{
			Name: plugin.Name, Capabilities: plugin.Capabilities,
			GUIExclusive: plugin.GUIExclusive, Description: plugin.Description,
		})
		addCaps(plugin.Capabilities)
	}
	collector := new(metrics.Collector)
	worker := &Worker{
		cfg: cfg, url: address, info: info, collect: collector.Collect,
		artifacts: artifacts, workspaces: workspaces,
		interval: time.Duration(cfg.HeartbeatIntervalMS) * time.Millisecond,
		active:   make(map[string]activeJob), pending: make(map[string]protocol.JobResult),
		wake:   make(chan struct{}, 1),
		logger: log.New(io.Discard, "", 0),
	}
	for _, option := range options {
		option(worker)
	}
	worker.plugins = plugin.New(cfg, artifacts, worker.lockGUI)
	return worker, nil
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
	defer worker.jobs.Wait()
	defer worker.plugins.Close()
	backoff := initialBackoff
	for ctx.Err() == nil {
		target, _, _ := strings.Cut(worker.url, "?")
		worker.logf("dialing %q", target)
		registered, err := worker.session(ctx)
		if ctx.Err() != nil {
			break
		}
		if registered {
			backoff = initialBackoff
		}
		worker.logf("%v, retrying in %s", err, backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
	return ctx.Err()
}

func (worker *Worker) logf(format string, args ...any) {
	worker.logger.Print(strings.ReplaceAll(fmt.Sprintf(format, args...), worker.cfg.Token, "[redacted]"))
}

func (worker *Worker) session(ctx context.Context) (bool, error) {
	dialCtx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+worker.cfg.Token)
	conn, err := ws.Dial(dialCtx, worker.url, headers)
	cancel()
	if err != nil {
		return false, fmt.Errorf("dial hub: %w", err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	info := worker.info
	info.Metrics = worker.sample()
	if err := worker.send(conn, protocol.Register, "", info); err != nil {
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
	worker.applyPause(state)
	worker.logf("registered node %q (role=%s desktop=%t)", info.NodeID, info.Role, info.Metrics.InteractiveDesktopOK)

	rpcCtx, stopRPC := context.WithCancel(ctx)
	defer stopRPC()
	replies := make(chan rpcReply)
	incoming := make(chan protocol.Envelope)
	readFailure := make(chan error, 1)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(incoming)
		for {
			_ = conn.SetReadDeadline(time.Now().Add(max(45*time.Second, worker.interval*3)))
			envelope, err := worker.read(conn)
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
	}()

	heartbeats := time.NewTicker(worker.interval)
	defer heartbeats.Stop()
	if err := worker.flush(conn); err != nil {
		return true, fmt.Errorf("send pending results: %w", err)
	}
	for {
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-heartbeats.C:
			if err := worker.send(conn, protocol.Heartbeat, "", worker.sample()); err != nil {
				return true, fmt.Errorf("send heartbeat: %w", err)
			}
			if err := worker.flush(conn); err != nil {
				return true, fmt.Errorf("send job results: %w", err)
			}
		case <-worker.wake:
			if err := worker.flush(conn); err != nil {
				return true, fmt.Errorf("send job results: %w", err)
			}
		case reply := <-replies:
			if err := worker.send(conn, reply.kind, reply.id, reply.payload); err != nil {
				return true, fmt.Errorf("send %s result: %w", reply.kind, err)
			}
		case envelope, ok := <-incoming:
			if !ok {
				return true, fmt.Errorf("read hub frame: %w", <-readFailure)
			}
			if err := worker.receive(ctx, rpcCtx, conn, envelope, replies); err != nil {
				return true, fmt.Errorf("handle hub frame: %w", err)
			}
		}
	}
}

func (worker *Worker) sample() protocol.NodeMetrics {
	sample := worker.collect()
	worker.mu.Lock()
	defer worker.mu.Unlock()
	sample.ActiveJobs = len(worker.active)
	sample.GUIBusy = worker.guiRunning
	return sample
}

func (worker *Worker) send(conn *ws.Conn, kind protocol.MessageType, id string, payload any) error {
	envelope, err := protocol.NewEnvelope(kind, id, worker.info.NodeID, payload)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	timeout := wsWriteTimeout
	if kind == protocol.Register {
		timeout = handshakeTimeout
	}
	_ = conn.SetWriteDeadline(time.Now().Add(timeout))
	defer conn.SetWriteDeadline(time.Time{})
	return conn.WriteText(raw)
}

func (worker *Worker) read(conn *ws.Conn) (protocol.Envelope, error) {
	var envelope protocol.Envelope
	raw, err := conn.ReadText()
	if err == nil {
		err = json.Unmarshal(raw, &envelope)
	}
	if err == nil && envelope.NodeID != worker.info.NodeID {
		err = errors.New("received message addressed to a different node")
	}
	return envelope, err
}

func (worker *Worker) receive(ctx, rpcCtx context.Context, conn *ws.Conn, envelope protocol.Envelope, replies chan<- rpcReply) error {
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
	case protocol.ReadArtifact, protocol.SyncRepo, protocol.PluginDiscover:
		go worker.reply(rpcCtx, envelope, replies)
	}
	return nil
}

func (worker *Worker) flush(conn *ws.Conn) error {
	worker.mu.Lock()
	results := make([]protocol.JobResult, 0, len(worker.pending))
	for _, result := range worker.pending {
		results = append(results, result)
	}
	worker.mu.Unlock()
	for _, result := range results {
		if err := worker.send(conn, protocol.JobResultMessage, result.JobID, result); err != nil {
			return err
		}
	}
	return nil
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

func (worker *Worker) start(ctx context.Context, request protocol.JobRequest) {
	request.GUIExclusive = request.GUIExclusive || protocol.RequiresGUI(request.Selector.RequireCaps)
	for _, plugin := range worker.info.Plugins {
		if plugin.Name == request.Selector.RequirePlugin && (plugin.GUIExclusive || protocol.RequiresGUI(plugin.Capabilities)) {
			request.GUIExclusive = true
		}
	}
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if _, active := worker.active[request.JobID]; active {
		return
	}
	if _, pending := worker.pending[request.JobID]; pending {
		return
	}
	if worker.paused {
		worker.cancelLocked(request.JobID)
		return
	}
	jobCtx, cancel := context.WithCancel(ctx)
	worker.active[request.JobID] = activeJob{cancel: cancel, gui: request.GUIExclusive, plugin: request.Kind == protocol.PluginJob}
	worker.jobs.Go(func() {
		defer cancel()
		result := worker.execute(jobCtx, request)
		worker.mu.Lock()
		delete(worker.active, request.JobID)
		worker.queueLocked(result)
		worker.mu.Unlock()
	})
}
