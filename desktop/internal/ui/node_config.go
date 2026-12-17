package ui

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/protocol"
	native "github.com/egoist/mygo/ui"
)

type nodeExecutionFields struct {
	name, workspace, concurrency, cpu, memory string
}

type nodeConfigForm struct {
	nodeID, name, agent, error   string
	tab                          int
	revision                     uint64
	seen, details, submitted     bool
	confirming                   bool
	execution, originalExecution nodeExecutionFields
	agents, originalAgents       map[string]*agentSettingsForm
	plugins                      map[string]bool
}

func (a *App) openNodeConfig(node state.Node) {
	a.nodeConfig = nodeConfigForm{nodeID: node.ID, name: cmp.Or(node.Name, node.ID), agent: "claude"}
	a.nodeConfigOpen = true
	a.store.LoadNodeConfig(node.ID, true)
}

func (a *App) closeNodeConfig() {
	if a.nodeConfig.confirming {
		a.confirmOpen, a.confirmAction = false, nil
	}
	a.nodeConfigOpen = false
	a.nodeConfig = nodeConfigForm{}
	a.store.ClearNodeConfig()
}

func (form *nodeConfigForm) dirty() bool {
	return len(form.plugins) > 0 || form.execution != form.originalExecution ||
		!maps.EqualFunc(form.agents, form.originalAgents, func(a, b *agentSettingsForm) bool { return *a == *b })
}

func keepEdit(current, original, latest string) string {
	if current != original {
		return current
	}
	return latest
}

func mergeAgentEdits(current, original, latest *agentSettingsForm) agentSettingsForm {
	value := func(form *agentSettingsForm) agentSettingsForm {
		if form == nil {
			return agentSettingsForm{}
		}
		return *form
	}
	edited, before, next := value(current), value(original), value(latest)
	return agentSettingsForm{
		bin: keepEdit(edited.bin, before.bin, next.bin), args: keepEdit(edited.args, before.args, next.args),
		mode: keepEdit(edited.mode, before.mode, next.mode),
	}
}

func cloneAgentForms(agents map[string]*agentSettingsForm) map[string]*agentSettingsForm {
	next := maps.Clone(agents)
	for name, fields := range next {
		next[name] = new(*fields)
	}
	return next
}

func (form *nodeConfigForm) sync(remote state.RemoteNodeConfigState) {
	config := remote.Snapshot
	if config == nil || remote.Revision == form.revision {
		if !remote.Saving && remote.Error != "" {
			form.submitted = false
		}
		return
	}
	execution := nodeExecutionFields{
		name: config.NodeName, workspace: config.WorkspaceRoot, concurrency: strconv.Itoa(config.MaxConcurrentJobs),
		cpu: strconv.FormatFloat(config.WorkstationMaxCPU, 'f', -1, 64), memory: strconv.FormatUint(config.WorkstationMinFreeMemMB, 10),
	}
	agents := make(map[string]*agentSettingsForm, len(config.Agents)+len(builtinAgentNames))
	for _, name := range builtinAgentNames {
		agents[name] = &agentSettingsForm{}
	}
	for name, agent := range config.Agents {
		agents[name] = &agentSettingsForm{mode: agentMode(agent.Enabled), bin: agent.Bin, args: strings.Join(agent.Args, "\n")}
	}
	codex := agents["codex"]
	codex.bin, codex.args = config.CodexBin, strings.Join(config.CodexArgs, "\n")
	previous, original := form.execution, form.originalExecution
	previousAgents, originalAgents := form.agents, form.originalAgents
	form.execution, form.originalExecution = execution, execution
	form.agents, form.originalAgents = cloneAgentForms(agents), agents
	if form.revision == 0 || form.submitted {
		form.plugins = nil
	} else {
		// Refresh detection and config while keeping edits to fields the user touched.
		form.execution = nodeExecutionFields{
			name:        keepEdit(previous.name, original.name, execution.name),
			workspace:   keepEdit(previous.workspace, original.workspace, execution.workspace),
			concurrency: keepEdit(previous.concurrency, original.concurrency, execution.concurrency),
			cpu:         keepEdit(previous.cpu, original.cpu, execution.cpu),
			memory:      keepEdit(previous.memory, original.memory, execution.memory),
		}
		for name, latest := range agents {
			form.agents[name] = new(mergeAgentEdits(previousAgents[name], originalAgents[name], latest))
		}
		plugins := make(map[string]bool)
		for _, plugin := range config.Plugins {
			if enabled, edited := form.plugins[plugin.Name]; edited && enabled != plugin.Enabled {
				plugins[plugin.Name] = enabled
			}
		}
		form.plugins = plugins
	}
	if _, ok := agents[form.agent]; !ok {
		form.agent = "claude"
	}
	form.name = cmp.Or(config.NodeName, form.name)
	form.revision, form.submitted, form.error = remote.Revision, false, ""
}

func (a *App) nodeConfigDialog(c *native.Context, snap state.AppSnapshot) {
	if !a.nodeConfigOpen {
		if a.nodeConfig.nodeID != "" {
			a.closeNodeConfig()
		}
		return
	}
	form := &a.nodeConfig
	remote := snap.NodeConfig
	if remote.NodeID != form.nodeID {
		if form.seen {
			a.closeNodeConfig()
			return
		}
		remote = state.RemoteNodeConfigState{Loading: true}
	} else {
		form.seen = true
	}
	form.confirming = form.confirming && a.confirmOpen
	form.sync(remote)
	var node state.Node
	if i := slices.IndexFunc(snap.Nodes, func(node state.Node) bool { return node.ID == form.nodeID }); i >= 0 {
		node = snap.Nodes[i]
	}
	online := snap.Connection == state.Connected && node.Online
	blocked := remote.Loading || remote.Saving || snap.Busy
	config := remote.Snapshot
	var agents []protocol.AgentStatus
	if config != nil {
		agents = latestNodeAgentStatuses(config.AgentStatuses, node.Agents)
	}
	modalDialog(c, "node-config", &a.nodeConfigOpen, func() {
		width, height := c.Size()
		native.Column(c).Width(min(600, max(0, width-56))).Gap(theme.Space3).Children(func() {
			native.Row(c).FillWidth().Gap(theme.Space2).AlignItems(native.Center).Children(func() {
				native.Column(c).Grow(1).MinWidth(0).Gap(theme.Space1).Children(func() {
					native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Children(func() {
						subheading(c, form.name).MinWidth(0).MaxLines(1)
						badge(c, "副机", neutral)
					})
					muted(c, form.nodeID).Font(theme.Mono).MaxLines(1).Selectable()
				})
				switch {
				case remote.Loading:
					statusPill(c, "加载中", neutral)
				case remote.Saving:
					statusPill(c, "保存中", neutral)
				case !online:
					statusPill(c, "离线", neutral)
				case remote.Probing:
					statusPill(c, "正在检测工具", neutral)
				case config != nil && !config.Writable:
					statusPill(c, "仅本次运行", caution)
				default:
					statusPill(c, "在线", good)
				}
			})
			if config != nil && !config.Writable {
				banner(c, "当前节点未挂载可写配置文件，变更仅在本次运行期间生效", caution)
			}
			banner(c, cmp.Or(form.error, remote.Error), bad)
			banner(c, remote.ProbeError, caution)
			if config != nil {
				smoothTabs(c, "node-config-tabs", &form.tab, "插件", "Agent", "执行设置").FillWidth()
				native.Scroll(c.Key(form.tab)).FillWidth().MaxHeight(max(96, height-295)).
					ScrollbarInsets(2, 0, 2, 0).Children(func() {
					native.Column(c).FillWidth().Padding(0, theme.Space3, 0, 0).Gap(theme.Space2).Children(func() {
						switch form.tab {
						case 0:
							form.pluginSettings(c, config, agents, blocked)
						case 1:
							form.agentSettings(c, agents, blocked)
						case 2:
							form.executionSettings(c, blocked)
						}
					})
				})
			}
			native.Divider(c).Background(paletteOf(c).Line)
			native.Row(c).FillWidth().Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
				if action(c, "重新检测", iconRefresh, false, blocked || remote.Probing || !online) {
					form.error = ""
					a.store.LoadNodeConfig(form.nodeID, true)
				}
				native.Box(c).Grow(1).MinWidth(0)
				if secondary(c, "还原", blocked || !form.dirty()) {
					form.execution, form.agents = form.originalExecution, cloneAgentForms(form.originalAgents)
					form.plugins, form.error = nil, ""
					c.Invalidate()
				}
				if secondary(c, "关闭", remote.Saving) {
					a.nodeConfigOpen = false
					c.Invalidate()
				}
				if primary(c, "保存并生效", config == nil || blocked || !online || !form.dirty()) {
					a.saveNodeConfig(config, node)
					c.Invalidate()
				}
			})
		})
	})
	if !a.nodeConfigOpen {
		a.closeNodeConfig()
	}
}

func (form *nodeConfigForm) pluginSettings(c *native.Context, config *protocol.NodeConfigSnapshot, agents []protocol.AgentStatus, disabled bool) {
	tools := make(map[string]host.ToolHealth, len(config.Tools))
	for _, tool := range config.Tools {
		tools[tool.Name] = host.ToolHealth(tool.Status)
	}
	if len(config.Plugins) == 0 {
		muted(c, "此设备没有可管理的插件")
	}
	for _, plugin := range config.Plugins {
		label := cmp.Or(plugin.Label, plugin.Name)
		native.Row(c.Key(plugin.Name)).FillWidth().Gap(theme.Space3).AlignItems(native.Center).
			Padding(theme.Space2, theme.Space3).Background(paletteOf(c).SurfaceHover).Radius(theme.Control).Children(func() {
			native.Column(c).Grow(1).MinWidth(0).Gap(theme.Space1).Children(func() {
				text(c, label).FontWeight(600)
				if plugin.Description != "" {
					muted(c, plugin.Description)
				}
				native.Row(c).Gap(theme.Space1).Wrap().Children(func() {
					for _, tool := range plugin.Tools {
						label, colors := toolStatus(tools[tool])
						statusPill(c, tool+" · "+label, colors)
					}
				})
			})
			enabled, edited := form.plugins[plugin.Name]
			if !edited {
				enabled = plugin.Enabled
			}
			if native.Switch(c, &enabled).Label("启用" + label).Disabled(disabled).Changed() {
				if enabled == plugin.Enabled {
					delete(form.plugins, plugin.Name)
				} else {
					if form.plugins == nil {
						form.plugins = make(map[string]bool)
					}
					form.plugins[plugin.Name] = enabled
				}
			}
		})
	}
	native.Collapsible(c.Key("node-environment"), "运行环境详情", &form.details, func() {
		native.Column(c).FillWidth().Gap(theme.Space2).Children(func() {
			for _, tool := range config.Tools {
				native.Row(c.Key(tool.Name)).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
					text(c, tool.Name).Font(theme.Mono)
					label, colors := toolStatus(host.ToolHealth(tool.Status))
					statusPill(c, label, colors)
					if tool.Detail != "" {
						muted(c, tool.Detail)
					}
				})
			}
			for _, agent := range agents {
				native.Row(c.Key("agent:" + agent.Name)).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
					text(c, agent.Name).Font(theme.Mono)
					nodeAgentStatus(c, agent)
				})
			}
			if len(config.Tools) == 0 && len(agents) == 0 {
				muted(c, "暂无检测结果")
			}
		})
	}).FillWidth()
}

func (form *nodeConfigForm) agentSettings(c *native.Context, agents []protocol.AgentStatus, disabled bool) {
	options := make([]choice, 0, len(form.agents))
	for _, name := range append(slices.Clone(builtinAgentNames[1:]), "codex") {
		options = append(options, choice{name, name})
	}
	for _, name := range slices.Sorted(maps.Keys(form.agents)) {
		if !slices.Contains(builtinAgentNames, name) {
			options = append(options, choice{name, name})
		}
	}
	text(c, "Agent").FontWeight(550)
	if name, changed := selectValue(c, "配置 Agent", form.agent, options, disabled); changed {
		form.agent = name
	}
	fields := form.agents[form.agent]
	native.Column(c.Key(form.agent)).FillWidth().Gap(theme.Space2).Children(func() {
		native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
			if i := slices.IndexFunc(agents, func(status protocol.AgentStatus) bool { return status.Name == form.agent }); i >= 0 {
				nodeAgentStatus(c, agents[i])
			} else {
				statusPill(c, "待检查", neutral)
			}
		})
		text(c, "启用方式").FontWeight(550)
		fields.mode, _ = selectValue(c, "启用方式", fields.mode, agentModes, disabled)
		formText(c, "可执行文件（留空使用默认）", &fields.bin, disabled)
		formArea(c, "默认参数（每行一项）", &fields.args, 88, disabled)
	})
}

func latestNodeAgentStatuses(loaded, observed []protocol.AgentStatus) []protocol.AgentStatus {
	if len(observed) == 0 {
		return loaded
	}
	agents := make(map[string]protocol.AgentStatus, len(loaded))
	for _, status := range loaded {
		agents[status.Name] = status
	}
	for _, status := range observed {
		if previous, ok := agents[status.Name]; !ok || status.CheckedAt.After(previous.CheckedAt) {
			agents[status.Name] = status
		}
	}
	return slices.SortedFunc(maps.Values(agents), func(a, b protocol.AgentStatus) int { return cmp.Compare(a.Name, b.Name) })
}

func nodeAgentStatus(c *native.Context, agent protocol.AgentStatus) {
	switch agent.Status {
	case protocol.AgentReady:
		statusPill(c, "可用", good)
	case protocol.AgentDegraded:
		statusPill(c, "未就绪", caution)
	default:
		statusPill(c, "未找到", neutral)
	}
	auth := "认证状态未知"
	switch agent.AuthStatus {
	case protocol.AuthAuthenticated:
		auth = "已检测到凭据"
	case protocol.AuthUnauthenticated:
		auth = "尚未认证"
	}
	muted(c, auth)
	if agent.Detail != "" {
		muted(c, agent.Detail)
	}
}

func (form *nodeConfigForm) executionSettings(c *native.Context, disabled bool) {
	fields := &form.execution
	formText(c, "设备名称", &fields.name, disabled)
	formText(c, "工作目录", &fields.workspace, disabled)
	formText(c, "最大并发任务数（0 表示不限）", &fields.concurrency, disabled)
	formText(c, "CPU 保护上限 %", &fields.cpu, disabled)
	formText(c, "最低可用内存 MB", &fields.memory, disabled)
}

func (form *nodeConfigForm) request(config *protocol.NodeConfigSnapshot) (req protocol.UpdateNodeConfigRequest) {
	fields := form.execution
	name, workspace := strings.TrimSpace(fields.name), strings.TrimSpace(fields.workspace)
	concurrency, cpu, memory, message := parseExecutionSettings(name, workspace, fields.concurrency, fields.cpu, fields.memory)
	form.error = message
	if message != "" {
		return req
	}
	req = protocol.UpdateNodeConfigRequest{
		NodeName: &name, WorkspaceRoot: &workspace, MaxConcurrentJobs: &concurrency,
		WorkstationMaxCPU: &cpu, WorkstationMinFreeMemMB: &memory, Plugins: maps.Clone(form.plugins),
		Agents: make(map[string]protocol.NodeAgentSetting, len(form.agents)), ReplaceAgents: true,
	}
	for name, fields := range form.agents {
		original := form.originalAgents[name]
		agent := config.Agents[name]
		if fields.mode != original.mode {
			agent.Enabled = nil
			if fields.mode != "" {
				agent.Enabled = new(fields.mode == "enabled")
			}
		}
		if fields.bin != original.bin {
			agent.Bin = strings.TrimSpace(fields.bin)
			if name == "codex" {
				req.CodexBin = new(agent.Bin)
			}
		}
		if fields.args != original.args {
			agent.Args = append([]string{}, argumentLines(fields.args)...)
			if name == "codex" {
				req.CodexArgs = new(agent.Args)
			}
		}
		req.Agents[name] = agent
	}
	return req
}

func (a *App) saveNodeConfig(config *protocol.NodeConfigSnapshot, node state.Node) {
	form := &a.nodeConfig
	req := form.request(config)
	if form.error != "" {
		form.tab = 2
		return
	}
	nodeID := form.nodeID
	save := func() {
		if !a.nodeConfigOpen || a.nodeConfig.nodeID != nodeID {
			return
		}
		snap := a.store.Snapshot()
		if snap.Connection != state.Connected || snap.Busy ||
			!slices.ContainsFunc(snap.Nodes, func(node state.Node) bool { return node.ID == nodeID && node.Online }) {
			form.error = "设备当前不可用，请稍后重试"
			return
		}
		form.submitted = true
		a.store.SaveNodeConfig(nodeID, req)
	}
	if (node.Metrics.ActiveJobs > 0 || node.Metrics.GUIBusy) && slices.ContainsFunc(config.Plugins, func(plugin protocol.NodePluginSetting) bool {
		enabled, changed := req.Plugins[plugin.Name]
		return plugin.Enabled && changed && !enabled
	}) {
		form.confirming = true
		a.confirm("关闭插件", "设备有任务正在执行。关闭的插件进程会立即停止。", "确认保存", save)
		return
	}
	save()
}
