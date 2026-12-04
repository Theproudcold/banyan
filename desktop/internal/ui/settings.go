package ui

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	native "github.com/egoist/mygo/ui"
)

type settingsForm struct {
	name, workspace, concurrency, cpu, memory, codex, codexArgs string
	saving, advanced, testing                                   bool
	error                                                       string
}

func newSettingsForm(snap state.AppSnapshot) settingsForm {
	cfg := snap.Settings
	return settingsForm{
		name: cfg.NodeName, workspace: cfg.WorkspaceRoot, codex: cfg.CodexBin, codexArgs: strings.Join(cfg.CodexArgs, "\n"),
		concurrency: strconv.Itoa(cfg.MaxConcurrentJobs), cpu: strconv.FormatFloat(cfg.WorkstationMaxCPU, 'f', -1, 64),
		memory: strconv.FormatUint(cfg.WorkstationMinFreeMemMB, 10),
	}
}

func (a *App) settingsPage(c *native.Context, snap state.AppSnapshot) {
	form := &a.settings
	if form.saving && !snap.Busy {
		form.saving = false
		if !snap.Notice.Error {
			advanced := form.advanced
			*form = newSettingsForm(snap)
			form.advanced = advanced
		}
	}
	heading(c, "设置")
	if !snap.Busy {
		form.testing = false
	}
	card(c.Key("connection-settings")).FillWidth().Children(func() {
		native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
			subheading(c, "角色与连接").Grow(1)
			badge(c, modeLabel(snap.Prefs.Mode), neutral)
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
		colors := good
		if snap.HubTest.Error {
			colors = bad
		}
		banner(c, snap.HubTest.Message, colors)
	})
	card(c.Key("system-settings")).FillWidth().Children(func() {
		subheading(c, "系统与托盘")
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
				formText(c, "Codex 可执行文件", &form.codex, snap.Busy)
				formArea(c, "Codex 默认参数（每行一项）", &form.codexArgs, 88, snap.Busy)
			})
		})
		banner(c, form.error, bad)
	})
	native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
		if form.saving {
			busyLine(c, "正在保存执行设置…")
		}
		if primary(c, "保存执行设置", snap.Busy) {
			a.saveSettings(snap)
		}
		if secondary(c, "导出诊断信息", a.picking) {
			a.saveFileWith("导出诊断信息", "banyan-diagnostics.json", "诊断信息已保存", a.store.ExportDiagnostics)
		}
	})
}

func preferenceSwitch(c *native.Context, label, description string, value *bool, disabled bool) bool {
	changed := false
	native.Row(c).FillWidth().Gap(theme.Space3).AlignItems(native.Center).Padding(theme.Space2, theme.Space3).
		Background(theme.SurfaceHover).Radius(theme.Control).Children(func() {
		native.Column(c).Grow(1).MinWidth(0).Children(func() {
			text(c, label).FontWeight(550)
			muted(c, description)
		})
		changed = native.Switch(c, value).Label("切换" + label).Disabled(disabled).Changed()
	})
	return changed
}

func (a *App) saveSettings(snap state.AppSnapshot) {
	form := &a.settings
	form.error = ""
	concurrency, concurrencyErr := strconv.Atoi(strings.TrimSpace(form.concurrency))
	cpu, cpuErr := strconv.ParseFloat(strings.TrimSpace(form.cpu), 64)
	memory, memoryErr := strconv.ParseUint(strings.TrimSpace(form.memory), 10, 64)
	switch {
	case strings.TrimSpace(form.name) == "" || strings.TrimSpace(form.workspace) == "":
		form.error = "请填写设备名称和工作目录"
	case concurrencyErr != nil || concurrency < 0:
		form.error = "最大并发任务数须为非负整数"
	case cpuErr != nil || !(cpu >= 0 && cpu <= 100):
		form.error = "CPU 保护上限须在 0 到 100 之间"
	case memoryErr != nil:
		form.error = "最低可用内存须为非负整数"
	}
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
		!slices.Equal(core.CodexArgs, snap.Settings.CodexArgs)
	local, _ := snap.LocalNode()
	if changed && snap.Runtime.WorkerRunning && (local.Metrics.ActiveJobs > 0 || local.Metrics.GUIBusy) {
		a.confirm("保存执行设置", "执行设置变更会重载本机节点，正在本机执行的任务会收到取消请求。", "保存执行设置", save)
	} else {
		save()
	}
}
