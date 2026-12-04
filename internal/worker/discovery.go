package worker

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"banyan/internal/agent"
	"banyan/internal/config"
	"banyan/internal/protocol"
)

type capabilityWatcher struct {
	worker *Worker
	agents map[string]config.AgentConfig
	names  []string

	scanInterval, probeInterval time.Duration
	resolveBin                  func(string) (string, bool)
	probeVersion                func(context.Context, string, []string, map[string]string) (string, error)
	probeDevices                func(context.Context) protocol.DeviceCapabilities

	gate     chan struct{} // Serializes periodic scans and refresh RPCs.
	scanNow  chan struct{}
	probeNow chan struct{}
	changed  chan struct{}
	probes   map[string]agentProbeState // Guarded by gate.
	snapshot protocol.NodeUpdatePayload // Guarded by worker.mu.
	hash     [sha256.Size]byte          // Guarded by worker.mu.
}

type agentProbeState struct {
	binary   string
	auth     string
	version  string
	status   string
	detail   string
	timeouts int
}

func newCapabilityWatcher(worker *Worker) *capabilityWatcher {
	agents := worker.cfg.EffectiveAgents()
	names := make([]string, 0, len(agents))
	for name := range agents {
		names = append(names, name)
	}
	slices.Sort(names)
	return &capabilityWatcher{
		worker: worker, agents: agents, names: names,
		scanInterval:  discoveryInterval(worker.cfg.CapabilityScanIntervalSec, time.Minute),
		probeInterval: discoveryInterval(worker.cfg.CapabilityDeepProbeIntervalSec, 5*time.Minute),
		resolveBin:    agent.ResolveBin,
		probeVersion:  agent.ProbeVersionWithEnv,
		probeDevices:  probeDevices,
		gate:          make(chan struct{}, 1),
		scanNow:       make(chan struct{}, 1),
		probeNow:      make(chan struct{}, 1),
		changed:       make(chan struct{}, 1),
	}
}

func discoveryInterval(seconds int, fallback time.Duration) time.Duration {
	if seconds <= 0 {
		return fallback
	}
	return time.Duration(min(int64(seconds), math.MaxInt64/int64(time.Second))) * time.Second
}

func WithCapabilityIntervals(scan, deep time.Duration) Option {
	return func(worker *Worker) {
		if scan > 0 {
			worker.discovery.scanInterval = scan
		}
		if deep > 0 {
			worker.discovery.probeInterval = deep
		}
	}
}

func WithCapabilityProbes(
	version func(context.Context, string, []string, map[string]string) (string, error),
	devices func(context.Context) protocol.DeviceCapabilities,
) Option {
	return func(worker *Worker) {
		if version != nil {
			worker.discovery.probeVersion = version
		}
		if devices != nil {
			worker.discovery.probeDevices = devices
		}
	}
}

func signalDiscovery(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (watcher *capabilityWatcher) run(ctx context.Context) {
	scan := time.NewTicker(watcher.scanInterval)
	deep := time.NewTicker(watcher.probeInterval)
	defer scan.Stop()
	defer deep.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-scan.C:
			_ = watcher.refresh(ctx, false)
		case <-watcher.scanNow:
			_ = watcher.refresh(ctx, false)
		case <-deep.C:
			_ = watcher.refresh(ctx, true)
		case <-watcher.probeNow:
			_ = watcher.refresh(ctx, true)
		}
	}
}

func (watcher *capabilityWatcher) current() protocol.NodeUpdatePayload {
	watcher.worker.mu.Lock()
	defer watcher.worker.mu.Unlock()
	return watcher.snapshot
}

func (watcher *capabilityWatcher) refresh(ctx context.Context, deep bool) error {
	select {
	case watcher.gate <- struct{}{}:
		defer func() { <-watcher.gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	probes := make([]agentProbeState, len(watcher.names))
	statuses := make([]protocol.AgentStatus, len(watcher.names))
	fingerprintChanged := false
	for i, name := range watcher.names {
		status, binary, auth := watcher.scanAgent(name)
		state := watcher.probes[name]
		fingerprintChanged = fingerprintChanged || binary != state.binary || auth != state.auth
		if binary != state.binary {
			state = agentProbeState{binary: binary}
		}
		state.auth = auth
		probes[i], statuses[i] = state, status
	}

	previous := watcher.current()
	initialEnv := *watcher.worker.info.Env
	env := &initialEnv
	if previous.Env != nil {
		worker := watcher.worker
		env = nodeEnvironment(worker.transferWorkspace, worker.transferRoots, worker.cfg.CodexBin)
		env.Devices = previous.Env.Devices
	}
	if deep {
		var tasks sync.WaitGroup
		var devices protocol.DeviceCapabilities
		tasks.Go(func() { devices = watcher.probeDevices(ctx) })
		for i, status := range statuses {
			if status.Status == protocol.AgentReady {
				tasks.Go(func() { watcher.checkVersion(ctx, status, &probes[i]) })
			}
		}
		tasks.Wait()
		devices.GPUs = slices.Clone(devices.GPUs)
		slices.Sort(devices.GPUs)
		env.Devices = &devices
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if watcher.probes == nil {
		watcher.probes = make(map[string]agentProbeState, len(probes))
	}
	for i, state := range probes {
		status := &statuses[i]
		watcher.probes[status.Name] = state
		status.Version = state.version
		if state.status != "" {
			status.Status, status.Detail = state.status, state.detail
		}
	}
	watcher.publish(statuses, env)
	if !deep && fingerprintChanged && previous.CapabilityRev != 0 {
		signalDiscovery(watcher.probeNow)
	}
	return nil
}

func (watcher *capabilityWatcher) scanAgent(name string) (status protocol.AgentStatus, binary, auth string) {
	cfg := watcher.agents[name]
	status = protocol.AgentStatus{
		Name: name, Adapter: cfg.Adapter, Status: protocol.AgentUnavailable,
		AuthStatus: protocol.AuthUnknown, CheckedAt: time.Now().UTC(),
	}
	if cfg.Enabled != nil {
		status.Enabled = *cfg.Enabled
		if !status.Enabled {
			status.Detail = "disabled by configuration"
			return status, "", ""
		}
	}
	adapter, ok := agent.Lookup(cfg.Adapter)
	if !ok {
		status.Detail = "unknown agent adapter"
		return status, "", ""
	}
	path, found := watcher.resolveBin(cmp.Or(cfg.Bin, adapter.DefaultBin()))
	status.AuthStatus, status.Detail, auth = agent.InspectAuth(cfg.Adapter, cfg.Env)
	if !found {
		status.Detail = "agent executable not found"
		return status, "", auth
	}
	status.Enabled, status.Status, status.BinPath = true, protocol.AgentReady, path
	binary = path
	if info, err := os.Stat(path); err == nil {
		binary = fmt.Sprintf("%q %d %d %d", path, info.Size(), info.ModTime().UnixNano(), info.Mode())
	}
	return status, binary, auth
}

func (watcher *capabilityWatcher) checkVersion(ctx context.Context, status protocol.AgentStatus, state *agentProbeState) {
	cfg := watcher.agents[status.Name]
	version, err := watcher.probeVersion(ctx, status.BinPath, cfg.HealthArgs, cfg.Env)
	switch {
	case err == nil:
		state.version = version
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist), errors.Is(err, os.ErrPermission):
		state.status, state.detail = protocol.AgentUnavailable, "agent executable could not be started"
		state.timeouts, state.version = 0, ""
		return
	case errors.Is(err, context.DeadlineExceeded):
		state.timeouts = min(state.timeouts+1, 2)
		if state.timeouts == 2 {
			state.status, state.detail = protocol.AgentDegraded, "version probe repeatedly timed out"
		}
		return
	}
	// Some runnable launchers don't implement --version.
	state.status, state.detail, state.timeouts = "", "", 0
}

func readiness(status string) int {
	switch status {
	case protocol.AgentReady:
		return 2
	case protocol.AgentDegraded:
		return 1
	default:
		return 0
	}
}

func (watcher *capabilityWatcher) publish(statuses []protocol.AgentStatus, env *protocol.NodeEnvironment) {
	worker := watcher.worker
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if len(watcher.snapshot.Agents) == len(statuses) {
		for id, job := range worker.active {
			i, found := slices.BinarySearch(watcher.names, job.agent)
			if found && readiness(statuses[i].Status) < readiness(watcher.snapshot.Agents[i].Status) {
				statuses[i] = watcher.snapshot.Agents[i]
				job.rescan = true
				worker.active[id] = job
			}
		}
	}

	caps := slices.Clone(worker.info.Capabilities)
	add := func(capability string) {
		if !slices.Contains(caps, capability) {
			caps = append(caps, capability)
		}
	}
	for _, status := range statuses {
		if status.Enabled && status.Status == protocol.AgentReady {
			add("agent:" + status.Name)
			if status.Name == "codex" {
				add("codex")
			}
		}
	}
	if devices := env.Devices; devices != nil {
		if devices.DockerReady {
			add("docker")
		}
		if devices.ADBAuthorized > 0 {
			add("mobile")
		}
		if devices.GPUAvailable {
			add("gpu")
		}
	}

	stable := slices.Clone(statuses)
	for i := range stable {
		stable[i].CheckedAt = time.Time{}
	}
	raw, _ := json.Marshal(struct {
		Capabilities []string
		Agents       []protocol.AgentStatus
		Devices      *protocol.DeviceCapabilities
	}{caps, stable, env.Devices})
	hash := sha256.Sum256(raw)
	rev := watcher.snapshot.CapabilityRev
	if rev == 0 || hash != watcher.hash {
		watcher.hash = hash
		rev++
		signalDiscovery(watcher.changed)
	}
	watcher.snapshot = protocol.NodeUpdatePayload{Capabilities: caps, Agents: statuses, Env: env, CapabilityRev: rev}
}

func probeDevices(ctx context.Context) protocol.DeviceCapabilities {
	run := func(bin string, args ...string) (string, error) {
		bin, found := agent.ResolveBin(bin)
		if !found {
			return "", exec.ErrNotFound
		}
		return agent.ProbeOutput(ctx, bin, args, nil, false)
	}
	var devices protocol.DeviceCapabilities
	var tasks sync.WaitGroup
	tasks.Go(func() {
		_, err := run("docker", "info")
		devices.DockerReady = err == nil
		switch {
		case errors.Is(err, exec.ErrNotFound):
			devices.DockerDetail = "docker executable not found"
		case errors.Is(err, context.DeadlineExceeded):
			devices.DockerDetail = "docker info timed out"
		case err != nil:
			devices.DockerDetail = "docker info failed"
		}
	})
	tasks.Go(func() {
		if output, err := run("adb", "devices"); err == nil {
			devices.ADBAuthorized, devices.ADBUnauthorized = adbDeviceCounts(output)
		}
	})
	tasks.Go(func() {
		if output, err := run("nvidia-smi", "--query-gpu=name", "--format=csv,noheader"); err == nil {
			for line := range strings.SplitSeq(output, "\n") {
				if name := strings.TrimSpace(line); name != "" {
					devices.GPUs = append(devices.GPUs, name)
				}
			}
			devices.GPUAvailable = len(devices.GPUs) > 0
		}
	})
	tasks.Wait()
	return devices
}

func adbDeviceCounts(output string) (authorized, unauthorized int) {
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch fields[1] {
		case "device":
			authorized++
		case "unauthorized":
			unauthorized++
		}
	}
	return authorized, unauthorized
}
