package ui

import (
	"cmp"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/protocol"
	"banyan/internal/sshhost"
	native "github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

func (a *App) nodes(c *native.Context, snap state.AppSnapshot) {
	online, running := snap.OnlineAndRunning()
	sshHosts := make(map[string]*sshhost.HostView, len(snap.SSHHosts))
	for i := range snap.SSHHosts {
		sshHosts[snap.SSHHosts[i].Config.ID] = &snap.SSHHosts[i]
	}
	total := len(snap.Nodes) + len(sshHosts)
	for _, node := range snap.Nodes {
		if sshHosts[node.ID] != nil {
			total--
		}
	}
	native.Row(c.Key("device-toolbar")).FillWidth().Gap(theme.Space3).Wrap().AlignItems(native.Center).Children(func() {
		heading(c, "设备")
		label := fmt.Sprintf("%d / %d 在线 · %d 项运行中", online, total, running)
		colors := good
		if snap.Connection != state.Connected || online == 0 {
			colors = neutral
		}
		if snap.Paused {
			label += " · 已暂停"
			colors = bad
		}
		statusPill(c, label, colors)
		hubHost := hubHostLabel(snap.HubURL)
		hubLabel := "调度主机 " + cmp.Or(snap.HubName, hubHost)
		if snap.HubName != "" && snap.HubURL != "" {
			hubLabel = fmt.Sprintf("调度主机 %s · %s", snap.HubName, hubHost)
		}
		muted(c, hubLabel).Grow(1).MinWidth(0).MaxLines(1)
		native.Row(c).Gap(theme.Space2).Shrink(0).Children(func() {
			disabled := snap.Connection != state.Connected || snap.Busy
			label, icon := "全部暂停", iconPause
			if snap.Paused {
				label, icon = "恢复全部", iconPlay
			}
			if action(c, label, icon, false, disabled) {
				a.toggleGlobal(snap)
			}
			if action(c, "添加设备", iconPlus, true, disabled) {
				a.openPair(snap)
				c.Invalidate()
			}
		})
	})
	hasLocal := snap.Prefs.Mode == host.Host || snap.Prefs.Mode == host.Worker
	if total == 0 && !hasLocal {
		card(c).FillWidth().Children(func() {
			muted(c, "设备注册后会显示在这里")
		})
		return
	}
	w, _ := c.Size()
	columns := 2
	if w >= 1310 {
		columns = 3
	}
	if w < 860 {
		columns = 1
	}
	native.Grid(c).FillWidth().Columns(columns).Gap(theme.Space3).Children(func() {
		localID := snap.Runtime.NodeID
		render := func(node state.Node, local bool) {
			sshHost := sshHosts[node.ID]
			if sshHost != nil && !node.Online {
				return
			}
			a.nodeCard(c.Key(node.ID), snap, node, local, sshHost)
			delete(sshHosts, node.ID)
		}
		if hasLocal {
			found := false
			for _, node := range snap.Nodes {
				if node.ID == localID && (snap.Prefs.Mode != host.Host || snap.Runtime.WorkerRunning) {
					render(node, true)
					found = true
					break
				}
			}
			if !found {
				a.localServiceCard(c.Key("local-service"), snap)
			}
		}
		for _, node := range snap.Nodes {
			if !hasLocal || node.ID != localID {
				render(node, false)
			}
		}
		for _, host := range snap.SSHHosts {
			if sshHosts[host.Config.ID] != nil {
				a.sshHostCard(c.Key(host.Config.ID), snap, host)
			}
		}
	})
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
		if menu.Item(label).Disabled(!current || !snap.Runtime.WorkerRunning || snap.Busy).Chosen() {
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

func (a *App) nodeCard(c *native.Context, snap state.AppSnapshot, node state.Node, local bool, sshHost *sshhost.HostView) {
	current := node.Online && snap.Connection == state.Connected
	devicePanel(c, local).Children(func() {
		native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Children(func() {
			native.Icon(c, iconDesktop).Size(16, 16).Shrink(0).TextColor(paletteOf(c).Forest)
			subheading(c, cmp.Or(node.Name, node.ID)).Shrink(1).MinWidth(0).MaxLines(1)
			if local {
				badge(c, "本机", good)
			} else {
				badge(c, "副机", neutral)
			}
			native.Box(c).Grow(1).MinWidth(0)
			if local {
				a.localMenu(c, snap, node, current)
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
				muted(c, strings.Trim(strings.Join([]string{node.OS, node.Arch}, " / "), " /"))
			}
			if node.Role != "" {
				badge(c, schedulerRole(node.Role), neutral)
			}
			if node.Paused || snap.Paused {
				statusPill(c, "已暂停", bad)
			}
		})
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
		native.Box(c).Grow(1)
		native.Box(c).FillWidth().Height(1).Background(paletteOf(c).Line)
		native.Row(c).Gap(6).Wrap().Children(func() {
			if action(c, "查看任务", iconTask, false, false) {
				a.store.FilterJobs(node.ID, "")
				a.store.SetTaskViewMode(state.TaskViewJobs)
				a.tasks.query, a.tasks.narrowDetail = "", false
				a.navigate(jobsPage, snap)
				c.Invalidate()
			}
			if action(c, "派发任务", iconArrow, false, !current || snap.Busy || snap.Submitting) {
				a.openTask(snap, node.ID)
				c.Invalidate()
			}
			refreshing := snap.RefreshingNodes[node.ID]
			refreshLabel := "刷新能力"
			if refreshing {
				refreshLabel = "正在刷新…"
			}
			if action(c, refreshLabel, iconRefresh, false, !current || snap.Busy || refreshing) {
				a.store.RefreshNodeCapabilities(node.ID)
			}
			label, icon := "暂停接单", iconPause
			if node.Paused {
				label, icon = "恢复接单", iconPlay
			}
			if action(c, label, icon, false, !current || snap.Busy || local && !snap.Runtime.WorkerRunning) {
				a.toggleNode(snap, node)
			}
		})
	})
}

func (a *App) toggleGlobal(snap state.AppSnapshot) {
	if snap.Busy || snap.Connection != state.Connected {
		return
	}
	if snap.Paused {
		a.store.SetPause("", false)
		return
	}
	a.confirm("全部暂停", "主机将停止分派新任务。正在执行的图形和插件任务会收到取消请求。", "全部暂停",
		func() { a.store.SetPause("", true) })
}

func (a *App) toggleNode(snap state.AppSnapshot, node state.Node) {
	if snap.Busy || snap.Connection != state.Connected || !node.Online {
		return
	}
	if node.Paused {
		a.store.SetPause(node.ID, false)
		return
	}
	a.confirm("暂停接单", "此设备将停止接收新任务。正在执行的图形和插件任务会收到取消请求。", "暂停接单",
		func() { a.store.SetPause(node.ID, true) })
}

func (a *App) openPair(snap state.AppSnapshot) {
	if snap.Busy || snap.Connection != state.Connected {
		return
	}
	a.page, a.pairOpen, a.pairTab = nodesPage, true, 0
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
	a.store.CreatePair()
}

func (a *App) pairDialog(c *native.Context, snap state.AppSnapshot) {
	if !a.pairOpen && a.sshForm != nil {
		a.sshForm = nil
		a.store.ClearSSHTest()
	}
	modalDialog(c, "pair", &a.pairOpen, func() {
		width, _ := c.Size()
		modalWidth := min(540, max(360, width-64))
		if a.deviceTab == 1 {
			a.sshDeviceForm(c, snap)
			return
		}
		remaining := snap.Pair.ExpiresAt.Sub(c.Now())
		active := snap.Pair.Code != "" && remaining > 0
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
		native.Column(c).Width(modalWidth).Gap(theme.Space3).Children(func() {
			native.Row(c).FillWidth().AlignItems(native.Center).Justify(native.SpaceBetween).Gap(theme.Space2).Children(func() {
				subheading(c, "添加设备")
				switch {
				case active:
					statusPill(c, "剩余 "+remainingText(remaining), good)
					c.After(time.Second)
				case snap.Busy:
					busyLine(c, "正在生成…")
				case snap.Pair.Code != "":
					statusPill(c, "配对码已过期", caution)
				}
			})
			if snap.Notice.Error {
				banner(c, snap.Notice.Message, bad)
			}
			a.deviceTabs(c, snap)
			smoothSegmented(c, "pair-mode", &a.pairTab, "加入方式", false, "桌面端配对", "Linux 命令行加入").AlignSelf(native.Start)
			native.Column(c.Key(a.pairTab)).FillWidth().Gap(theme.Space3).Children(func() {
				if a.pairTab == 0 {
					a.pairCodeCard(c, snap, active, generateDisabled)
				}
				if a.pairTab == 0 || len(addresses) > 1 {
					a.pairAddressCard(c, addresses)
				}
				if warnAddress {
					banner(c, "当前监听地址不可从局域网访问，请检查主机的监听地址", caution)
				}
				if a.pairTab == 1 {
					a.pairCommandCard(c, snap, active, generateDisabled)
				}
			})
			native.Box(c).FillWidth().Height(1).Background(paletteOf(c).Line)
			native.Row(c).FillWidth().Justify(native.SpaceBetween).AlignItems(native.Center).Gap(theme.Space2).Children(func() {
				if action(c, "生成新码", iconRefresh, false, generateDisabled) {
					a.store.CreatePair()
				}
				if secondary(c, "关闭", false) {
					a.pairOpen = false
					c.Invalidate()
				}
			})
		})
	})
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
			if snap.Pair.Code != "" {
				label, button, colors = "配对码已过期，重新生成后即可配对", "重新生成", caution
			}
			ink, background := colors.colors(c)
			native.Row(c).FillWidth().MinHeight(68).Padding(theme.Space2, theme.Space4).Gap(theme.Space2).
				AlignItems(native.Center).Background(background).Border(1, paletteOf(c).Line).Radius(theme.Control).Children(func() {
				text(c, label).FontSize(theme.Small).TextColor(ink).Grow(1).MinWidth(0)
				if action(c, button, iconRefresh, true, generateDisabled) {
					a.store.CreatePair()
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
					a.store.CreatePair()
				}
			})
		})
		return
	}

	a.codeBlock(c, &a.pairCommandPane, linuxJoin(a.pairAddress, snap.Pair.Code), codeBlockOptions{
		Key: "pair-preview", Title: "Linux 终端", Badge: "bash", Label: "加入命令预览", Language: editor.LanguageFor("join.sh"),
		CopyID: "pair-command", CopyLabel: "复制加入命令", CopyToast: "已复制加入命令", CopyDisabled: snap.Busy || a.pairAddress == "",
	})
	muted(c, "需在目标 Linux 主机安装 banyan、curl 和 jq").FontSize(12)
}

func linuxJoin(address, code string) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	return fmt.Sprintf(
		"hub=%s\n"+
			"if [ ! -e banyan.json ] && token=$(curl -fsS \\\n"+
			"  -H 'Content-Type: application/json' \\\n"+
			"  -d '%s' \"$hub/api/pair/claim\" \\\n"+
			"  | jq -er .token) && [ -n \"$token\" ]; then\n"+
			"  banyan init --preset linux-server \\\n"+
			"    --hub-url \"$hub\" --token \"$token\" &&\n"+
			"  (unset token; banyan worker --config banyan.json)\n"+
			"fi\nunset token", quote(strings.TrimRight(address, "/")), fmt.Sprintf(`{"code":"%s"}`, code))
}
