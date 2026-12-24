package ui

import (
	"cmp"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/desktop/internal/update"
	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/version"
	native "github.com/egoist/mygo/ui"
)

type settingsForm struct {
	network                                                     *networkForm
	updatesOpen                                                 bool
	name, workspace, concurrency, cpu, memory, codex, codexArgs string
	saving, advanced, testing                                   bool
	tlsCA                                                       string
	tlsAdvanced, tlsSaving                                      bool
	error                                                       string
	agent                                                       string
	agents                                                      map[string]*agentSettingsForm
	offload                                                     config.OffloadConfig
	offloadAdvanced, offloadSaving                              bool
	remoteRevision                                              uint64
	remoteBase                                                  host.CoreSettings
}

type agentSettingsForm struct {
	bin, args, mode string
}

var agentModes = []choice{{"", "自动探测"}, {"enabled", "强制启用"}, {"disabled", "禁用"}}

func agentMode(enabled *bool) string {
	switch {
	case enabled == nil:
		return ""
	case *enabled:
		return "enabled"
	default:
		return "disabled"
	}
}

func newSettingsForm(snap state.AppSnapshot) settingsForm {
	cfg := snap.Settings
	form := settingsForm{
		tlsCA: snap.TLSCA,
		name:  cfg.NodeName, workspace: cfg.WorkspaceRoot, codex: cfg.CodexBin, codexArgs: strings.Join(cfg.CodexArgs, "\n"),
		concurrency: strconv.Itoa(cfg.MaxConcurrentJobs), cpu: strconv.FormatFloat(cfg.WorkstationMaxCPU, 'f', -1, 64),
		memory: strconv.FormatUint(cfg.WorkstationMinFreeMemMB, 10),
		agent:  "codex", agents: make(map[string]*agentSettingsForm),
		offload:        cfg.Offload.Effective(),
		remoteRevision: snap.RuntimeConfigRevision,
		remoteBase:     cfg,
	}
	for name, entry := range cfg.Agents {
		form.agents[name] = &agentSettingsForm{bin: entry.Bin, args: strings.Join(entry.Args, "\n"), mode: agentMode(entry.Enabled)}
	}
	if form.agents["codex"] == nil {
		form.agents["codex"] = &agentSettingsForm{}
	}
	return form
}

func (form *settingsForm) agentSettings(c *native.Context, snap state.AppSnapshot) {
	subheading(c, "多 Agent 配置")
	choices := make([]choice, 0, len(builtinAgentNames)+len(snap.Settings.Agents))
	choices = append(choices, choice{"codex", "codex"})
	for _, name := range builtinAgentNames[1:] {
		choices = append(choices, choice{name, name})
	}
	for _, name := range slices.Sorted(maps.Keys(snap.Settings.Agents)) {
		if !slices.Contains(builtinAgentNames, name) {
			choices = append(choices, choice{name, name})
		}
	}
	text(c, "Agent")
	if name, changed := selectValue(c, "配置 Agent", form.agent, choices, snap.Busy); changed {
		form.agent = name
	}
	fields := form.agents[form.agent]
	if fields == nil {
		fields = &agentSettingsForm{}
		form.agents[form.agent] = fields
	}
	native.Column(c.Key(form.agent)).FillWidth().Gap(theme.Space2).Children(func() {
		text(c, "启用方式")
		if mode, changed := selectValue(c, "启用方式", fields.mode, agentModes, snap.Busy); changed {
			fields.mode = mode
		}
		bin, args := &fields.bin, &fields.args
		if form.agent == "codex" {
			bin, args = &form.codex, &form.codexArgs
		}
		formText(c, "可执行文件（留空使用默认）", bin, snap.Busy)
		formArea(c, "默认参数（每行一项）", args, 88, snap.Busy)
	})
}

func (form *settingsForm) agentConfigs(previous host.CoreSettings) map[string]config.AgentConfig {
	agents := maps.Clone(previous.Agents)
	for name, fields := range form.agents {
		original := previous.Agents[name]
		entry := original
		if fields.mode != agentMode(entry.Enabled) {
			entry.Enabled = nil
			if fields.mode != "" {
				enabled := fields.mode == "enabled"
				entry.Enabled = &enabled
			}
		}
		bin, args := fields.bin, fields.args
		oldBin, oldArgs := original.Bin, original.Args
		if name == "codex" {
			bin, args = form.codex, form.codexArgs
			oldBin, oldArgs = previous.CodexBin, previous.CodexArgs
		}
		if bin != oldBin {
			entry.Bin = strings.TrimSpace(bin)
		}
		if args != strings.Join(oldArgs, "\n") {
			// Empty args explicitly clear the previous default arguments.
			entry.Args = append([]string{}, argumentLines(args)...)
		}
		if !reflect.DeepEqual(entry, original) {
			if agents == nil {
				agents = make(map[string]config.AgentConfig)
			}
			agents[name] = entry
		}
	}
	return agents
}

func (a *App) settingsPage(c *native.Context, snap state.AppSnapshot) {
	form := &a.settings
	if form.offload.SyncClientRules == nil {
		form.offload = snap.Settings.Offload.Effective()
	}
	if form.saving && !snap.Busy {
		form.saving = false
		if !snap.Notice.Error {
			advanced, agent := form.advanced, form.agent
			tlsCA, tlsAdvanced := form.tlsCA, form.tlsAdvanced
			offload, offloadAdvanced := form.offload, form.offloadAdvanced
			*form = newSettingsForm(snap)
			form.advanced, form.agent = advanced, agent
			form.tlsCA, form.tlsAdvanced = tlsCA, tlsAdvanced
			form.offload, form.offloadAdvanced = offload, offloadAdvanced
		}
	}
	if form.remoteRevision != snap.RuntimeConfigRevision {
		form.syncRemoteSettings(snap)
	}
	native.Row(c).FillWidth().AlignItems(native.Center).Gap(theme.Space2).Children(func() {
		heading(c, "设置").Grow(1)
		if ghostAction(c, string(networkPage)) {
			a.navigate(networkPage, snap)
			c.Invalidate()
		}
		if snap.Update.Available != "" {
			badge(c, snap.Update.Available+" 可用", good)
		}
		if ghostAction(c, "软件更新") {
			form.updatesOpen = true
			c.Invalidate()
		}
	})
	if form.updatesOpen {
		clusterDialog(c, "updates", "软件更新", &form.updatesOpen, func() { a.updateSettings(c, snap) })
	}
	if !snap.Busy {
		form.testing = false
		form.offloadSaving = false
		if form.tlsSaving {
			form.tlsSaving = false
			if !snap.Notice.Error {
				form.tlsCA = snap.TLSCA
			}
		}
	}
	card(c.Key("connection-settings")).FillWidth().Children(func() {
		native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
			subheading(c, "角色与连接").Grow(1)
			badge(c, activeModeLabel(snap), neutral)
			status, colors := connectionStatus(snap)
			statusPill(c, status, colors)
		})
		native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
			native.Column(c).Grow(1).MinWidth(140).Children(func() {
				muted(c, "主机地址")
				text(c, cmp.Or(snap.HubURL, "—")).Font(theme.Mono).Selectable()
			})
			if form.testing {
				busyLine(c, "正在测试连接…")
			}
			if action(c, "测试连接", iconRefresh, false, snap.Busy) {
				form.testing = true
				a.store.TestHubConnection()
			}
			if secondary(c, "切换角色或连接", snap.Busy || snap.Submitting) {
				a.editConnection(snap, false)
				c.Invalidate()
			}
		})
		native.Collapsible(c, "高级连接设置", &form.tlsAdvanced, func() {
			native.Column(c).FillWidth().Gap(theme.Space2).Padding(theme.Space2, 0).Children(func() {
				if snap.HubPin != "" {
					insetRow(c.Key("settings-hub-pin")).Padding(theme.Space2, theme.Space3).Children(func() {
						muted(c, "主机指纹").FontSize(12).Shrink(0)
						muted(c, snap.HubPin[:min(len(snap.HubPin), 16)]+"…").Font(theme.Mono).FontSize(12).Grow(1).MinWidth(0).Selectable()
						if a.copyAction(c, "settings-hub-pin", "复制指纹", false) {
							a.copyText(c, "settings-hub-pin", snap.HubPin, "已复制主机指纹")
						}
					})
				}
				a.tlsCAField(c, &form.tlsCA, snap.Busy, func() bool {
					return a.page == settingsPage && !a.editingRole
				})
				if secondary(c, "保存 TLS CA 证书设置", snap.Busy || strings.TrimSpace(form.tlsCA) == snap.TLSCA) {
					save := func() {
						form.tlsSaving = true
						a.store.SaveTLSCA(form.tlsCA)
					}
					if snap.Runtime.WorkerRunning || snap.Runtime.HubRunning && !snap.Runtime.ExternalHub {
						a.confirm("更新 TLS CA 证书", "保存后会重启本机服务，正在执行的本机任务将被取消。", "保存并重启", save)
					} else {
						save()
					}
				}
			})
		})
		colors := good
		if snap.HubTest.Error {
			colors = bad
		}
		banner(c, snap.HubTest.Message, colors)
	})
	card(c.Key("system-settings")).FillWidth().Children(func() {
		subheading(c, "外观与系统")
		a.themePreference(c, snap.Prefs.Theme)
		prefs := snap.Prefs
		changed := preferenceSwitch(c.Key("start-login"), "登录后启动", "登录系统后自动打开 Banyan",
			&prefs.StartOnLogin, snap.Busy || a.setLogin == nil)
		changed = preferenceSwitch(c.Key("start-minimized"), "启动时最小化到托盘", "启动后在后台运行",
			&prefs.StartMinimized, snap.Busy || a.trayError) || changed
		changed = preferenceSwitch(c.Key("close-to-tray"), "关闭窗口时留在托盘", "关闭窗口后继续运行本机服务",
			&prefs.CloseToTray, snap.Busy || a.trayError) || changed
		if changed {
			a.store.SaveDesktopPrefs(prefs.StartOnLogin, prefs.StartMinimized, prefs.CloseToTray, a.setLogin)
		}
	})
	card(c.Key("execution-settings")).FillWidth().Children(func() {
		subheading(c, "执行设置")
		formText(c, "设备名称", &form.name, snap.Busy)
		a.pathField(c, "工作目录", &form.workspace, snap.Busy, func() {
			a.pickPath("选择工作目录", form.workspace, true, nil, func(path string) {
				if a.page == settingsPage && !a.editingRole {
					form.workspace = path
				}
			})
		})
		native.Column(c.Key("concurrency")).Width(190).Gap(theme.Space1).Children(func() {
			formText(c, "最大并发任务数", &form.concurrency, snap.Busy)
			muted(c, "填 0 表示不限")
		})
		native.Collapsible(c, "高级执行设置", &form.advanced, func() {
			native.Column(c).FillWidth().Gap(theme.Space2).Children(func() {
				native.Row(c).Gap(theme.Space3).Wrap().Children(func() {
					native.Column(c.Key("cpu")).Grow(1).MinWidth(155).Children(func() {
						formText(c, "CPU 保护上限 %", &form.cpu, snap.Busy)
					})
					native.Column(c.Key("memory")).Grow(1).MinWidth(170).Children(func() {
						formText(c, "最低可用内存 MB", &form.memory, snap.Busy)
					})
				})
				muted(c, "工作站的 CPU 和内存填 0 时分别使用 55% 和 4096 MB。")
				native.Box(c).FillWidth().Height(1).Background(paletteOf(c).Line)
				form.agentSettings(c.Key("agent-settings"), snap)
			})
		})
		banner(c, form.error, bad)
		native.Box(c).FillWidth().Height(1).Background(paletteOf(c).Line)
		native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
			if form.saving {
				busyLine(c, "正在保存执行设置…")
			}
			if primary(c, "保存执行设置", snap.Busy) {
				a.saveSettings(snap)
			}
		})
	})
	a.offloadSettings(c, snap.Busy)
	card(c.Key("diagnostics-settings")).FillWidth().Children(func() {
		native.Row(c).FillWidth().Gap(theme.Space3).Wrap().AlignItems(native.Center).Children(func() {
			native.Column(c).Grow(1).MinWidth(200).Gap(theme.Space1).Children(func() {
				subheading(c, "诊断与支持")
				muted(c, "导出脱敏后的环境状态、连接信息与近期日志，便于排查问题。")
			})
			if secondary(c, "导出诊断信息", a.picking) {
				a.saveFileWith("导出诊断信息", "banyan-diagnostics.json", "诊断信息已保存", a.store.ExportDiagnostics)
			}
		})
	})
}

func (a *App) updateSettings(c *native.Context, snap state.AppSnapshot) {
	u := snap.Update
	busy := snap.Busy || u.Checking || u.Installing || u.Restart
	card(c).FillWidth().Children(func() {
		native.Row(c).FillWidth().AlignItems(native.Center).Gap(theme.Space2).Wrap().Children(func() {
			muted(c, "当前版本 "+version.Version).Grow(1)
			if !update.Stable(version.Version) {
				badge(c, "开发版", neutral)
				return
			}
			if secondary(c, "检查更新", busy) {
				a.store.CheckUpdates(false)
			}
			if u.Available != "" && action(c, "重启更新", iconRefresh, true, busy || snap.Submitting || snap.SSHBusy) {
				a.openUpdate(u.Available)
			}
		})
		if !update.Stable(version.Version) {
			muted(c, "开发版不会自动替换本地程序。")
			return
		}
		enabled := !snap.Prefs.DisableAutoUpdate
		if preferenceSwitch(c.Key("auto-update"), "自动检查并下载更新", "启动时及每 12 小时检查 GitHub 正式版，确认后重启安装", &enabled, snap.Busy || u.Installing) {
			a.store.SetAutoUpdate(enabled)
		}
		switch {
		case u.Checking || u.Installing:
			busyLine(c, u.Message)
		case u.Error:
			banner(c, u.Message, bad)
		case u.Message != "":
			muted(c, u.Message)
		}
	})
}

func (a *App) openUpdate(tag string) {
	a.settings.updatesOpen = false
	a.promptedVersion, a.updateOpen = tag, true
}

func (a *App) syncUpdatePrompt(snap state.AppSnapshot) {
	u := snap.Update
	if u.Installing || u.Checking || u.Available == a.promptedVersion {
		return
	}
	a.updateOpen = false
	if u.Available == "" || u.Error || snap.Busy || snap.Submitting || snap.SSHBusy ||
		a.otherDialogOpen() || a.editingRole || a.picking {
		return
	}
	a.openUpdate(u.Available)
}

func (a *App) updateDialog(c *native.Context, snap state.AppSnapshot) {
	u := snap.Update
	modalDialog(c, "update-confirm-"+a.promptedVersion, &a.updateOpen, func() {
		width, height := c.Size()
		native.Column(c).Width(min(520, width-64)).Gap(theme.Space3).Children(func() {
			if u.Installing || u.Checking {
				busyLine(c, u.Message)
				return
			}
			subheading(c, "Banyan "+a.promptedVersion+" 更新已就绪")
			muted(c, "当前版本 "+version.Version+" · 更新包已通过校验")
			if u.Error {
				banner(c, u.Message, bad)
			}
			native.Divider(c).Background(paletteOf(c).Line)
			text(c, "本次更新").FontWeight(600)
			native.Scroll(c.Key(a.promptedVersion)).FillWidth().MaxHeight(min(280, max(80, height-340))).Children(func() {
				text(c, cmp.Or(u.Notes, "此版本未提供更新说明。")).FillWidth().Selectable()
			})
			muted(c, "安装会重启 Banyan，请先保存更改。有任务正在执行或等待同步时，需稍后重试。").FillWidth()
			native.Row(c).FillWidth().Justify(native.End).Gap(theme.Space2).Children(func() {
				if secondary(c, "稍后", false) {
					a.updateOpen = false
					c.Invalidate()
				}
				if primary(c, "安装并重启", snap.Busy || snap.Submitting || snap.SSHBusy) {
					a.store.InstallUpdate(a.promptedVersion)
				}
			})
		})
	})
}

var offloadStrategies = []choice{
	{protocol.Auto, "自动（默认）"},
	{protocol.PreferNonWorkstation, "优先非工作站"},
	{protocol.LeastLoaded, "最低负载"},
}

var offloadActions = []choice{
	{config.OffloadActionOffload, "优先副机"},
	{config.OffloadActionAuto, "自动判断"},
	{config.OffloadActionLocal, "留在本机"},
}

func (a *App) offloadSettings(c *native.Context, busy bool) {
	form := &a.settings
	offload := &form.offload
	card(c.Key("offload-settings")).FillWidth().Children(func() {
		subheading(c, "任务自动分流")
		modes := [...]string{config.OffloadAuto, config.OffloadAggressive, config.OffloadManual}
		selected := max(0, slices.Index(modes[:], offload.Mode))
		if smoothSegmented(c, "offload-mode", &selected, "任务分流模式", busy, "智能自动", "副机优先", "仅手动").Changed() {
			offload.Mode = modes[selected]
			c.Invalidate()
		}
		offloadDesc := "按任务类型自动分流，重构建、容器与自动化优先交给副机。"
		switch offload.Mode {
		case config.OffloadAggressive:
			offloadDesc = "只要有在线副机可用，优先将任务分发至副机执行。"
		case config.OffloadManual:
			offloadDesc = "不自动分流，全部任务由你或 AI 客户端显式指定设备。"
		}
		muted(c, offloadDesc)
		preferenceSwitch(c.Key("offload-sync"), "同步分流规则到已接入的 AI 客户端",
			"关闭同步或选择仅手动时，会清理客户端中的受管规则。", offload.SyncClientRules, busy)
		native.Collapsible(c, "自定义分流规则", &form.offloadAdvanced, func() {
			native.Column(c).FillWidth().Gap(theme.Space2).Children(func() {
				text(c, "默认节点策略")
				offload.DefaultStrategy, _ = selectValue(c.Key("offload-strategy"), "默认节点策略", offload.DefaultStrategy, offloadStrategies, busy)
				for _, field := range []struct {
					label string
					value *string
				}{
					{"重构建与测试", &offload.Categories.HeavyBuildTest},
					{"Docker 容器", &offload.Categories.Docker},
					{"浏览器与 GUI 自动化", &offload.Categories.BrowserGUI},
					{"并行隔离编码", &offload.Categories.ParallelAgent},
					{"轻量只读命令", &offload.Categories.LightShell},
				} {
					text(c, field.label)
					*field.value, _ = selectValue(c.Key(field.label), field.label, *field.value, offloadActions, busy)
				}
				formArea(c, "补充自定义规则（可选）", &offload.CustomRules, 108, busy)
			})
		})
		native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
			if form.offloadSaving {
				busyLine(c, "正在保存分流策略…")
			}
			if primary(c, "保存分流策略", busy) {
				form.offloadSaving = true
				a.store.SaveOffload(*offload)
			}
		})
	})
}

func (a *App) themePreference(c *native.Context, mode host.ThemeMode) {
	modes := [...]host.ThemeMode{host.ThemeSystem, host.ThemeLight, host.ThemeDark}
	selected := 0
	for i, option := range modes {
		if option == mode {
			selected = i
			break
		}
	}
	native.Row(c).FillWidth().AlignItems(native.Center).Justify(native.SpaceBetween).Gap(theme.Space2).Wrap().Children(func() {
		native.Column(c).Grow(1).MinWidth(200).Gap(theme.Space1).Children(func() {
			text(c, "外观主题").FontWeight(600)
			muted(c, "选择浅色、深色或跟随系统外观")
		})
		if smoothSegmented(c, "theme-mode", &selected, "外观主题", false, "跟随系统", "浅色", "深色").Changed() {
			a.setTheme(modes[selected])
			c.Invalidate()
		}
	})
}

func preferenceSwitch(c *native.Context, label, description string, value *bool, disabled bool) bool {
	changed := false
	insetRow(c).Padding(theme.Space2, theme.Space3).Children(func() {
		native.Column(c).Grow(1).MinWidth(0).Children(func() {
			text(c, label).FontWeight(550)
			muted(c, description)
		})
		changed = native.Switch(c, value).Label("切换" + label).Disabled(disabled).Changed()
	})
	return changed
}

func (form *settingsForm) syncRemoteSettings(snap state.AppSnapshot) {
	original := newSettingsForm(state.AppSnapshot{Settings: form.remoteBase})
	latest := newSettingsForm(snap)
	form.name = keepEdit(form.name, original.name, latest.name)
	form.workspace = keepEdit(form.workspace, original.workspace, latest.workspace)
	form.concurrency = keepEdit(form.concurrency, original.concurrency, latest.concurrency)
	form.cpu = keepEdit(form.cpu, original.cpu, latest.cpu)
	form.memory = keepEdit(form.memory, original.memory, latest.memory)
	form.codex = keepEdit(form.codex, original.codex, latest.codex)
	form.codexArgs = keepEdit(form.codexArgs, original.codexArgs, latest.codexArgs)
	for name, fields := range form.agents {
		next := mergeAgentEdits(fields, original.agents[name], latest.agents[name])
		if next != (agentSettingsForm{}) || latest.agents[name] != nil {
			latest.agents[name] = &next
		}
	}
	form.agents = latest.agents
	form.remoteRevision, form.remoteBase = latest.remoteRevision, latest.remoteBase
}

func parseExecutionSettings(name, workspace, jobsText, cpuText, memoryText string) (int, float64, uint64, string) {
	concurrency, concurrencyErr := strconv.Atoi(strings.TrimSpace(jobsText))
	cpu, cpuErr := strconv.ParseFloat(strings.TrimSpace(cpuText), 64)
	memory, memoryErr := strconv.ParseUint(strings.TrimSpace(memoryText), 10, 64)
	var message string
	switch {
	case strings.TrimSpace(name) == "" || strings.TrimSpace(workspace) == "":
		message = "请填写设备名称和工作目录"
	case concurrencyErr != nil || concurrency < 0:
		message = "最大并发任务数须为非负整数"
	case cpuErr != nil || !(cpu >= 0 && cpu <= 100):
		message = "CPU 保护上限须在 0 到 100 之间"
	case memoryErr != nil:
		message = "最低可用内存须为非负整数"
	}
	return concurrency, cpu, memory, message
}

func (a *App) saveSettings(snap state.AppSnapshot) {
	form := &a.settings
	concurrency, cpu, memory, message := parseExecutionSettings(form.name, form.workspace, form.concurrency, form.cpu, form.memory)
	form.error = message
	if form.error != "" {
		return
	}
	args := snap.Settings.CodexArgs
	if form.codexArgs != strings.Join(args, "\n") {
		args = argumentLines(form.codexArgs)
	}
	core := host.CoreSettings{
		NodeName: strings.TrimSpace(form.name), WorkspaceRoot: strings.TrimSpace(form.workspace), CodexBin: strings.TrimSpace(form.codex),
		MaxConcurrentJobs: concurrency, WorkstationMaxCPU: cpu, WorkstationMinFreeMemMB: memory, CodexArgs: args,
		Agents: form.agentConfigs(snap.Settings), Offload: snap.Settings.Offload,
	}
	prefs := snap.Prefs
	settings := state.FullSettings{CoreSettings: core, StartOnLogin: prefs.StartOnLogin, StartMinimized: prefs.StartMinimized, CloseToTray: prefs.CloseToTray}
	save := func() {
		form.saving = true
		a.store.SaveSettings(settings)
	}
	changed := core.NodeName != snap.Settings.NodeName || core.WorkspaceRoot != snap.Settings.WorkspaceRoot ||
		core.CodexBin != snap.Settings.CodexBin || core.MaxConcurrentJobs != snap.Settings.MaxConcurrentJobs ||
		core.WorkstationMaxCPU != snap.Settings.WorkstationMaxCPU || core.WorkstationMinFreeMemMB != snap.Settings.WorkstationMinFreeMemMB ||
		!slices.Equal(core.CodexArgs, snap.Settings.CodexArgs) || !reflect.DeepEqual(core.Agents, snap.Settings.Agents)
	local, _ := snap.LocalNode()
	if changed && snap.Runtime.WorkerRunning && (local.Metrics.ActiveJobs > 0 || local.Metrics.GUIBusy) {
		a.confirm("保存执行设置", "执行设置变更会重载本机节点，正在本机执行的任务会收到取消请求。", "保存执行设置", save)
	} else {
		save()
	}
}
