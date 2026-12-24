package worker

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	agents map[string]config.AgentConfig // Guarded by worker.mu. Published maps are immutable.

	scanInterval, probeInterval time.Duration
	resolveBin                  func(string) (string, bool)
	probeVersion                func(context.Context, string, []string, map[string]string) (string, error)
	probeDevices                func(context.Context) protocol.DeviceCapabilities
	probeTools                  func(context.Context, []string) map[string]string
	toolProbeAt                 time.Time // Guarded by gate.
	toolFingerprint             string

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
	return &capabilityWatcher{
		worker: worker, agents: worker.cfg.EffectiveAgents(),
		scanInterval:  discoveryInterval(worker.cfg.CapabilityScanIntervalSec, time.Minute),
		probeInterval: discoveryInterval(worker.cfg.CapabilityDeepProbeIntervalSec, 5*time.Minute),
		resolveBin:    agent.ResolveBin,
		probeVersion:  agent.ProbeVersionWithEnv,
		probeDevices:  probeDevices,
		probeTools:    probeVersions,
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
		if version != nil || devices != nil {
			worker.discovery.probeTools = func(context.Context, []string) map[string]string { return nil }
		}
	}
}

func WithToolVersionProbe(fn func(context.Context, []string) map[string]string) Option {
	return func(worker *Worker) {
		if fn != nil {
			worker.discovery.probeTools = fn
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

func (watcher *capabilityWatcher) lock(ctx context.Context) error {
	select {
	case watcher.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (watcher *capabilityWatcher) unlock() { <-watcher.gate }

func (watcher *capabilityWatcher) refresh(ctx context.Context, deep bool) error {
	if err := watcher.lock(ctx); err != nil {
		return err
	}
	defer watcher.unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	worker := watcher.worker
	state := worker.runtimeConfig()
	env := nodeEnvironment(state.transferWorkspace, state.transferRoots, cmp.Or(state.agents["codex"].Bin, "codex"))
	previous := watcher.current()
	if previous.Env != nil {
		env.Devices = previous.Env.Devices
		env.ToolVersions = previous.Env.ToolVersions
	}
	watcher.updateToolVersions(ctx, env, deep)
	statuses, fingerprintChanged, err := watcher.scan(ctx, deep, state.agents, env)
	if err != nil {
		return err
	}
	worker.mu.Lock()
	watcher.publishLocked(statuses, env, nil, false)
	worker.mu.Unlock()
	if !deep && fingerprintChanged && previous.CapabilityRev != 0 {
		signalDiscovery(watcher.probeNow)
	}
	return nil
}

// scan runs with gate held. The caller publishes its results under worker.mu.
func (watcher *capabilityWatcher) scan(ctx context.Context, deep bool, agents map[string]config.AgentConfig, env *protocol.NodeEnvironment) ([]protocol.AgentStatus, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	names := slices.Sorted(maps.Keys(agents))
	probes := make([]agentProbeState, len(names))
	statuses := make([]protocol.AgentStatus, len(names))
	fingerprintChanged := false
	for i, name := range names {
		status, binary, auth := watcher.scanAgent(name, agents[name])
		state := watcher.probes[name]
		fingerprintChanged = fingerprintChanged || binary != state.binary || auth != state.auth
		if binary != state.binary {
			state = agentProbeState{binary: binary}
		}
		state.auth = auth
		probes[i], statuses[i] = state, status
	}

	if deep {
		var tasks sync.WaitGroup
		var devices protocol.DeviceCapabilities
		tasks.Go(func() { devices = watcher.probeDevices(ctx) })
		for i, status := range statuses {
			if status.Status == protocol.AgentReady {
				tasks.Go(func() { watcher.checkVersion(ctx, agents[status.Name], status.BinPath, &probes[i]) })
			}
		}
		tasks.Wait()
		devices.GPUs = slices.Clone(devices.GPUs)
		slices.Sort(devices.GPUs)
		env.Devices = &devices
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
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
	return statuses, fingerprintChanged, nil
}

func (watcher *capabilityWatcher) scanAgent(name string, cfg config.AgentConfig) (status protocol.AgentStatus, binary, auth string) {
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

func (watcher *capabilityWatcher) checkVersion(ctx context.Context, cfg config.AgentConfig, bin string, state *agentProbeState) {
	version, err := watcher.probeVersion(ctx, bin, cfg.HealthArgs, cfg.Env)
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

func (watcher *capabilityWatcher) publishLocked(statuses []protocol.AgentStatus, env *protocol.NodeEnvironment, changedAgents map[string]bool, configChanged bool) {
	worker := watcher.worker
	for id, job := range worker.active {
		if changedAgents[job.agent] || job.agent == "" {
			continue
		}
		compare := func(status protocol.AgentStatus, name string) int { return cmp.Compare(status.Name, name) }
		i, found := slices.BinarySearchFunc(statuses, job.agent, compare)
		j, previous := slices.BinarySearchFunc(watcher.snapshot.Agents, job.agent, compare)
		if found && previous && readiness(statuses[i].Status) < readiness(watcher.snapshot.Agents[j].Status) {
			statuses[i] = watcher.snapshot.Agents[j]
			if job.agent == "codex" && watcher.snapshot.Env != nil && slices.Contains(watcher.snapshot.Env.Tools, "codex") && !slices.Contains(env.Tools, "codex") {
				env.Tools = append(env.Tools, "codex")
			}
			job.rescan = true
			worker.active[id] = job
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
		} else {
			caps = slices.DeleteFunc(caps, func(c string) bool { return c == "docker" })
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
		Tools        []string
		Versions     map[string]string
	}{caps, stable, env.Devices, env.Tools, env.ToolVersions})
	hash := sha256.Sum256(raw)
	rev := watcher.snapshot.CapabilityRev
	if configChanged || rev == 0 || hash != watcher.hash {
		watcher.hash = hash
		rev++
		signalDiscovery(watcher.changed)
	}
	watcher.snapshot = protocol.NodeUpdatePayload{Capabilities: caps, Agents: statuses, Env: env, CapabilityRev: rev}
	worker.info.Env = env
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
		bin, found := agent.ResolveBin("docker")
		var err error
		if !found {
			err = exec.ErrNotFound
		} else {
			_, err = agent.ProbeOutputTimeout(ctx, 10*time.Second, bin, []string{"info"}, nil, false)
		}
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
