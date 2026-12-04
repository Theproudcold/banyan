package ui

import (
	"cmp"
	"fmt"
	"strings"
	"time"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	native "github.com/egoist/mygo/ui"
)

func (a *App) nodes(c *native.Context, snap state.AppSnapshot) {
	online, running := snap.OnlineAndRunning()
	native.Row(c.Key("device-toolbar")).FillWidth().Gap(theme.Space3).Wrap().AlignItems(native.Center).Children(func() {
		heading(c, "设备")
		label := fmt.Sprintf("%d / %d 在线 · %d 项运行中", online, len(snap.Nodes), running)
		colors := good
		if snap.Connection != state.Connected || online == 0 {
			colors = neutral
		}
		if snap.Paused {
			label += " · 已暂停"
			colors = bad
		}
		statusPill(c, label, colors)
		muted(c, cmp.Or(snap.HubName, snap.HubURL)).Grow(1).MinWidth(0).MaxLines(1)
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
	if len(snap.Nodes) == 0 && !hasLocal {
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
		if hasLocal {
			found := false
			for _, node := range snap.Nodes {
				if node.ID == localID {
					a.nodeCard(c.Key(node.ID), snap, node, true)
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
				a.nodeCard(c.Key(node.ID), snap, node, false)
			}
		}
	})
}

func (a *App) localServiceCard(c *native.Context, snap state.AppSnapshot) {
	devicePanel(c, true).Children(func() {
		native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Children(func() {
			native.Icon(c, iconDesktop).Size(16, 16).TextColor(theme.Forest)
			subheading(c, cmp.Or(snap.NodeName, "本机服务")).Grow(1).MinWidth(0).MaxLines(1)
			badge(c, "本机", good)
			a.localMenu(c, snap, state.Node{}, false)
		})
		native.Row(c).Gap(theme.Space2).Wrap().Children(func() {
			if snap.Runtime.WorkerRunning {
				statusPill(c, "等待设备注册", caution)
			} else {
				statusPill(c, "本机执行已停止", neutral)
			}
			if snap.Runtime.HubRunning {
				statusPill(c, "主机运行中", good)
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
		if menu.Item("重启服务").Disabled(snap.Busy).Chosen() {
			if snap.Runtime.WorkerRunning || snap.Runtime.HubRunning {
				a.confirm("重启本机服务", "重启期间连接将中断，正在执行的本机任务将被取消。", "重启服务", a.store.RestartLocal)
			} else {
				a.store.RestartLocal()
			}
		}
	}).MinHeight(30).FontSize(12)
}

func devicePanel(c *native.Context, local bool) native.Element {
	panel := card(c).MinWidth(0)
	border := theme.Line
	if local {
		border = theme.Sage
	}
	hoverSurface(panel, theme.Surface, border, false, false)
	return panel
}

func (a *App) nodeCard(c *native.Context, snap state.AppSnapshot, node state.Node, local bool) {
	current := node.Online && snap.Connection == state.Connected
	devicePanel(c, local).Children(func() {
		native.Row(c).Gap(theme.Space2).AlignItems(native.Center).Children(func() {
			native.Icon(c, iconDesktop).Size(16, 16).Shrink(0).TextColor(theme.Forest)
			subheading(c, cmp.Or(node.Name, node.ID)).Grow(1).MinWidth(0).MaxLines(1)
			if local {
				badge(c, "本机", good)
				a.localMenu(c, snap, node, current)
			}
		})
		native.Row(c).Wrap().Gap(theme.Space2).AlignItems(native.Center).Children(func() {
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
		})
		native.Box(c).Grow(1)
		native.Box(c).FillWidth().Height(1).Background(theme.Line)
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
	a.page, a.pairOpen, a.pairCommand = nodesPage, true, false
	a.pairAddress = snap.HubURL
	if len(snap.Runtime.Addresses) > 0 {
		a.pairAddress = snap.Runtime.Addresses[0]
	}
	a.store.CreatePair()
}

func (a *App) pairDialog(c *native.Context, snap state.AppSnapshot) {
	native.Modal(c.Key("pair"), &a.pairOpen, func() {
		native.Column(c).Width(540).Gap(theme.Space3).Children(func() {
			subheading(c, "添加设备")
			if snap.Notice.Error {
				banner(c, snap.Notice.Message, bad)
			}
			addresses := snap.Runtime.Addresses
			if len(addresses) > 0 {
				for _, address := range addresses {
					native.Radio(c.Key(address), &a.pairAddress, address, address)
				}
			} else {
				text(c, a.pairAddress).Font(theme.Mono).Selectable()
				if snap.Prefs.Mode == host.Host {
					muted(c, "当前监听地址不可从局域网访问，请检查主机的监听地址")
				}
			}
			if a.copyAction(c, "pair-address", "复制主机地址", a.pairAddress == "") {
				a.copyText(c, "pair-address", a.pairAddress, "已复制主机地址")
			}
			active := snap.Pair.Code != "" && time.Now().Before(snap.Pair.ExpiresAt)
			switch {
			case active:
				copyCode := rowButton(c.Key("pair-code"), "复制配对码", snap.Busy).
					Padding(theme.Space3, theme.Space4).Gap(theme.Space2).Radius(theme.Card)
				hoverSurface(copyCode, theme.Inset, theme.Line, false, snap.Busy)
				copyCode.Children(func() {
					native.Text(c, snap.Pair.Code).Font(theme.Mono).FontSize(36).FontWeight(650).
						TextColor(theme.Trunk).Grow(1)
					statusPill(c, "剩余 "+remainingText(snap.Pair.ExpiresAt), good)
					icon, label := iconCopy, "复制"
					if a.copiedRecently(c, "pair-code") {
						icon, label = iconCheck, "已复制"
					}
					native.Icon(c, icon).Size(16, 16).TextColor(theme.Forest)
					muted(c, label)
				})
				if copyCode.Clicked() {
					a.copyText(c, "pair-code", snap.Pair.Code, "已复制配对码")
				}
				c.After(time.Second)
			case snap.Busy:
				busyLine(c, "正在生成配对码…")
			case snap.Pair.Code != "":
				statusPill(c, "配对码已过期", caution)
			}
			native.Collapsible(c, "Linux 命令行加入", &a.pairCommand, func() {
				if active {
					command := linuxJoin(a.pairAddress, snap.Pair.Code)
					muted(c, "在 Linux 上安装 banyan、curl 和 jq 后执行")
					native.ScrollHorizontal(c).FillWidth().Height(124).Padding(theme.Space2).
						Background(theme.Inset).Radius(theme.Code).Children(func() {
						native.Text(c, command).Font(theme.Mono).Selectable().Shrink(0)
					})
					if a.copyAction(c, "pair-command", "复制加入命令", snap.Busy) {
						a.copyText(c, "pair-command", command, "已复制加入命令")
					}
				} else {
					muted(c, "生成有效配对码后可复制命令")
				}
			})
			native.Row(c).Gap(theme.Space2).Justify(native.End).Children(func() {
				if action(c, "生成新码", iconRefresh, false, snap.Busy || snap.Connection != state.Connected) {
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

func linuxJoin(address, code string) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	return fmt.Sprintf(
		"hub=%s\n"+
			"if [ ! -e banyan.json ] && token=$(curl -fsS -H 'Content-Type: application/json' \\\n"+
			"  -d '%s' \"$hub/api/pair/claim\" | jq -er .token) && [ -n \"$token\" ]; then\n"+
			"  banyan init --preset linux-server --hub-url \"$hub\" --token \"$token\" &&\n"+
			"  (unset token; banyan worker --config banyan.json)\n"+
			"fi\nunset token", quote(strings.TrimRight(address, "/")), fmt.Sprintf(`{"code":"%s"}`, code))
}
