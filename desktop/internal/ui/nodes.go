package ui

import (
	"cmp"
	"encoding/base64"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/bridge"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	"banyan/internal/sshhost"
	native "github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

func (a *App) nodes(c *native.Context, snap state.AppSnapshot, entries []deviceEntry) {
	restricted := snap.Access.Scope == "viewer" || snap.Access.Scope == "operator"
	view := &a.devices
	disabled := snap.Connection != state.Connected || snap.Busy
	online, running := deviceTotals(entries)
	native.Row(c.Key("device-toolbar")).FillWidth().Wrap().Gap(theme.Space2).AlignItems(native.Center).Children(func() {
		native.Column(c).Grow(1).MinWidth(170).Gap(theme.Space1).Children(func() {
			heading(c, "设备")
			if snap.WorkerOnly {
				badge(c, "仅执行权限", neutral)
				return
			}
			native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Children(func() {
				statusDot(c, fmt.Sprintf("%d / %d 台在线", online, len(entries)), good)
				if ghostAction(c, fmt.Sprintf("%d 项任务运行中", running)) {
					a.deviceJobs(snap, "", protocol.Running, "")
				}
			})
		})
		if snap.WorkerOnly {
			return
		}
		if restricted {
			badge(c, snap.Access.Scope, neutral)
		} else if action(c, "添加设备", iconDevice, false, disabled) {
			a.openPair(snap)
			c.Invalidate()
		}
		if snap.Access.Scope != "viewer" && action(c, "新建任务", iconPlus, true, disabled || snap.Paused || snap.GlobalDrain || snap.Submitting) {
			a.openTask(snap, "")
		}
		if restricted {
			return
		}
		native.PopoverMenuButton(c.Key("cluster-menu"), "集群管理", func(m *native.Menu) {
			if m.Item("节点令牌").Disabled(disabled).Chosen() {
				a.openNodeTokens()
			}
			pauseLabel := "全部暂停"
			if snap.Paused {
				pauseLabel = "恢复全部"
			}
			if m.Item(pauseLabel).Disabled(disabled).Chosen() {
				a.toggleGlobal(snap)
			}
			drainLabel, drainOp := "进入全局维护", "drain"
			if snap.GlobalDrain {
				drainLabel, drainOp = "退出全局维护", "resume"
			}
			if m.Item(drainLabel).Disabled(disabled).Chosen() {
				a.store.Maintenance("", drainOp)
			}
			if m.Item("全局紧急停止").Disabled(disabled).Chosen() {
				a.confirm("紧急停止", "将暂停整个集群的派发，并取消所有未完成任务。", "停止并取消", func() { a.store.Maintenance("", "stop") })
			}
		}).MinHeight(34).FontSize(theme.Small)
	})
	if snap.Paused {
		native.Row(c).FillWidth().Padding(theme.Space2, theme.Space3).Gap(theme.Space2).AlignItems(native.Center).Background(paletteOf(c).RedSurface).Radius(theme.Control).Children(func() {
			text(c, "已暂停派发新任务").Grow(1).TextColor(paletteOf(c).Red)
			if !snap.WorkerOnly && !restricted && secondary(c, "恢复全部", disabled) {
				a.toggleGlobal(snap)
			}
		})
	}
	if snap.GlobalDrain {
		msg := "集群处于维护模式，已停止派发新任务"
		if snap.Drained {
			msg = "集群已排空，可安全维护"
		}
		native.Row(c.Key("drain-banner")).FillWidth().Padding(theme.Space2, theme.Space3).Gap(theme.Space2).
			AlignItems(native.Center).Background(paletteOf(c).AmberSurface).Radius(theme.Control).Children(func() {
			native.Icon(c, iconWarning).Size(16, 16).Shrink(0).TextColor(paletteOf(c).Amber)
			text(c, msg).Grow(1).TextColor(paletteOf(c).Amber)
			if !snap.WorkerOnly && !restricted && secondary(c, "退出全局维护", disabled) {
				a.store.Maintenance("", "resume")
			}
		})
	}
	if snap.WorkerOnly {
		a.devices = deviceView{}
		for _, d := range entries {
			a.nodeCard(c.Key(d.node.ID), snap, d.node, d.local, nil, false, nil)
		}
		if len(entries) == 0 {
			a.localServiceCard(c, snap)
		}
		return
	}
	names := []string{"全部", "运行中", "空闲", "暂停接单", "离线"}
	var counts [5]int
	var visible []deviceEntry
	for _, d := range entries {
		if !d.matches(view.query) {
			continue
		}
		matches := d.states(snap.Paused)
		for i, on := range matches {
			if on {
				counts[i]++
			}
		}
		if matches[view.filter] {
			visible = append(visible, d)
		}
	}
	for i, name := range names {
		names[i] = fmt.Sprintf("%s %d", name, counts[i])
	}
	native.Row(c.Key("device-filters")).FillWidth().Wrap().AlignItems(native.Center).Gap(theme.Space2).Children(func() {
		smoothSegmented(c, "device-states", &view.filter, "设备状态", false, names...)
		native.Box(c).Grow(1)
		native.SearchField(c.Key("device-query"), &view.query).Label("搜索设备").Placeholder("搜索设备或能力").Width(180).MinHeight(34)
		smoothSegmented(c, "device-layout", &view.layout, "设备视图", false, "卡片", "列表")
	})
	if !restricted && (snap.BridgeAddr != "" || len(snap.Regions) > 0) {
		insetRow(c.Key("relay-bar")).Wrap().Gap(theme.Space2).Padding(theme.Space2, theme.Space3).Children(func() {
			if snap.BridgeReady {
				statusDot(c, "中继就绪", good)
			} else {
				statusDot(c, "等待中继", caution)
			}
			for _, region := range snap.Regions {
				if !region.Ready {
					badge(c, region.Name+" · 等待连接", caution)
					continue
				}
				label := fmt.Sprintf("%s · %d ms", region.Name, region.HandshakeMS)
				badge(c, label, good)
			}
		})
	}
	showLocal := (snap.Prefs.Mode == host.Host || snap.Prefs.Mode == host.Worker) && (len(entries) == 0 || !entries[0].local) && view.filter == 0 && strings.TrimSpace(view.query) == ""
	if len(visible) == 0 && !showLocal {
		card(c).FillWidth().Children(func() {
			if len(entries) == 0 {
				var cta string
				var onAdd func()
				if !restricted && !disabled {
					cta = "添加设备"
					onAdd = func() {
						a.openPair(snap)
						c.Invalidate()
					}
				}
				emptyState(c, iconDevice, "还没有接入设备", "添加局域网副机或 SSH 云主机，分担构建与 Agent 任务", cta, onAdd)
				return
			}
			emptyState(c, iconSearch, "没有匹配的设备", "试试其他关键词或切换设备状态筛选", "清除筛选", func() {
				view.query, view.filter = "", 0
				c.Invalidate()
			})
		})
		return
	}
	w, _ := c.Size()
	columns := 1
	if view.layout == 0 {
		switch {
		case w >= 1240:
			columns = 3
		case w >= 860:
			columns = 2
		}
	}
	native.Grid(c).FillWidth().Columns(columns).Gap(theme.Space3).Children(func() {
		if showLocal {
			a.localServiceCard(c.Key("local-service"), snap)
		}
		for _, d := range visible {
			a.deviceTile(c.Key(d.node.ID), snap, d, view.layout == 1)
		}
	})
}

func localConnectionNote(c *native.Context, snap state.AppSnapshot) {
	s := snap.Runtime.Connection
	if s.LastReason == "" || !snap.Runtime.WorkerRunning {
		return
	}
	label := fmt.Sprintf("%s · 已重试 %d 次", s.LastReason, s.Retries)
	switch {
	case s.Connected:
		label = "已恢复 · 上次断开原因为" + label
	case !s.NextRetry.IsZero():
		label += " · 下次重试 " + s.NextRetry.Local().Format("15:04:05")
	case s.Stopped:
		label += " · 自动重连已停止"
	default:
		label += " · 正在重连"
	}
	muted(c, label)
}

func (a *App) localServiceCard(c *native.Context, snap state.AppSnapshot) {
	devicePanel(c, true).Children(func() {
		native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Children(func() {
			native.Icon(c, iconDesktop).Size(16, 16).TextColor(paletteOf(c).Forest)
			subheading(c, cmp.Or(snap.NodeName, "本机服务")).Grow(1).MinWidth(0).MaxLines(1)
			badge(c, "本机", good)
			a.localMenu(c, snap, state.Node{}, false)
		})
		native.Row(c).Gap(theme.Space2).Wrap().Children(func() {
			switch {
			case snap.Runtime.WorkerRunning:
				statusPill(c, "等待设备注册", caution)
			case snap.Prefs.Mode != host.Host || !snap.Runtime.HubRunning:
				statusPill(c, "本机执行已停止", neutral)
			}
			if snap.Runtime.HubRunning {
				hubLabel := "主机运行中"
				if snap.Runtime.ExternalHub {
					hubLabel = "本机 Hub 运行中（外部服务）"
				}
				statusPill(c, hubLabel, good)
				if snap.Prefs.Mode == host.Host && !snap.Runtime.WorkerRunning {
					statusPill(c, "仅调度 · 未启用本机接单", neutral)
				}
			}
		})
		localConnectionNote(c, snap)
		if snap.Runtime.ListenAddr != "" {
			muted(c, snap.Runtime.ListenAddr).Font(theme.Mono).Selectable()
		}
	})
}

func (a *App) localMenu(c *native.Context, snap state.AppSnapshot, node state.Node, current bool) {
	native.PopoverMenuButton(c.Key("local-menu"), "本机管理", func(menu *native.Menu) {
		label := "暂停本机接单"
		if node.Paused {
			label = "恢复本机接单"
		}
		if !snap.WorkerOnly && menu.Item(label).Disabled(!current || !snap.Runtime.WorkerRunning || snap.Busy || snap.Paused).Chosen() {
			a.toggleNode(snap, node)
		}
		if snap.Runtime.WorkerRunning {
			if menu.Item("停止本机执行").Disabled(snap.Busy).Chosen() {
				a.confirm("停止本机执行", "正在执行的本机任务将被取消。", "停止执行", func() { a.store.SetLocalWorkerEnabled(false) })
			}
		} else if menu.Item("启动本机执行").Disabled(snap.Busy || snap.Runtime.Mode == "").
			Tooltip("本机服务未运行时，请先重启服务").Chosen() {
			a.store.SetLocalWorkerEnabled(true)
		}
		if snap.Runtime.ExternalHub {
			if menu.Item("重启本机执行").Disabled(snap.Busy || !snap.Runtime.WorkerRunning).Chosen() {
				a.confirm("重启本机执行", "正在执行的本机任务将被取消。", "重启本机执行", a.store.RestartLocal)
			}
		} else if menu.Item("重启服务").Disabled(snap.Busy).Chosen() {
			if snap.Runtime.WorkerRunning || snap.Runtime.HubRunning {
				a.confirm("重启本机服务", "重启期间连接将中断，正在执行的本机任务将被取消。", "重启服务", a.store.RestartLocal)
			} else {
				a.store.RestartLocal()
			}
		}
	}).MinHeight(30).FontSize(12)
}

func devicePanel(c *native.Context, local bool) native.Element {
	p := paletteOf(c)
	panel := card(c).MinWidth(0)
	border := p.Line
	if local {
		border = p.LocalBorder
	}
	hoverSurface(c, panel, p.Surface, border, false, false)
	return panel
}

func hubHostLabel(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		return u.Host
	}
	return rawURL
}

func (a *App) nodeCard(c *native.Context, snap state.AppSnapshot, node state.Node, local bool, sshHost *sshhost.HostView, embedded bool, active []protocol.WatchdogJobHealth) {
	current := node.Online && snap.Connection == state.Connected
	container := func(build func()) {
		if embedded {
			native.Column(c).FillWidth().MinWidth(0).Gap(theme.Space3).Children(build)
			return
		}
		devicePanel(c, local).Children(build)
	}
	container(func() {
		native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Children(func() {
			native.Icon(c, iconDesktop).Size(16, 16).Shrink(0).TextColor(paletteOf(c).Forest)
			name := cmp.Or(node.Name, node.ID)
			if local {
				name = cmp.Or(snap.Runtime.NodeName, name)
			}
			subheading(c, name).Shrink(1).MinWidth(0).MaxLines(1)
			if local {
				badge(c, "本机", good)
			} else {
				badge(c, "副机", neutral)
			}
			native.Box(c).Grow(1).MinWidth(0)
			if local {
				a.localMenu(c, snap, node, current)
			} else if !snap.WorkerOnly {
				if native.Button(c.Key("manage-capabilities"), "管理能力").MinHeight(30).FontSize(12).
					Disabled(!current || snap.Busy).Clicked() {
					a.openNodeConfig(node)
					c.Invalidate()
				}
			}
			if sshHost != nil {
				a.sshHostMenu(c, snap, *sshHost)
			}
		})
		if node.RemoteAddr != "" || (node.ID != "" && node.ID != node.Name) {
			identity := cmp.Or(node.ID, node.RemoteAddr)
			if node.ID != "" && node.RemoteAddr != "" {
				identity = node.ID + " · " + node.RemoteAddr
			}
			muted(c, identity).Font(theme.Mono).FontSize(12).MaxLines(1)
		}
		if node.HardwareChanged {
			statusPill(c, "硬件指纹变化，请核对设备", caution)
		}
		native.Row(c).Wrap().Gap(theme.Space2).AlignItems(native.Center).Children(func() {
			if sshHost != nil {
				badge(c, sshModeLabel(sshHost.Config.Mode), good)
			}
			switch {
			case snap.Connection != state.Connected:
				statusPill(c, "等待更新", neutral)
			case node.Online:
				statusPill(c, "在线", good)
			default:
				statusPill(c, "离线", neutral)
			}
			if node.OS != "" || node.Arch != "" {
				muted(c, strings.Trim(strings.Join([]string{platformName(node.OS), node.Arch}, " · "), " ·"))
			}
			if node.Role != "" {
				badge(c, schedulerRole(node.Role), neutral)
			}
			if node.Draining {
				if node.Drained {
					statusPill(c, "可维护", good)
				} else {
					statusPill(c, "正在排空", caution)
				}
			}
			if node.Paused || snap.Paused {
				statusPill(c, "已暂停", bad)
			}
		})
		if local {
			localConnectionNote(c, snap)
		}
		if n := node.Network; n.Path != "" {
			parts := []string{networkPathLabel(n.Path)}
			if n.Region != "" {
				parts = append([]string{n.Region}, parts...)
			}
			if n.RTTMillis > 0 {
				parts = append(parts, fmt.Sprintf("延迟 %.1f ms", n.RTTMillis))
			}
			if n.ToWorker > 0 || n.ToHub > 0 {
				parts = append(parts, fmt.Sprintf("下行 %s/s · 上行 %s/s", bytesLabel(n.ToWorker), bytesLabel(n.ToHub)))
			}
			if n.Reconnects > 0 {
				parts = append(parts, fmt.Sprintf("10 分钟重连 %d 次", n.Reconnects))
			}
			muted(c, strings.Join(parts, " · "))
		}
		sample := node.Metrics
		progress(c, "CPU", fmt.Sprintf("%.0f%%", sample.CPUPercent), sample.CPUPercent, current)
		mem := 100 * float64(sample.MemUsedMB) / float64(max(1, sample.MemTotalMB))
		progress(c, "内存", fmt.Sprintf("%.0f%% · %s / %s", mem, bytesLabel(sample.MemUsedMB<<20), bytesLabel(sample.MemTotalMB<<20)),
			mem, current && sample.MemTotalMB > 0)
		native.Row(c).Wrap().Gap(theme.Space2).Children(func() {
			if current {
				label, colors := desktopState(sample.InteractiveDesktopOK, sample.DesktopWarning)
				statusPill(c, label, colors)
				muted(c, fmt.Sprintf("%d 项运行中", sample.ActiveJobs))
			}
			for _, plugin := range node.Plugins {
				badge(c, plugin, neutral)
			}
			if current {
				for _, agent := range node.Agents {
					switch agent.Status {
					case protocol.AgentReady:
						statusPill(c, agent.Name, good)
					case protocol.AgentDegraded:
						statusPill(c, agent.Name+" · 未就绪", caution)
					}
				}
			}
			if devices := node.Devices; current && devices != nil {
				if devices.GPUAvailable {
					statusPill(c, "GPU", good)
				}
				if devices.DockerReady {
					statusPill(c, "Docker", good)
				}
				if devices.ADBAuthorized > 0 {
					statusPill(c, fmt.Sprintf("ADB · %d 台", devices.ADBAuthorized), good)
				}
			}
		})
		if pin := node.DeviceFingerprint; pin != "" {
			line := "公钥 " + pin[:min(12, len(pin))]
			if hw := node.HardwareFingerprint; hw != "" {
				line += " · 硬件 " + hw[:min(12, len(hw))]
			}
			muted(c, line).Font(theme.Mono).FontSize(12).Selectable()
		}
		if snap.WorkerOnly {
			return
		}
		if len(active) > 0 {
			native.Column(c.Key("node-active-jobs")).FillWidth().Gap(theme.Space1).Children(func() {
				for _, j := range active {
					insetRow(c.Key(j.JobID)).Padding(theme.Space2, theme.Space3).Children(func() {
						statusDot(c, "运行中", good)
						text(c, activityTitle(j)).FontWeight(550).Grow(1).MinWidth(0).MaxLines(1)
						if secondary(c, "查看日志", false) {
							a.deviceJobs(snap, j.NodeID, "", j.JobID)
						}
					})
				}
			})
		}
		if !embedded {
			native.Box(c).Grow(1)
		}
		native.Box(c).FillWidth().Height(1).Background(paletteOf(c).Line)
		native.Row(c).Gap(theme.Space2).Wrap().AlignItems(native.Center).Children(func() {
			canDispatch := current && !snap.Busy && !snap.Submitting && acceptingTasks(node) && !snap.Paused && canDispatchTo(snap, node.ID)
			if snap.Access.Scope != "viewer" {
				if action(c, "派发任务", iconArrow, canDispatch, !canDispatch) {
					a.openTask(snap, node.ID)
					c.Invalidate()
				}
			}
			if action(c, "查看任务", iconTask, false, false) {
				a.deviceJobs(snap, node.ID, "", "")
				c.Invalidate()
			}
			if snap.Access.Scope == "viewer" || snap.Access.Scope == "operator" {
				return
			}
			refreshing := snap.RefreshingNodes[node.ID]
			refreshLabel := "刷新能力"
			if refreshing {
				refreshLabel = "正在刷新…"
			}
			if action(c, refreshLabel, iconRefresh, false, !current || snap.Busy || refreshing) {
				a.store.RefreshNodeCapabilities(node.ID)
			}
			if node.Paused && !snap.Paused && secondary(c, "恢复接单", !current || snap.Busy) {
				a.toggleNode(snap, node)
			}
			if node.NodeDrain && secondary(c, "退出维护", snap.Busy || snap.Connection != state.Connected) {
				a.store.Maintenance(node.ID, "resume")
			}
			native.Box(c).Grow(1).MinWidth(0)
			a.nodeMaintenanceMenu(c, snap, node, local, current)
		})
	})
}

func (a *App) nodeMaintenanceMenu(c *native.Context, snap state.AppSnapshot, node state.Node, local, current bool) {
	maintDisabled := snap.Busy || snap.Connection != state.Connected
	native.PopoverMenuButton(c.Key("node-maintenance"), "维护操作", func(menu *native.Menu) {
		if !local {
			label := "暂停接单"
			if node.Paused {
				label = "恢复接单"
			}
			if menu.Item(label).Disabled(!current || snap.Busy || snap.Paused).Chosen() {
				a.toggleNode(snap, node)
			}
		}
		drainLabel, drainOp := "进入维护", "drain"
		if node.NodeDrain {
			drainLabel, drainOp = "退出维护", "resume"
		}
		if menu.Item(drainLabel).Disabled(maintDisabled).Chosen() {
			a.store.Maintenance(node.ID, drainOp)
		}
		if menu.Item("紧急停止").Disabled(maintDisabled).Chosen() {
			target := cmp.Or(node.Name, node.ID)
			a.confirm("紧急停止", "将暂停 "+target+" 的派发，并取消所有未完成任务。", "停止并取消", func() { a.store.Maintenance(node.ID, "stop") })
		}
	}).MinHeight(34).FontSize(theme.Small)
}

func (a *App) toggleGlobal(snap state.AppSnapshot) {
	if snap.WorkerOnly || snap.Busy || snap.Connection != state.Connected {
		return
	}
	if snap.Paused {
		a.store.SetPause("", false)
		return
	}
	a.confirm("全部暂停", pauseImpact(snap, "", "所有设备"), "全部暂停",
		func() { a.store.SetPause("", true) })
}

func (a *App) toggleNode(snap state.AppSnapshot, node state.Node) {
	if snap.WorkerOnly || snap.Busy || snap.Connection != state.Connected || !node.Online || snap.Paused {
		return
	}
	if node.Paused {
		a.store.SetPause(node.ID, false)
		return
	}
	a.confirm("暂停接单", pauseImpact(snap, node.ID, cmp.Or(node.Name, node.ID)), "暂停接单",
		func() { a.store.SetPause(node.ID, true) })
}

func pauseImpact(snap state.AppSnapshot, nodeID, name string) string {
	body := name + "将停止接收新任务。正在执行的图形和插件任务会收到取消请求，其他任务会继续。"
	if snap.Watchdog == nil || snap.WatchdogError != "" {
		return body
	}
	var affected []string
	for _, job := range snap.Watchdog.ActiveJobs {
		if (nodeID == "" || job.NodeID == nodeID) && job.CancelOnPause {
			affected = append(affected, activityTitle(job))
		}
	}
	if len(affected) > 0 {
		body += fmt.Sprintf("\n当前涉及 %d 项任务，%s。", len(affected), strings.Join(affected[:min(3, len(affected))], "、"))
	}
	return body
}

func (a *App) openPair(snap state.AppSnapshot) {
	if snap.WorkerOnly || snap.Busy || snap.Connection != state.Connected {
		return
	}
	a.page, a.pairOpen, a.pairTab = nodesPage, true, 0
	a.pairScope = hub.PairScopeWorker
	a.inviteScope, a.inviteTarget = "worker", ""
	a.deviceTab, a.sshForm = 0, nil
	a.store.ClearSSHTest()
	a.pairCommandPane = codePane{}
	a.pairAddress = snap.HubURL
	if len(snap.Runtime.Addresses) > 0 {
		a.pairAddress = snap.Runtime.Addresses[0]
	}
	delete(a.copied, "pair-code")
	delete(a.copied, "pair-address")
	delete(a.copied, "pair-command")
	a.store.CreatePairWithScope(a.pairScope)
}

var pairScopes = []choice{
	{hub.PairScopeWorker, "副机接入（仅执行权限，推荐）"},
	{hub.PairScopeAdmin, "控制端接入（完整管理权限）"},
}

func (a *App) selectedPairScope() string {
	if a.pairTab == 1 {
		return hub.PairScopeWorker
	}
	return cmp.Or(a.pairScope, hub.PairScopeWorker)
}

// Animate the overlay as a unit so the backdrop fades with the dialog.
// The panel itself is nested in a new parent, so its Enter would be skipped.
func pairModal(c *native.Context, open *bool, content func()) {
	native.DialogBase(c.Key("pair"), open, func(backdrop, panel native.Element) {
		t := c.Theme()
		width, height := c.Size()
		backdrop.Background(native.RGBA(0, 0, 0, 0.4)).Transition(native.ElementTransition{
			Duration: 160 * time.Millisecond, Ease: native.EaseOut,
			Enter: &native.Motion{}, Exit: &native.Motion{}, ExitDuration: 100 * time.Millisecond,
		})
		panel.Padding(t.Space(5)).Gap(t.Space(3)).Radius(t.Space(2.5)).Background(t.Background).
			MaxWidth(width-t.Space(10)).MaxHeight(height-t.Space(10)).
			Shadow(0, 10, 30, 0, native.RGBA(0, 0, 0, 0.3)).
			Clip()
		if t.Dark {
			p := paletteOf(c)
			panel.Background(p.ModalBg).Border(1, p.Line)
		}
		entered := native.Local(panel, "entered", func() bool { return c.Preferences().ReduceMotion })
		pose := native.Pose{}
		if !*entered {
			*entered = true
			pose.Y = 8
			c.Invalidate()
		}
		panel.AnimatePose(pose, native.Animation{Duration: 180 * time.Millisecond, Ease: native.EaseOut})
		content()
	})
}

// Only fade the new content. Moving or resizing the viewport also moves the
// tabs under the pointer when switching between short and long forms.
var pairContentTransition = native.ElementTransition{
	Duration: 120 * time.Millisecond, Ease: native.EaseOut,
	Colors: true, Enter: &native.Motion{Opacity: 0.55},
}

func (a *App) pairDialog(c *native.Context, snap state.AppSnapshot) {
	if !a.pairOpen && a.sshForm != nil {
		a.sshForm = nil
		a.store.ClearSSHTest()
	}
	pairModal(c, &a.pairOpen, func() {
		width, height := c.Size()
		modalWidth := min(540, max(0, width-64))
		modalHeight := min(540, max(0, height-88))
		remaining := snap.Pair.ExpiresAt.Sub(c.Now())
		validCode := snap.Pair.Code != "" && remaining > 0
		generateDisabled := snap.Busy || snap.Connection != state.Connected
		addresses := snap.Runtime.Addresses
		if !slices.Contains(addresses, a.pairAddress) {
			address := snap.HubURL
			if len(addresses) > 0 {
				address = addresses[0]
			}
			a.setPairAddress(address)
		}
		warnAddress := len(addresses) == 0 && snap.Prefs.Mode == host.Host
		native.Column(c).Size(modalWidth, modalHeight).Gap(theme.Space3).Children(func() {
			native.Row(c).FillWidth().MinHeight(28).AlignItems(native.Center).Justify(native.SpaceBetween).Gap(theme.Space2).Children(func() {
				if a.deviceTab == 1 && a.sshForm != nil && a.sshForm.original.Config.ID != "" {
					subheading(c, "编辑 SSH 云主机")
					return
				}
				subheading(c, "添加设备")
				if a.deviceTab == 1 || a.pairTab == 2 {
					return
				}
				switch {
				case validCode && cmp.Or(snap.Pair.Scope, hub.PairScopeAdmin) == a.selectedPairScope():
					statusPill(c, "剩余 "+remainingText(remaining), good)
					c.After(time.Second)
				case snap.Busy:
					busyLine(c, "正在生成…")
				case snap.Pair.Code != "" && remaining <= 0:
					statusPill(c, "配对码已过期", caution)
				}
			})
			a.deviceTabs(c, snap)
			if a.deviceTab == 1 {
				a.sshDeviceForm(c, snap)
				return
			}
			desktopLabel, linuxLabel := "桌面端配对", "Linux 命令行加入"
			if modalWidth < 420 {
				// Leave room for all three methods with wider fallback fonts.
				desktopLabel, linuxLabel = "桌面配对", "Linux 命令行"
			}
			smoothSegmented(c, "pair-mode", &a.pairTab, "加入方式", false, desktopLabel, linuxLabel, "安全邀请").AlignSelf(native.Start)
			native.Scroll(c.Key(a.pairTab)).FillWidth().Grow(1).MinHeight(0).
				Transition(pairContentTransition).Children(func() {
				native.Column(c).FillWidth().Gap(theme.Space3).Children(func() {
					if snap.Notice.Error {
						banner(c, snap.Notice.Message, bad)
					}
					if a.pairTab == 2 {
						a.invitePanel(c, snap, generateDisabled)
						return
					}
					if a.pairTab == 0 {
						if scope, changed := selectValue(c, "配对权限", a.selectedPairScope(), pairScopes, generateDisabled); changed {
							a.pairScope = scope
							a.store.CreatePairWithScope(scope)
							c.Invalidate()
						}
						if a.selectedPairScope() == hub.PairScopeAdmin {
							banner(c, "控制端可管理设备、派发任务和生成配对码，仅分享给可信管理员。", caution)
						} else {
							muted(c, "副机只接收任务并查看本机状态。")
						}
						active := validCode && cmp.Or(snap.Pair.Scope, hub.PairScopeAdmin) == a.selectedPairScope()
						a.pairCodeCard(c, snap, active, generateDisabled)
					}
					if a.pairTab == 0 || len(addresses) > 1 {
						a.pairAddressCard(c, addresses)
					}
					if warnAddress {
						banner(c, "当前监听地址不可从局域网访问，请检查主机的监听地址", caution)
					}
					if a.pairTab == 1 {
						a.pairCommandCard(c, snap, validCode && snap.Pair.Scope == hub.PairScopeWorker, generateDisabled)
					}
				})
			})
			native.Box(c).FillWidth().Height(1).Background(paletteOf(c).Line)
			native.Row(c).FillWidth().AlignItems(native.Center).Gap(theme.Space2).Children(func() {
				if a.pairTab != 2 && action(c, "生成新码", iconRefresh, false, generateDisabled) {
					a.store.CreatePairWithScope(a.selectedPairScope())
				}
				native.Box(c).Grow(1)
				if secondary(c, "关闭", false) {
					a.pairOpen = false
					c.Invalidate()
				}
			})
		})
	})
}

func (a *App) invitePanel(c *native.Context, s state.AppSnapshot, disabled bool) {
	choices := []choice{{"worker", "副机 · 仅执行"}, {"viewer", "查看 · 设备和任务"}, {"operator", "操作 · 指定节点命令"}, {"admin", "管理 · 完整权限"}}
	if role, changed := selectValue(c, "邀请权限", a.inviteScope, choices, disabled); changed {
		a.inviteScope = role
		a.inviteTarget = ""
	}
	scope := a.inviteScope
	if scope == "operator" {
		field(c, "允许执行命令的节点 ID", "输入节点 ID，* 代表所有节点", &a.inviteTarget, false)
	}
	if len(s.Runtime.Addresses) > 1 {
		a.pairAddressCard(c, s.Runtime.Addresses)
	}
	if s.HubPin != "" {
		insetRow(c.Key("invite-hub-pin")).Padding(theme.Space2, theme.Space3).Children(func() {
			muted(c, "主机指纹").FontSize(12).Shrink(0)
			muted(c, s.HubPin[:min(len(s.HubPin), 16)]+"…").Font(theme.Mono).FontSize(12).Grow(1).MinWidth(0).Selectable()
			if a.copyAction(c, "hub-pin", "复制指纹", false) {
				a.copyText(c, "hub-pin", s.HubPin, "已复制主机指纹")
			}
		})
	}
	if primary(c, "生成一次性邀请", disabled || scope == "operator" && a.inviteTarget == "") {
		a.store.CreateInvite(a.pairAddress, scope, a.inviteTarget)
	}
	if i := s.Invite; i.Link != "" && i.Expires.After(c.Now()) {
		inv, err := bridge.ParseInvite(i.Link)
		if err == nil && inv.Scope == scope && inv.Target == a.inviteTarget && inv.Hub == strings.TrimRight(a.pairAddress, "/") {
			if a.inviteImageKey != i.Link {
				raw, _ := base64.StdEncoding.DecodeString(i.QR)
				a.inviteImage, _ = native.DecodeBitmap(raw)
				a.inviteImageKey = i.Link
			}
			if a.inviteImage != nil {
				native.Box(c).AlignSelf(native.Center).Padding(12).
					Background(theme.Surface).Border(1, paletteOf(c).Line).Radius(theme.Card).Children(func() {
					native.Image(c, a.inviteImage).Size(224, 224).Label("一次性邀请二维码")
				})
			}
			muted(c, "已生成的邀请 · 剩余 "+remainingText(i.Expires.Sub(c.Now()))+" · 请通过可信渠道分享")
			c.After(time.Second)
			if secondary(c, "复制邀请链接", disabled) {
				a.copyText(c, "invite", i.Link, "已复制一次性邀请")
			}
		}
	}
}

func (a *App) pairCodeCard(c *native.Context, snap state.AppSnapshot, active, generateDisabled bool) {
	card(c).FillWidth().Gap(theme.Space2).Children(func() {
		muted(c, "6 位配对码").FontSize(13)
		switch {
		case active:
			copyCode := rowButton(c.Key("pair-code"), "复制配对码", snap.Busy).MinHeight(68).
				Padding(theme.Space3, theme.Space4).Gap(theme.Space3).Radius(theme.Control)
			hoverSurface(c, copyCode, paletteOf(c).Inset, paletteOf(c).Line, false, snap.Busy)
			copyCode.Children(func() {
				native.Text(c, snap.Pair.Code).Font(theme.Mono).FontSize(34).FontWeight(700).
					LetterSpacing(4).TextColor(paletteOf(c).Trunk).Grow(1).SingleLine()
				native.Row(c).Shrink(0).AlignItems(native.Center).Gap(6).Padding(6, 12).
					Background(paletteOf(c).Surface).Border(1, paletteOf(c).Line).Radius(theme.Control).Children(func() {
					label, icon := a.copyFeedback(c, "pair-code", "复制")
					native.Icon(c, icon).Size(14, 14).TextColor(paletteOf(c).Forest)
					native.Text(c, label).FontSize(13).FontWeight(550).TextColor(paletteOf(c).Trunk)
				})
			})
			if copyCode.Clicked() {
				a.copyText(c, "pair-code", snap.Pair.Code, "已复制配对码")
			}
		case snap.Busy:
			native.Row(c).FillWidth().MinHeight(68).Padding(0, theme.Space4).AlignItems(native.Center).
				Background(paletteOf(c).Inset).Radius(theme.Control).Children(func() {
				busyLine(c, "正在生成配对码…")
			})
		default:
			label, button, colors := "暂未生成可用配对码", "生成新码", neutral
			if snap.Pair.Code != "" && !c.Now().Before(snap.Pair.ExpiresAt) {
				label, button, colors = "配对码已过期，重新生成后即可配对", "重新生成", caution
			}
			ink, background := colors.colors(c)
			native.Row(c).FillWidth().MinHeight(68).Padding(theme.Space2, theme.Space4).Gap(theme.Space2).
				AlignItems(native.Center).Background(background).Border(1, paletteOf(c).Line).Radius(theme.Control).Children(func() {
				text(c, label).FontSize(theme.Small).TextColor(ink).Grow(1).MinWidth(0)
				if action(c, button, iconRefresh, true, generateDisabled) {
					a.store.CreatePairWithScope(a.selectedPairScope())
				}
			})
		}
	})
}

func (a *App) setPairAddress(address string) {
	if a.pairAddress != address {
		a.pairAddress = address
		delete(a.copied, "pair-address")
		delete(a.copied, "pair-command")
	}
}

func (a *App) pairAddressCard(c *native.Context, addresses []string) {
	native.Column(c).FillWidth().Gap(theme.Space2).Padding(theme.Space3, theme.Space4).
		Background(paletteOf(c).Surface).Border(1, paletteOf(c).Line).Radius(theme.Card).Children(func() {
		native.Row(c).FillWidth().AlignItems(native.Center).Justify(native.SpaceBetween).Gap(theme.Space2).Children(func() {
			muted(c, "主机地址").FontSize(13)
			if len(addresses) > 1 {
				muted(c, fmt.Sprintf("%d 个可用地址", len(addresses))).FontSize(12)
			}
		})
		native.Row(c).FillWidth().Gap(theme.Space2).AlignItems(native.Center).Children(func() {
			if len(addresses) > 1 {
				addressChoices := make([]choice, 0, len(addresses))
				for _, address := range addresses {
					addressChoices = append(addressChoices, choice{address, address})
				}
				native.Box(c).Grow(1).MinWidth(0).Children(func() {
					if address, changed := selectValue(c, "主机地址", a.pairAddress, addressChoices, false); changed {
						a.setPairAddress(address)
					}
				})
			} else {
				native.Row(c).Grow(1).MinWidth(0).MinHeight(34).Padding(0, theme.Space3).AlignItems(native.Center).
					Background(paletteOf(c).Inset).Border(1, paletteOf(c).Line).Radius(theme.Control).Children(func() {
					native.Text(c, cmp.Or(a.pairAddress, "—")).Font(theme.Mono).FontSize(13).
						TextColor(paletteOf(c).Ink).Selectable().SingleLine()
				})
			}
			if a.copyAction(c, "pair-address", "复制地址", a.pairAddress == "") {
				a.copyText(c, "pair-address", a.pairAddress, "已复制主机地址")
			}
		})
	})
}

func (a *App) pairCommandCard(c *native.Context, snap state.AppSnapshot, active, generateDisabled bool) {
	if !active {
		a.pairCommandPane = codePane{}
		card(c).FillWidth().Children(func() {
			if snap.Busy {
				busyLine(c, "正在生成加入命令…")
				return
			}
			native.Row(c).FillWidth().AlignItems(native.Center).Gap(theme.Space2).Children(func() {
				muted(c, "生成有效配对码后可复制加入命令").Grow(1).MinWidth(0)
				if action(c, "生成新码", iconRefresh, true, generateDisabled) {
					a.store.CreatePairWithScope(hub.PairScopeWorker)
				}
			})
		})
		return
	}

	a.codeBlock(c, &a.pairCommandPane, linuxJoin(a.pairAddress, snap.Pair.Code), codeBlockOptions{
		Key: "pair-preview", Title: "Linux 终端", Badge: "bash", Label: "加入命令预览", Language: editor.LanguageFor("join.sh"),
		CopyID: "pair-command", CopyLabel: "复制加入命令", CopyToast: "已复制加入命令", CopyDisabled: snap.Busy || a.pairAddress == "",
	})
	muted(c, "需在目标 Linux 主机安装支持 --pair-code 的 banyan").FontSize(12)
	if strings.HasPrefix(a.pairAddress, "https://") {
		muted(c, "使用自定义 CA 时，在 Linux 上设置 BANYAN_TLS_CA 为 CA 证书路径。").FontSize(12)
	}
}

func linuxJoin(address, code string) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	return fmt.Sprintf(`(
  hub=%s
  code=%s
  ca=${BANYAN_TLS_CA:-}
  [ ! -e banyan.json ] || exit 1
  banyan init --preset linux-server \
    --hub-url "$hub" --pair-code "$code" \
    ${ca:+--tls-ca "$ca"} || exit
  unset code
  banyan worker --config banyan.json
)`, quote(strings.TrimRight(address, "/")), quote(code))
}
