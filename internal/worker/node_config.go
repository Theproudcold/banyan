package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"

	"banyan/internal/agent"
	"banyan/internal/config"
	"banyan/internal/gitsync"
	"banyan/internal/protocol"
)

type runtimeConfig struct {
	cfg               config.Config
	workspaces        *gitsync.Manager
	transferWorkspace string
	transferRoots     []transferRoot
	agents            map[string]config.AgentConfig
}

// Keep the worker's runtime collections independent of callers and the saver.
func cloneWorkerConfig(cfg config.Config) config.Config {
	cfg.Labels = maps.Clone(cfg.Labels)
	cfg.Capabilities = slices.Clone(cfg.Capabilities)
	cfg.AllowedTransferRoots = slices.Clone(cfg.AllowedTransferRoots)
	cfg.CodexArgs = slices.Clone(cfg.CodexArgs)
	cfg.Plugins = slices.Clone(cfg.Plugins)
	for i, plugin := range cfg.Plugins {
		cfg.Plugins[i] = plugin.Clone()
	}
	cfg.Agents = maps.Clone(cfg.Agents)
	for name, entry := range cfg.Agents {
		entry.Enabled = cloneBool(entry.Enabled)
		entry.Args = slices.Clone(entry.Args)
		entry.Env = maps.Clone(entry.Env)
		entry.HealthArgs = slices.Clone(entry.HealthArgs)
		entry.SandboxArgs = maps.Clone(entry.SandboxArgs)
		for mode, args := range entry.SandboxArgs {
			entry.SandboxArgs[mode] = slices.Clone(args)
		}
		cfg.Agents[name] = entry
	}
	return cfg
}

// Runtime settings are published together. Jobs can keep using the settings they captured.
func (worker *Worker) runtimeConfig() runtimeConfig {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	state := runtimeConfig{
		cfg: worker.cfg, workspaces: worker.workspaces,
		transferWorkspace: worker.transferWorkspace, transferRoots: worker.transferRoots,
	}
	if worker.discovery != nil {
		state.agents = worker.discovery.agents
	}
	return state
}

func applyNodeSettings(info *protocol.NodeInfo, cfg config.Config) {
	info.Name, info.MaxConcurrentJobs = cfg.NodeName, cfg.MaxConcurrentJobs
	info.WorkstationMaxCPU, info.WorkstationMinFreeMemMB = cfg.WorkstationMaxCPU, cfg.WorkstationMinFreeMemMB
	info.Plugins, info.Capabilities = nil, nil
	addCaps := func(capabilities []string) {
		for _, capability := range capabilities {
			if !slices.Contains(info.Capabilities, capability) {
				info.Capabilities = append(info.Capabilities, capability)
			}
		}
	}
	addCaps(cfg.Capabilities)
	for _, plugin := range cfg.Plugins {
		if plugin.Enabled {
			info.Plugins = append(info.Plugins, protocol.PluginSummary{
				Name: plugin.Name, Capabilities: slices.Clone(plugin.Capabilities),
				GUIExclusive: plugin.GUIExclusive, Description: plugin.Description,
			})
			addCaps(plugin.Capabilities)
		}
	}
}

func (worker *Worker) GetNodeConfig(ctx context.Context, request protocol.GetNodeConfigRequest) protocol.NodeConfigSnapshot {
	worker.mu.Lock()
	cfg, info, revision := worker.cfg, worker.info, worker.configRevision
	agents, statuses := worker.discovery.agents, worker.discovery.snapshot.Agents
	worker.mu.Unlock()

	settings := make(map[string]protocol.NodeAgentSetting, len(agents))
	for name := range agents {
		entry := cfg.Agents[name]
		settings[name] = protocol.NodeAgentSetting{Enabled: cloneBool(entry.Enabled), Bin: entry.Bin, Args: slices.Clone(entry.Args)}
	}
	codex := agents["codex"]
	result := protocol.NodeConfigSnapshot{
		NodeID: cfg.NodeID, NodeName: cfg.NodeName, OS: info.OS, Arch: info.Arch, Role: cfg.Role,
		WorkspaceRoot: cfg.WorkspaceRoot, MaxConcurrentJobs: cfg.MaxConcurrentJobs,
		WorkstationMaxCPU: cfg.WorkstationMaxCPU, WorkstationMinFreeMemMB: cfg.WorkstationMinFreeMemMB,
		CodexBin: cmp.Or(codex.Bin, "codex"), CodexArgs: slices.Clone(codex.Args), Agents: settings,
		Plugins: config.ListPluginSettings(info.OS, cfg.Plugins), AgentStatuses: cloneAgentStatuses(statuses),
		Writable: worker.configSaver != nil, ConfigRevision: revision, PluginManagement: true,
	}
	if request.IncludeTools {
		result.Tools = probeNodeTools(ctx, result.CodexBin, cfg.Plugins)
	}
	return result
}

func cloneBool(value *bool) *bool {
	if value == nil {
		return nil
	}
	return new(*value)
}

func cloneAgentStatuses(statuses []protocol.AgentStatus) []protocol.AgentStatus {
	statuses = slices.Clone(statuses)
	for i := range statuses {
		statuses[i].Models = slices.Clone(statuses[i].Models)
	}
	return statuses
}

func (worker *Worker) UpdateNodeConfig(ctx context.Context, request protocol.UpdateNodeConfigRequest) protocol.UpdateNodeConfigResponse {
	worker.configUpdate.Lock()
	defer worker.configUpdate.Unlock()
	state := worker.runtimeConfig()
	response := protocol.UpdateNodeConfigResponse{NodeID: state.cfg.NodeID}
	changed, err := worker.updateNodeConfig(ctx, state, request)
	if err != nil {
		response.Error = err.Error()
		return response
	}
	response.Changed, response.Reloaded = changed, changed
	response.Config = new(worker.GetNodeConfig(ctx, protocol.GetNodeConfigRequest{}))
	response.Node = new(worker.sampleRegistration())
	return response
}

func (worker *Worker) updateNodeConfig(ctx context.Context, state runtimeConfig, request protocol.UpdateNodeConfigRequest) (bool, error) {
	worker.mu.Lock()
	goos := worker.info.OS
	worker.mu.Unlock()
	next, err := patchNodeConfig(state.cfg, goos, request)
	if err != nil || reflect.DeepEqual(state.cfg, next) {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if next.WorkspaceRoot != state.cfg.WorkspaceRoot {
		state.workspaces, err = gitsync.NewManagerWithWorktrees(next.WorkspaceRoot, next.MaxWorktreesPerRepo)
		if err != nil {
			return false, fmt.Errorf("workspace_root: %w", err)
		}
		state.transferWorkspace, state.transferRoots, err = configureTransferRoots(next.WorkspaceRoot, next.AllowedTransferRoots)
		if err != nil {
			return false, err
		}
	}

	watcher := worker.discovery
	if err := watcher.lock(ctx); err != nil {
		return false, err
	}
	defer watcher.unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if worker.configSaver != nil {
		if err := worker.configSaver(cloneWorkerConfig(next)); err != nil {
			return false, fmt.Errorf("save node configuration: %w", err)
		}
	}

	agents := next.EffectiveAgents()
	changedAgents := make(map[string]bool)
	for name, previous := range state.agents {
		if !reflect.DeepEqual(previous, agents[name]) {
			delete(watcher.probes, name)
			changedAgents[name] = true
		}
	}
	env := nodeEnvironment(state.transferWorkspace, state.transferRoots, cmp.Or(agents["codex"].Bin, "codex"))
	if previous := watcher.current().Env; previous != nil {
		env.Devices = previous.Devices
		env.ToolVersions = previous.ToolVersions
	}
	// Finish applying a saved update even if its request disconnects during the write.
	statuses, fingerprintChanged, _ := watcher.scan(context.WithoutCancel(ctx), false, agents, env)
	worker.mu.Lock()
	worker.cfg = next
	worker.configRevision++
	worker.workspaces = state.workspaces
	worker.transferWorkspace, worker.transferRoots = state.transferWorkspace, state.transferRoots
	applyNodeSettings(&worker.info, next)
	watcher.agents = agents
	watcher.publishLocked(statuses, env, changedAgents, true)
	worker.mu.Unlock()
	worker.plugins.Reconcile(next)
	if fingerprintChanged {
		signalDiscovery(watcher.probeNow)
	}
	return true, nil
}

func patchNodeConfig(cfg config.Config, goos string, request protocol.UpdateNodeConfigRequest) (config.Config, error) {
	if request.NodeName != nil {
		cfg.NodeName = strings.TrimSpace(*request.NodeName)
		if cfg.NodeName == "" {
			return cfg, errors.New("node_name must not be blank")
		}
	}
	if request.WorkspaceRoot != nil {
		cfg.WorkspaceRoot = strings.TrimSpace(*request.WorkspaceRoot)
		if cfg.WorkspaceRoot == "" {
			return cfg, errors.New("workspace_root must not be blank")
		}
	}
	if request.MaxConcurrentJobs != nil {
		cfg.MaxConcurrentJobs = *request.MaxConcurrentJobs
		if cfg.MaxConcurrentJobs < 0 {
			return cfg, errors.New("max_concurrent_jobs must be non-negative")
		}
	}
	if request.WorkstationMaxCPU != nil {
		cfg.WorkstationMaxCPU = *request.WorkstationMaxCPU
		if math.IsNaN(cfg.WorkstationMaxCPU) || cfg.WorkstationMaxCPU < 0 || cfg.WorkstationMaxCPU > 100 {
			return cfg, errors.New("workstation_max_cpu must be between 0 and 100")
		}
	}
	if request.WorkstationMinFreeMemMB != nil {
		cfg.WorkstationMinFreeMemMB = *request.WorkstationMinFreeMemMB
	}
	patchAgentSettings(&cfg, request)
	if change := request.PluginChange; change != nil {
		if len(request.Plugins) != 0 {
			return cfg, errors.New("cannot combine plugin_change with plugins")
		}
		return changePlugin(cfg, goos, *change)
	}
	if len(request.Plugins) == 0 {
		return cfg, nil
	}
	remaining := maps.Clone(request.Plugins)
	cfg.Plugins = slices.Clone(cfg.Plugins)
	for i, plugin := range cfg.Plugins {
		if enabled, ok := request.Plugins[plugin.Name]; ok {
			cfg.Plugins[i].Enabled = enabled
			delete(remaining, plugin.Name)
		}
	}
	for _, plugin := range config.PresetPlugins(goos) {
		if enabled, ok := remaining[plugin.Name]; ok {
			if enabled {
				plugin.Enabled = true
				cfg.Plugins = append(cfg.Plugins, plugin)
			}
			delete(remaining, plugin.Name)
		}
	}
	if len(remaining) > 0 {
		return cfg, fmt.Errorf("unknown plugin %q", slices.Sorted(maps.Keys(remaining))[0])
	}
	return cfg, nil
}

func patchAgentSettings(cfg *config.Config, request protocol.UpdateNodeConfigRequest) {
	previous := cfg.Agents
	if request.ReplaceAgents {
		cfg.Agents = nil
	} else if len(request.Agents) > 0 {
		cfg.Agents = maps.Clone(previous)
	}
	var builtins map[string]config.AgentConfig
	if len(request.Agents) > 0 {
		builtins = (config.Config{}).EffectiveAgents()
	}
	for name, setting := range request.Agents {
		entry, exists := previous[name]
		if request.ReplaceAgents || setting.Enabled != nil {
			entry.Enabled = cloneBool(setting.Enabled)
		}
		if request.ReplaceAgents || setting.Bin != "" {
			entry.Bin = strings.TrimSpace(setting.Bin)
		}
		if request.ReplaceAgents || setting.Args != nil {
			entry.Args = slices.Clone(setting.Args)
		}
		_, builtin := builtins[name]
		if exists || !reflect.DeepEqual(entry, config.AgentConfig{}) || !builtin {
			if cfg.Agents == nil {
				cfg.Agents = make(map[string]config.AgentConfig)
			}
			cfg.Agents[name] = entry
		}
	}
	if request.CodexBin != nil {
		cfg.CodexBin = strings.TrimSpace(*request.CodexBin)
	}
	if request.CodexArgs != nil {
		cfg.CodexArgs = slices.Clone(*request.CodexArgs)
	}
	codex, exists := cfg.Agents["codex"]
	if !exists {
		return
	}
	old := previous["codex"]
	input := request.Agents["codex"]
	// A changed agent override takes precedence over a legacy field in the same patch.
	if codex.Bin != "" && (request.CodexBin != nil || input.Bin != "") {
		if request.CodexBin != nil && codex.Bin == old.Bin {
			codex.Bin = cfg.CodexBin
		} else {
			cfg.CodexBin = codex.Bin
		}
	}
	if codex.Args != nil && (request.CodexArgs != nil || input.Args != nil) {
		if request.CodexArgs != nil && reflect.DeepEqual(codex.Args, old.Args) {
			codex.Args = slices.Clone(cfg.CodexArgs)
		} else {
			cfg.CodexArgs = slices.Clone(codex.Args)
		}
	}
	if !reflect.DeepEqual(codex, cfg.Agents["codex"]) {
		cfg.Agents = maps.Clone(cfg.Agents)
		cfg.Agents["codex"] = codex
	}
}

func probeNodeTools(ctx context.Context, codexBin string, plugins []config.PluginConfig) []protocol.NodeToolStatus {
	names := []string{"npx", "uvx", "adb", "docker", "codex", "ego-browser"}
	for _, plugin := range plugins {
		if plugin.Command != "" && plugin.Command != "@self" && !slices.Contains(names, plugin.Command) {
			names = append(names, plugin.Command)
		}
	}
	statuses := make([]protocol.NodeToolStatus, len(names))
	var probes sync.WaitGroup
	for i, name := range names {
		bin := name
		if name == "codex" {
			bin = codexBin
		}
		probes.Go(func() { statuses[i] = probeNodeTool(ctx, name, bin) })
	}
	probes.Wait()
	return statuses
}

func probeNodeTool(ctx context.Context, name, bin string) protocol.NodeToolStatus {
	status := protocol.NodeToolStatus{Name: name, Status: "ready", Detail: "command is available"}
	path, found := agent.ResolveBin(bin)
	if !found {
		status.Status, status.Detail = "missing", "executable not found"
		return status
	}
	args := []string{"--version"}
	if name == "adb" {
		args = []string{"devices"}
	} else if name == "docker" {
		args = []string{"info"}
	}
	output, err := agent.ProbeOutput(ctx, path, args, nil, false)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		status.Status, status.Detail = "error", "command timed out"
	case errors.Is(err, context.Canceled):
		status.Status, status.Detail = "error", "probe canceled"
	case err != nil:
		status.Status, status.Detail = "error", "command failed"
	case name == "adb":
		status.Authorized, status.Unauthorized = adbDeviceCounts(output)
		status.Detail = fmt.Sprintf("%d authorized, %d unauthorized", status.Authorized, status.Unauthorized)
		if status.Authorized == 0 {
			status.Status = "error"
		}
	case name == "docker":
		status.Detail = "Docker daemon is available"
	}
	return status
}
