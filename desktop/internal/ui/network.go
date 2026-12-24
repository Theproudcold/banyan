package ui

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/bridge"
	"banyan/internal/config"
	"github.com/egoist/mygo"
	native "github.com/egoist/mygo/ui"
)

type networkRegion struct {
	name, address, priority string
}

type networkForm struct {
	publicSTUN, showTrace       bool
	diagnosing                  bool
	regions                     []networkRegion
	ca                          string
	punch, advanced, guide      bool
	saving, testing, testingHub bool
}

func newNetworkForm(settings state.NetworkSettings) *networkForm {
	f := &networkForm{ca: settings.CA, punch: !settings.DisablePunch, advanced: settings.CA != ""}
	for _, r := range settings.Regions {
		f.regions = append(f.regions, networkRegion{r.Name, r.Addr, strconv.Itoa(r.Priority)})
	}
	if len(f.regions) == 0 {
		f.regions = []networkRegion{{"default", "", "0"}}
	}
	return f
}

func (f *networkForm) settings() (state.NetworkSettings, error) {
	n := state.NetworkSettings{CA: strings.TrimSpace(f.ca), DisablePunch: !f.punch}
	for i, r := range f.regions {
		addr := strings.TrimSpace(r.address)
		if addr == "" && len(f.regions) == 1 {
			continue
		}
		priority, err := strconv.Atoi(strings.TrimSpace(r.priority))
		if err != nil || priority < 0 || priority > 99 {
			return n, fmt.Errorf("第 %d 个区域的优先级应为 0 到 99 的整数", i+1)
		}
		if addr == "" {
			return n, fmt.Errorf("请填写第 %d 个中继地址，或移除该区域", i+1)
		}
		n.Regions = append(n.Regions, config.BridgeRegion{Name: strings.TrimSpace(r.name), Addr: addr, Priority: priority})
	}
	return n, n.Validate()
}

func (f *networkForm) changed(saved state.NetworkSettings) bool {
	n, err := f.settings()
	return err != nil || n.DisablePunch != saved.DisablePunch || n.CA != saved.CA || !slices.Equal(n.Regions, saved.Regions)
}

func (a *App) backFromNetwork(snap state.AppSnapshot) {
	back := func() { a.page = settingsPage; a.settings.network = nil }
	if f := a.settings.network; f != nil && !f.saving && f.changed(snap.Network) {
		a.confirm("放弃网络设置更改？", "返回后将保留上次保存的设置。", "放弃更改", back)
		return
	}
	back()
}

func (a *App) networkPage(c *native.Context, snap state.AppSnapshot) {
	f := a.settings.network
	if f == nil || f.saving && !snap.Busy && !snap.Notice.Error {
		f = newNetworkForm(snap.Network)
		a.settings.network = f
	}
	if !snap.Busy {
		f.saving, f.testing, f.testingHub = false, false, false
		f.diagnosing = false
	}
	busy := snap.Busy || snap.Submitting
	reason := snap.NetworkReadOnlyReason()
	draft, err := f.settings()
	native.Row(c).FillWidth().Wrap().Gap(theme.Space2).AlignItems(native.Center).Children(func() {
		if secondary(c, "返回设置", f.saving) {
			a.backFromNetwork(snap)
			c.Invalidate()
		}
		heading(c, string(networkPage)).Grow(1)
		if reason == "" {
			if f.saving {
				busyLine(c, "正在保存…")
			}
			if action(c, "保存网络设置", iconSettings, true, busy || err != nil || !f.changed(snap.Network)) {
				save := func() { f.saving = true; a.store.SaveNetwork(draft) }
				if snap.Runtime.HubRunning || snap.Runtime.WorkerRunning {
					a.confirm("应用网络设置", "保存后将重启本机服务，正在执行的本机任务将被取消。", "保存并重启", save)
				} else {
					save()
				}
			}
		}
	})
	if reason != "" {
		banner(c, reason, caution)
		if !snap.Runtime.ExternalHub {
			if secondary(c, "使用安全邀请连接", busy) {
				a.editConnection(snap, true)
				a.form.showInvite = true
				c.Invalidate()
			}
			a.networkStatus(c, snap, f)
			return
		}
	}
	if reason == "" {
		a.diagnostics(c, snap, f)
	}
	card(c.Key("network-bridge")).FillWidth().Children(func() {
		native.Row(c).FillWidth().Wrap().Gap(theme.Space2).AlignItems(native.Center).Children(func() {
			subheading(c, "中继服务器").Grow(1)
			if snap.Prefs.Mode == host.Host && len(snap.Network.Regions) > 0 && snap.Connection == state.Connected {
				if snap.BridgeReady {
					badge(c, "中继就绪", good)
				} else {
					badge(c, "等待中继", caution)
				}
			}
			if f.testing {
				busyLine(c, "正在测试…")
			}
			if reason == "" && action(c, "测试中继", iconRefresh, false, busy || err != nil || len(draft.Regions) == 0) {
				f.testing = true
				a.store.TestBridges(draft)
			}
		})
		if reason == "" {
			preferenceSwitch(c.Key("punch"), "NAT 自动打洞", "直连失败时通过 Bridge 协调点对点连接，打洞失败后自动中转。", &f.punch, busy)
			a.networkRegions(c, f, busy)
			if err != nil {
				banner(c, err.Error(), bad)
			}
			if len(f.regions) == 1 && strings.TrimSpace(f.regions[0].address) == "" {
				muted(c, "地址留空时仅尝试直连。跨网打洞需要双方都能访问的 Bridge。")
			}
			native.Collapsible(c, "中继私有 CA 证书", &f.advanced, func() {
				native.Row(c).FillWidth().Gap(theme.Space2).Children(func() {
					native.TextInput(c, &f.ca).Grow(1).MinWidth(0).MinHeight(36).Disabled(busy).Label("中继私有 CA 文件").Placeholder("使用公共证书时留空")
					if action(c, "选择证书", iconFolder, false, busy || a.picking) {
						a.pickPath("选择中继 CA 证书", f.ca, false, []mygo.FileFilter{{Name: "PEM 证书", Extensions: []string{"pem", "crt", "cer"}}}, func(path string) {
							if a.page == networkPage && a.settings.network == f {
								f.ca = path
							}
						})
					}
				})
			})
		}
		if !f.testing && err == nil && snap.NetworkProbe.CA == draft.CA {
			for _, r := range draft.Regions {
				for _, result := range snap.NetworkProbe.Results {
					if result.Address != r.Addr {
						continue
					}
					if result.Error != "" {
						banner(c, r.Addr+"  ·  TLS 连接失败  "+result.Error, bad)
						continue
					}
					info := "未检测到打洞支持"
					if result.Punch {
						info = "支持打洞协商"
					}
					muted(c, fmt.Sprintf("%s  ·  TLS 握手 %d ms  ·  %s", r.Addr, result.Millis, info))
				}
			}
		}
		if snap.Prefs.Mode == host.Host {
			native.Collapsible(c, "如何部署 Bridge", &f.guide, func() { a.bridgeGuide(c, snap) })
		}
	})
	a.networkStatus(c, snap, f)
}

func (a *App) networkRegions(c *native.Context, f *networkForm, busy bool) {
	remove := -1
	for i := range f.regions {
		r := &f.regions[i]
		native.Column(c.Key(fmt.Sprintf("region-%d", i))).FillWidth().Gap(theme.Space1).Children(func() {
			if len(f.regions) > 1 || r.name != "default" || r.priority != "0" {
				native.Row(c).FillWidth().Gap(theme.Space2).AlignItems(native.Center).Children(func() {
					muted(c, "区域")
					native.TextInput(c, &r.name).Label("区域名称").Placeholder("east").MinWidth(0).Grow(1).MinHeight(36).Disabled(busy)
					muted(c, "优先级")
					native.TextInput(c, &r.priority).Label("区域优先级").Width(60).MinHeight(36).Disabled(busy)
					if secondary(c, "移除区域", busy) {
						remove = i
					}
				})
			}
			label := "Bridge 地址"
			if len(f.regions) > 1 {
				label = fmt.Sprintf("中继地址 %d", i+1)
			} else {
				text(c, label).FontWeight(550)
			}
			native.TextInput(c, &r.address).Label(label).Placeholder("bridge.example.com:443").FillWidth().MinHeight(38).Disabled(busy)
		})
	}
	if remove >= 0 {
		f.regions = slices.Delete(f.regions, remove, remove+1)
		if len(f.regions) == 0 {
			f.regions = []networkRegion{{"default", "", "0"}}
		}
		c.Invalidate()
	}
	native.Row(c).FillWidth().Wrap().Gap(theme.Space2).AlignItems(native.Center).Children(func() {
		if action(c, "添加区域", iconPlus, false, busy || len(f.regions) >= config.MaxRegions) {
			f.regions = append(f.regions, networkRegion{priority: "0"})
			c.Invalidate()
		}
		if len(f.regions) > 1 {
			muted(c, "最多 6 个区域。数字越小越优先，同级并行连接。")
		}
	})
}

func (a *App) bridgeGuide(c *native.Context, snap state.AppSnapshot) {
	muted(c, "1. 在公网服务器安装 Banyan，将域名解析到该服务器，放行 TCP 和 UDP 443。")
	muted(c, "2. 将示例域名换成你的域名后运行命令。自动申请证书需接受 ACME 服务条款。")
	if bridge.ValidPin(snap.HubPin) {
		command := "banyan bridge --domain bridge.example.com --allow-hub " + snap.HubPin
		text(c, command).Font(theme.Mono).Selectable()
		if secondary(c, "复制部署命令", false) {
			a.copyText(c, "bridge-command", command, "已复制部署命令")
		}
	} else {
		muted(c, "连接主机后可复制带主机指纹的部署命令。")
	}
	muted(c, "3. 填写域名和端口并保存。中继就绪后，在「设备 → 添加设备」生成安全邀请。已加入的设备需同步更新地址或重新使用安全邀请。")
}

func networkPath(path string) string {
	switch path {
	case "p2p":
		return "P2P 直连"
	case "ipv6":
		return "IPv6 直连"
	case "bridge":
		return "Bridge 中转"
	case "lan":
		return "局域网直连"
	case "direct":
		return "直接连接"
	case "ssh":
		return "SSH"
	default:
		return "路径未知"
	}
}

func (a *App) networkStatus(c *native.Context, snap state.AppSnapshot, f *networkForm) {
	card(c.Key("network-status")).FillWidth().Children(func() {
		native.Row(c).FillWidth().Wrap().Gap(theme.Space2).AlignItems(native.Center).Children(func() {
			subheading(c, "当前连接").Grow(1)
			status, colors := connectionStatus(snap)
			statusPill(c, status, colors)
			if f.testingHub {
				busyLine(c, "正在测试…")
			}
			if action(c, "测试主机", iconRefresh, false, snap.Busy) {
				f.testingHub = true
				a.store.TestHubConnection()
			}
		})
		muted(c, snap.HubURL).Selectable()
		if snap.HubTest.Error {
			banner(c, snap.HubTest.Message, bad)
		} else if snap.HubTestMS > 0 {
			muted(c, fmt.Sprintf("上次主机请求耗时 %d ms", snap.HubTestMS))
		}
		if snap.Connection != state.Connected {
			return
		}
		if snap.Prefs.Mode != host.Host && snap.ConnectionPath != "" {
			text(c, "本机管理连接  ·  "+networkPath(snap.ConnectionPath))
		}
		if snap.Prefs.Mode == host.Host {
			for _, region := range snap.Regions {
				status := "等待连接"
				if region.Ready {
					status = fmt.Sprintf("已注册  ·  握手 %d ms", region.HandshakeMS)
				}
				muted(c, region.Name+"  ·  "+region.Addr+"  ·  "+status)
			}
		}
		shown := false
		for _, node := range snap.Nodes {
			if !node.Online || snap.Prefs.Mode == host.Worker && node.ID != snap.Runtime.NodeID {
				continue
			}
			shown = true
			native.Row(c.Key(node.ID)).FillWidth().Wrap().AlignItems(native.Center).Gap(theme.Space2).Children(func() {
				text(c, cmp.Or(node.Name, node.ID)).Grow(1).MinWidth(0)
				if node.Network.Region != "" {
					muted(c, node.Network.Region)
				}
				badge(c, networkPath(node.Network.Path), neutral)
				if node.Network.AutoRetry {
					muted(c, "后台重试直连")
				} else if node.Network.Promoted {
					muted(c, "已从中转切换")
				}
				if ms := node.Network.RTTMillis; ms > 0 {
					muted(c, fmt.Sprintf("往返 %.1f ms", ms))
				}
			})
			if node.Network.Path == "bridge" && node.Network.PunchFailure != "" {
				muted(c, diagnosticMessage(node.Network.PunchFailure))
			}
		}
		if !shown {
			muted(c, "暂无在线执行设备")
		}
	})
}
