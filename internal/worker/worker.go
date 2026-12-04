// Package worker runs commands independently of the reverse WebSocket session.
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"lanmesh/internal/config"
	"lanmesh/internal/gitsync"
	"lanmesh/internal/logclean"
	"lanmesh/internal/metrics"
	"lanmesh/internal/protocol"
	"lanmesh/internal/ws"
)

const (
	initialBackoff = time.Second
	maxBackoff     = 15 * time.Second
	ioTimeout      = 5 * time.Second
)

type Worker struct {
	cfg        config.Config
	url        string
	info       protocol.NodeInfo
	collect    func() protocol.NodeMetrics
	interval   time.Duration
	artifacts  *logclean.ArtifactStore
	workspaces *gitsync.Manager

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
}

func New(cfg config.Config) (*Worker, error) {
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
	return &Worker{
		cfg: cfg, url: address, info: info, collect: collector.Collect,
		artifacts: artifacts, workspaces: workspaces,
		interval: time.Duration(cfg.HeartbeatIntervalMS) * time.Millisecond,
		active:   make(map[string]activeJob), pending: make(map[string]protocol.JobResult),
		wake: make(chan struct{}, 1),
	}, nil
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
	backoff := initialBackoff
	for ctx.Err() == nil {
		if worker.session(ctx) {
			backoff = initialBackoff
		}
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

func (worker *Worker) session(ctx context.Context) bool {
	dialCtx, cancel := context.WithTimeout(ctx, ioTimeout)
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+worker.cfg.Token)
	conn, err := ws.Dial(dialCtx, worker.url, headers)
	cancel()
	if err != nil {
		return false
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	info := worker.info
	info.Metrics = worker.sample()
	if worker.send(conn, protocol.Register, "", info) != nil {
		return false
	}
	_ = conn.SetReadDeadline(time.Now().Add(ioTimeout))
	ack, err := worker.read(conn)
	var state protocol.PauseState
	if err != nil || ack.Type != protocol.RegisterAck || json.Unmarshal(ack.Payload, &state) != nil {
		return false
	}
	worker.applyPause(state)

	rpcCtx, stopRPC := context.WithCancel(ctx)
	defer stopRPC()
	replies := make(chan rpcReply)
	incoming := make(chan protocol.Envelope)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(incoming)
		for {
			_ = conn.SetReadDeadline(time.Now().Add(max(25*time.Second, worker.interval*3)))
			envelope, err := worker.read(conn)
			if err != nil {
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
	if worker.flush(conn) != nil {
		return true
	}
	for {
		select {
		case <-ctx.Done():
			return true
		case <-heartbeats.C:
			if worker.send(conn, protocol.Heartbeat, "", worker.sample()) != nil || worker.flush(conn) != nil {
				return true
			}
		case <-worker.wake:
			if worker.flush(conn) != nil {
				return true
			}
		case reply := <-replies:
			if worker.send(conn, reply.kind, reply.id, reply.payload) != nil {
				return true
			}
		case envelope, ok := <-incoming:
			if !ok || worker.receive(ctx, rpcCtx, conn, envelope, replies) != nil {
				return true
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
	_ = conn.SetWriteDeadline(time.Now().Add(ioTimeout))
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
	case protocol.DispatchJob:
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
	case protocol.ReadArtifact, protocol.SyncRepo:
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
	defer worker.mu.Unlock()
	worker.paused = state.GlobalPaused || state.NodePaused
	for _, id := range state.CancelJobs {
		if protocol.ValidJobID(id) {
			worker.cancelLocked(id)
		}
	}
	if worker.paused {
		for _, active := range worker.active {
			if active.gui {
				active.cancel()
			}
		}
	}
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
	worker.active[request.JobID] = activeJob{cancel, request.GUIExclusive}
	worker.jobs.Go(func() {
		defer cancel()
		result := worker.execute(jobCtx, request)
		worker.mu.Lock()
		delete(worker.active, request.JobID)
		worker.queueLocked(result)
		worker.mu.Unlock()
	})
}
