package ui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/deviceart"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	"banyan/internal/sshhost"
	native "github.com/egoist/mygo/ui"
)

var (
	artDesktop = native.MustParseSVG([]byte(deviceart.Desktop))
	artServer  = native.MustParseSVG([]byte(deviceart.Server))
	artGPU     = native.MustParseSVG([]byte(deviceart.GPU))
	artLaptop  = native.MustParseSVG([]byte(deviceart.Laptop))
	artMini    = native.MustParseSVG([]byte(deviceart.Mini))
	artGrove   = native.MustParseSVG([]byte(deviceart.Grove))
)

type deviceView struct {
	query          string
	filter, layout int
	inspectID      string
	inspecting     bool
}

type deviceEntry struct {
	node          state.Node
	registrations []*state.Node
	local         bool
	ssh           *sshhost.HostView
	active        []protocol.WatchdogJobHealth
	running       int
}

func deviceEntries(snap state.AppSnapshot) []deviceEntry {
	list := make([]deviceEntry, 0, len(snap.Nodes)+len(snap.SSHHosts))
	hosts := make(map[string]*sshhost.HostView)
	jobs := make(map[string][]protocol.WatchdogJobHealth)
	if !snap.WorkerOnly {
		for i := range snap.SSHHosts {
			h := &snap.SSHHosts[i]
			hosts[h.Config.ID] = h
		}
		if snap.Watchdog != nil && snap.WatchdogError == "" {
			for _, j := range snap.Watchdog.ActiveJobs {
				jobs[j.NodeID] = append(jobs[j.NodeID], j)
			}
		}
	}
	for _, group := range deviceGroups(snap) {
		n := group[0]
		ssh := hosts[n.ID]
		if ssh != nil && !n.Online {
			continue
		}
		d := deviceEntry{node: *n, registrations: group, ssh: ssh}
		for _, member := range group {
			d.local = d.local || localRegistration(snap, member)
			if member.Online {
				active := jobs[member.ID]
				d.active = append(d.active, active...)
				d.running += max(member.Metrics.ActiveJobs, len(active))
			}
		}
		list = append(list, d)
		delete(hosts, n.ID)
	}
	for i := range snap.SSHHosts {
		h := &snap.SSHHosts[i]
		if hosts[h.Config.ID] != nil {
			list = append(list, deviceEntry{ssh: h, node: state.Node{ID: h.Config.ID, Name: h.Config.Name, OS: "linux"}})
		}
	}
	// Preserve Hub order, moving only the managed worker to the front.
	if idx := slices.IndexFunc(list, func(d deviceEntry) bool { return d.local }); idx > 0 {
		first := list[idx]
		copy(list[1:idx+1], list[:idx])
		list[0] = first
	}
	return list
}

func (d deviceEntry) image() *native.SVG {
	switch {
	case d.node.Devices != nil && d.node.Devices.GPUAvailable:
		return artGPU
	case d.node.OS == "linux" || d.node.Role == "server":
		return artServer
	case d.node.OS == "darwin" && d.node.Role == "runner":
		return artMini
	case d.node.OS == "darwin":
		return artLaptop
	default:
		return artDesktop
	}
}

func deviceTotals(entries []deviceEntry) (online, running int) {
	for _, d := range entries {
		if d.node.Online {
			online++
			running += d.running
		}
	}
	return online, running
}

func (d deviceEntry) facts() string {
	n := d.node
	var tags []string
	if d.ssh != nil {
		tags = append(tags, sshModeLabel(d.ssh.Config.Mode))
	}
	if !n.Online {
		if d.ssh != nil {
			return cmp.Or(d.ssh.LastError, d.ssh.DeployNote, d.ssh.Config.Host, d.ssh.Config.SSHConfigAlias)
		}
		return "等待设备重新连接"
	}
	for _, agent := range n.Agents {
		if agent.Status == protocol.AgentReady {
			tags = append(tags, agent.Name)
		}
	}
	if env := n.Devices; env != nil {
		if env.GPUAvailable {
			tags = append(tags, "GPU")
		}
		if env.DockerReady {
			tags = append(tags, "Docker")
		}
		if env.ADBAuthorized > 0 {
			tags = append(tags, fmt.Sprintf("ADB · %d 台", env.ADBAuthorized))
		}
	}
	tags = append(tags, n.Plugins...)
	if n.Metrics.InteractiveDesktopOK {
		tags = append(tags, "图形桌面")
	}
	return cmp.Or(strings.Join(tags, " · "), schedulerRole(n.Role), "通用任务")
}

func (d deviceEntry) matches(query string) bool {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return true
	}
	if d.matchesRegistration(query) {
		return true
	}
	for i := 1; i < len(d.registrations); i++ {
		if (deviceEntry{node: *d.registrations[i]}).matchesRegistration(query) {
			return true
		}
	}
	return false
}

func (d deviceEntry) matchesRegistration(query string) bool {
	n := d.node
	terms := []string{n.ID, n.Name, n.OS, platformName(n.OS), n.Arch, n.Role, n.RemoteAddr, d.facts(), strings.Join(n.Capabilities, " ")}
	if d.ssh != nil {
		terms = append(terms, d.ssh.Config.Host, d.ssh.Config.SSHConfigAlias)
	}
	return strings.Contains(strings.ToLower(strings.Join(terms, " ")), query)
}

// A paused worker may still be finishing an ordinary build.
func (d deviceEntry) states(global bool) [5]bool {
	paused := global || d.node.Paused || d.node.Draining
	running := d.running > 0
	return [5]bool{true, running, d.node.Online && !paused && !running, d.node.Online && paused, !d.node.Online}
}

func (a *App) deviceTile(c *native.Context, snap state.AppSnapshot, d deviceEntry, list bool) {
	n, p := d.node, paletteOf(c)
	current := n.Online && snap.Connection == state.Connected
	name := cmp.Or(n.Name, n.ID)
	if d.local {
		name = cmp.Or(snap.Runtime.NodeName, name)
	}
	open := func() { a.devices.inspected(n.ID); c.Invalidate() }
	w, _ := c.Size()
	compact := list && w >= 710
	title := func() {
		b := rowButton(c.Key("inspect"), "查看 "+name+" 详情", false).Gap(10).Grow(1).MinWidth(0).Tooltip("设备详情 · " + n.ID)
		ghostHover(c, b)
		b.Children(func() {
			if !compact || w >= 940 {
				native.Image(c, d.image()).Size(50, 45).Shrink(0)
			}
			native.Column(c).Grow(1).MinWidth(0).Gap(3).Children(func() {
				native.Row(c).AlignItems(native.Center).Gap(5).Children(func() {
					subheading(c, name).MinWidth(0).MaxLines(1).Shrink(1)
					if d.local {
						native.Text(c, "本机").FontSize(12).TextColor(p.GoodInk).Padding(2, 6).Radius(6).Background(p.SageTint).Shrink(0).SingleLine()
					}
				})
				os := strings.Trim(strings.Join([]string{platformName(n.OS), n.Arch}, " · "), " ·")
				if len(n.Group.Candidates) > 0 {
					os = "疑似重复 · " + os
				} else if n.Group.Revision != "" && len(d.registrations) > 1 {
					os = fmt.Sprintf("已合并 %d 个注册 · %s", len(d.registrations), os)
				} else if len(d.registrations) > 1 && n.DeviceFingerprint == "" {
					os = "身份未验证 · " + os
				}
				muted(c, cmp.Or(os, "系统未知")).FontSize(13).MaxLines(1)
			})
		})
		if b.Clicked() {
			open()
		}
	}
	panel := func() native.Element {
		el := card(c).MinWidth(0)
		border := p.Line
		if d.local {
			border = p.LocalBorder
		}
		bg := p.Surface
		if !n.Online {
			bg = p.Page
			if c.Theme().Dark {
				bg = p.Inset
			}
		}
		hoverSurface(c, el, bg, border, false, false)
		return el
	}
	meters := func() {
		native.Row(c).FillWidth().Gap(theme.Space4).Children(func() {
			meter := func(label string, value float64, ok bool) {
				native.Column(c.Key(label)).Grow(1).MinWidth(0).Gap(5).Children(func() {
					value = min(100, max(0, value))
					caption := "—"
					if ok {
						caption = fmt.Sprintf("%.0f%%", value)
					} else {
						value = 0
					}
					native.Row(c).FillWidth().Justify(native.SpaceBetween).Children(func() {
						muted(c, label).FontSize(13)
						native.Text(c, caption).Font(theme.Mono).FontSize(13).FontWeight(600).TextColor(p.Ink)
					})
					ink := metricColor(p, value)
					native.Progress(c, value/100).FillWidth().Height(5).TextColor(ink).Background(p.Raised).Radius(theme.Meter).Label(label + " " + caption)
				})
			}
			meter("CPU", n.Metrics.CPUPercent, current)
			meter("内存", 100*float64(n.Metrics.MemUsedMB)/float64(max(1, n.Metrics.MemTotalMB)), current && n.Metrics.MemTotalMB > 0)
		})
	}
	facts := func() {
		info := d.facts()
		if snap.Connection != state.Connected {
			info = "等待连接主机"
		} else if n.Draining {
			info = "维护中 · " + info
		} else if d.running > 0 && n.Paused {
			info = "暂停接单 · " + info
		}
		native.Row(c).FillWidth().Gap(6).AlignItems(native.Center).MinWidth(0).Children(func() {
			native.Icon(c, iconPlugin).Size(14, 14).Shrink(0).TextColor(p.Muted)
			muted(c, info).FontSize(13).MaxLines(1).Tooltip(info).MinWidth(0)
		})
	}
	more := func() {
		btn := native.ButtonBase(c.Key("more")).Role(native.RoleButton).Label("更多操作 · "+name).Size(30, 30).Radius(theme.Control).Tooltip("设备详情与操作").AlignItems(native.Center).Justify(native.Center)
		ghostHover(c, btn)
		btn.Children(func() { native.Icon(c, iconMore).Size(18, 18).TextColor(p.Muted) })
		if btn.Clicked() {
			open()
		}
	}
	if compact {
		panel().Padding(10, 14).Children(func() {
			native.Row(c).Gap(theme.Space4).AlignItems(native.Center).FillWidth().Children(func() {
				title()
				if w >= 825 {
					native.Column(c).Width(170).Children(meters)
				}
				if w >= 1180 {
					native.Column(c).Width(150).Children(facts)
				}
				native.Column(c).Width(207).Children(func() { a.deviceAction(c, snap, d, open) })
				more()
			})
		})
		return
	}
	panel().Gap(theme.Space3).Children(func() {
		native.Row(c).FillWidth().Gap(5).Children(func() { title(); more() })
		meters()
		facts()
		native.Box(c).FillWidth().Height(1).Background(p.Line)
		a.deviceAction(c, snap, d, open)
	})
}

func (v *deviceView) inspected(id string) { v.inspectID, v.inspecting = id, true }

func platformName(os string) string {
	switch os {
	case "darwin":
		return "macOS"
	case "windows":
		return "Windows"
	case "linux":
		return "Linux"
	}
	return os
}

func (a *App) deviceAction(c *native.Context, snap state.AppSnapshot, d deviceEntry, open func()) {
	n := d.node
	stateText, tone, action := "空闲", good, "派发任务"
	run := func() { a.openTask(snap, n.ID) }
	switch {
	case snap.Connection != state.Connected:
		stateText, tone, action, run = "等待更新", neutral, "设备详情", open
	case !n.Online:
		stateText, tone, action, run = "离线", neutral, "连接详情", open
		if d.ssh != nil {
			stateText, tone = sshHostStatus(snap, *d.ssh)
		}
	case d.running > 0:
		stateText = "运行中"
		action = fmt.Sprintf("查看 %d 项任务", d.running)
		run = open
		if len(d.active) == 1 && d.running == 1 {
			job := d.active[0]
			action = activityTitle(job)
			run = func() { a.deviceJobs(snap, job.NodeID, "", job.JobID) }
		} else if len(d.active) == 0 && len(d.registrations) == 1 {
			run = func() { a.deviceJobs(snap, n.ID, "", "") }
		}
	case n.Draining || snap.GlobalDrain:
		stateText, tone, action, run = "排空中", caution, "设备详情", open
		if n.Drained {
			stateText = "可维护"
		}
	case snap.Paused || (n.Paused && (snap.Access.Scope == "viewer" || snap.Access.Scope == "operator")):
		stateText, tone, action, run = "已暂停", caution, "设备详情", open
	case n.Paused:
		stateText, tone, action, run = "已暂停", caution, "恢复接单", func() { a.toggleNode(snap, n) }
	case !canDispatchTo(snap, n.ID) || !acceptingTasks(n):
		action, run = "设备详情", open
	}
	row := native.Row(c).FillWidth().Gap(6).AlignItems(native.Center)
	if d.running > 0 {
		row.Padding(4, 8).Background(paletteOf(c).SageTint).Radius(theme.Control)
	}
	row.Children(func() {
		statusDot(c, stateText, tone).Shrink(0)
		b := rowButton(c.Key("device-primary"), action, snap.Busy || snap.Submitting).MinWidth(0).Grow(1).Justify(native.End).MinHeight(30).Gap(5).PaddingX(4).Tooltip(action)
		ghostHover(c, b)
		b.Children(func() {
			text(c, action).FontSize(13).MaxLines(1).MinWidth(0).Shrink(1).TextColor(rowTitleColor(c, true)).FontWeight(550)
			native.Icon(c, iconArrow).Size(14, 14).Shrink(0).TextColor(rowTitleColor(c, true))
		})
		if b.Clicked() {
			run()
			c.Invalidate()
		}
	})
}

func activityTitle(j protocol.WatchdogJobHealth) string {
	return cmp.Or(j.Title, j.Agent, jobKind(j.Kind))
}

func (a *App) deviceInspector(c *native.Context, snap state.AppSnapshot) {
	v := &a.devices
	if !v.inspecting || snap.WorkerOnly {
		return
	}
	clusterDialog(c, "device-details", "设备详情", &v.inspecting, func() {
		for _, d := range deviceEntries(snap) {
			if d.node.ID != v.inspectID && !slices.ContainsFunc(d.registrations, func(n *state.Node) bool { return n.ID == v.inspectID }) {
				continue
			}
			if !d.node.Online && d.ssh != nil {
				a.sshHostCard(c, snap, *d.ssh)
			} else {
				a.deviceGroupControls(c, snap, d)
				embedded := len(d.registrations) == 1
				for _, n := range d.registrations {
					var jobs []protocol.WatchdogJobHealth
					for _, j := range d.active {
						if j.NodeID == n.ID {
							jobs = append(jobs, j)
						}
					}
					a.nodeCard(c.Key(n.ID), snap, *n, localRegistration(snap, n), d.ssh, embedded, jobs)
				}
			}
			if a.sshForm != nil || a.sshLogOpen || a.sshRemoveOpen || a.nodeConfigOpen || a.page != nodesPage {
				v.inspecting = false
			}
			return
		}
		muted(c, "设备已移除")
	})
}

func (a *App) deviceGroupControls(c *native.Context, snap state.AppSnapshot, d deviceEntry) {
	n := d.node
	if n.Group.Revision == "" {
		if len(d.registrations) > 1 && n.DeviceFingerprint == "" {
			muted(c, "旧版注册的局域网地址、名称和系统信息相同，已临时折叠，设备身份尚未验证。")
		}
		return
	}
	canEdit := snap.Connection == state.Connected && !snap.WorkerOnly && !snap.Busy && (snap.Access.Scope == "" || snap.Access.Scope == hub.PairScopeAdmin)
	if len(d.registrations) > 1 {
		muted(c, fmt.Sprintf("已合并 %d 个注册，各自的任务和权限独立保留。", len(d.registrations)))
		if canEdit && n.Group.Confirmed && ghostAction(c.Key("split-device"), "撤销手动合并") {
			a.devices.inspecting = false
			a.confirm("撤销手动合并", "将按公钥重新分组，所有任务继续在原设备运行。", "撤销合并", func() {
				a.store.UpdateDeviceGroup(hub.DeviceGroupRequest{Action: "split", NodeID: n.ID, Revision: n.Group.Revision})
			})
		}
	}
	for _, id := range n.Group.Candidates {
		idx := slices.IndexFunc(snap.Nodes, func(other state.Node) bool { return other.ID == id })
		if idx < 0 {
			continue
		}
		other := snap.Nodes[idx]
		muted(c, fmt.Sprintf("疑似重复 · %s（%s） · 公钥 %s", other.Name, id, other.DeviceFingerprint[:min(12, len(other.DeviceFingerprint))])).Selectable()
		if canEdit && ghostAction(c.Key("merge-"+id), "核对并合并") {
			a.devices.inspecting = false
			body := fmt.Sprintf("%s 与 %s 的硬件指纹相同，公钥不同。请确认这两组注册属于同一台设备。合并只改变设备列表，原连接、权限和任务保持不变。", n.ID, id)
			a.confirm("确认合并设备", body, "合并设备", func() {
				a.store.UpdateDeviceGroup(hub.DeviceGroupRequest{Action: "merge", NodeID: n.ID, Revision: n.Group.Revision, OtherID: id, OtherRevision: other.Group.Revision})
			})
		}
	}
}

func (a *App) deviceJobs(snap state.AppSnapshot, nodeID, status, id string) {
	if snap.WorkerOnly {
		return
	}
	a.devices.inspecting = false
	a.tasks.fromDevices = a.page == nodesPage
	a.tasks.fromAlerts = a.cluster.watchdogOpen
	a.cluster.watchdogOpen = false
	a.tasks.query = ""
	a.tasks.openLog = id
	a.tasks.narrowDetail = id != ""
	a.store.OpenDeviceJobs(nodeID, status, id)
	a.navigate(jobsPage, snap)
}
