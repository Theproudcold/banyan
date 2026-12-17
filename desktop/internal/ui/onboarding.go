package ui

import (
	"fmt"
	"strings"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"github.com/egoist/mygo"
	native "github.com/egoist/mygo/ui"
)

type connectionForm struct {
	regions, mobileURL, mobileCert, mobileKey string
	bridgeAddr, bridgeCA, invite, inviteFile  string
	showInvite                                bool
	mode                                      host.Mode
	name, listen, address, code, token, tlsCA string
	localWorker, manualToken, useSaved        bool
	advanced                                  bool
	submitted                                 bool
	submittedAt                               uint64
}

func (a *App) editConnection(snap state.AppSnapshot, reconnect bool) {
	a.form = connectionForm{
		regions: snap.RegionConfig, mobileURL: snap.MobileURL, mobileCert: snap.MobileCert, mobileKey: snap.MobileKey,
		bridgeAddr: snap.BridgeAddr, bridgeCA: snap.BridgeCA,
		mode: snap.Prefs.Mode, name: snap.NodeName, listen: snap.ListenAddr, address: snap.HubURL, tlsCA: snap.TLSCA,
		localWorker: snap.Prefs.LocalWorker, useSaved: !reconnect && !snap.AuthFailed && snap.HubURL != "",
	}
	a.editingRole = true
}

func (a *App) onboarding(c *native.Context, snap state.AppSnapshot) {
	dragHeight, contentTop := windowChromeTop(c.TitleBar())
	native.Column(c).Fill().Children(func() {
		native.Box(c.Key("onboarding-drag")).FillWidth().Height(dragHeight).Shrink(0).DragWindow()
		native.Scroll(c.Key("onboarding")).Grow(1).FillWidth().Children(func() {
			native.Column(c).Width(820).MaxWidthPercent(100).AlignSelf(native.Center).
				Gap(theme.Space4).Padding(contentTop+4, 28, 28, 28).Children(func() {
				a.brand(c, 42)
				if a.editingRole {
					heading(c, "角色与连接")
				} else {
					heading(c, "这台电脑如何使用？")
				}
				if snap.Notice.Error {
					banner(c, snap.Notice.Message, bad)
				}
				native.Row(c).AlignItems(native.Stretch).Gap(theme.Space3).Children(func() {
					a.roleCard(c, snap, host.Host, "在这台电脑调度并执行任务")
					a.roleCard(c, snap, host.Worker, "加入已有主机，分担任务执行")
					a.roleCard(c, snap, host.Control, "连接已有主机，管理设备与任务")
				})
				if a.form.mode != "" {
					card(c.Key(a.form.mode)).FillWidth().Children(func() {
						if a.form.mode != host.Control {
							field(c, "设备名称", "输入设备名称", &a.form.name, false)
						}
						if a.form.mode == host.Host {
							native.Row(c).AlignItems(native.Center).Gap(theme.Space3).Children(func() {
								text(c, "同时启用本机执行").Grow(1)
								native.Switch(c, &a.form.localWorker).Label("同时启用本机执行").Disabled(snap.Busy)
							})
							native.Collapsible(c, "高级：修改监听地址", &a.form.advanced, func() {
								field(c, "监听地址", "0.0.0.0:7788", &a.form.listen, false)
								field(c, "加密中继（可选）", "bridge.example.com:443", &a.form.bridgeAddr, false)
								field(c, "多区域中继（可选）", "east=a.example.com:443,west@1=b.example.com:443", &a.form.regions, false)
								field(c, "手机控制地址（可选）", "https://phone.example.com", &a.form.mobileURL, false)
								if a.form.mobileURL != "" {
									field(c, "手机 HTTPS 证书", "证书链 PEM 路径", &a.form.mobileCert, false)
									field(c, "手机 HTTPS 私钥", "私钥 PEM 路径", &a.form.mobileKey, false)
								}
								field(c, "中继私有 CA（可选）", "PEM 文件路径", &a.form.bridgeCA, false)
							})
						} else {
							a.remoteFields(c, snap)
						}
					})
				}
				native.Row(c).Justify(native.End).Gap(theme.Space2).Children(func() {
					if a.editingRole && secondary(c, "返回", snap.Busy) {
						a.store.StopDiscovery()
						a.editingRole = false
						c.Invalidate()
					}
					label := "继续"
					switch a.form.mode {
					case host.Host:
						label = "启动主机"
						if snap.Runtime.ExternalHub && a.editingRole {
							label = "连接本机主机"
						}
					case host.Worker:
						label = "加入主机"
					case host.Control:
						label = "连接主机"
					}
					if snap.Busy {
						busyLine(c, "正在连接…")
					}
					invalid := a.form.mode == "" || a.form.mode != host.Control && strings.TrimSpace(a.form.name) == ""
					if action(c, label, iconArrow, true, snap.Busy || invalid) {
						submit := func() {
							input := state.ConnectionInput{
								RegionConfig: a.form.regions, MobileURL: a.form.mobileURL, MobileCert: a.form.mobileCert, MobileKey: a.form.mobileKey,
								BridgeAddr: a.form.bridgeAddr, BridgeCA: a.form.bridgeCA,
								Mode: a.form.mode, NodeName: a.form.name, ListenAddr: a.form.listen,
								Address: a.form.address, LocalWorker: a.form.localWorker, UseSaved: a.form.useSaved,
								TLSCA: a.form.tlsCA,
							}
							if a.form.manualToken {
								input.Token = a.form.token
							} else {
								input.Code = a.form.code
							}
							if a.form.showInvite && a.form.mode != host.Host {
								input.Address, input.InviteFile = a.form.invite, a.form.inviteFile
								input.Code, input.Token, input.UseSaved = "", "", false
							}
							a.form.submitted, a.form.submittedAt = true, snap.Revision
							a.store.Connect(input)
						}
						if a.editingRole && (snap.Runtime.HubRunning && !snap.Runtime.ExternalHub || snap.Runtime.WorkerRunning) {
							message := "切换后会重启本机服务，正在执行的本机任务将被取消。"
							if snap.Runtime.ExternalHub {
								message = "切换后，正在执行的本机任务将被取消。"
							}
							a.confirm("切换角色或连接", message, "继续切换", submit)
						} else {
							submit()
						}
					}
				})
			})
		})
	})
}

func (a *App) roleCard(c *native.Context, snap state.AppSnapshot, mode host.Mode, description string) {
	selected := a.form.mode == mode
	icon := iconHost
	switch mode {
	case host.Worker:
		icon = iconWorker
	case host.Control:
		icon = iconControl
	}
	panel := rowButton(c.Key(mode), modeLabel(mode), snap.Busy).Width(0).Grow(1).MinWidth(0).
		Padding(theme.Space4).Radius(theme.Card).AlignItems(native.Start).Checked(selected)
	hoverSurface(c, panel, paletteOf(c).Surface, paletteOf(c).Line, selected, snap.Busy)
	panel.Children(func() {
		native.Column(c).Grow(1).MinWidth(0).Gap(theme.Space2).Children(func() {
			native.Row(c).Justify(native.SpaceBetween).AlignItems(native.Center).Children(func() {
				native.Icon(c, icon).Size(32, 32).Padding(8).Radius(theme.Control).
					Background(paletteOf(c).SageTint).TextColor(paletteOf(c).Forest)
				if selected {
					native.Icon(c, iconCheck).Size(22, 22).Padding(4).Radius(theme.Badge).
						Background(paletteOf(c).Forest).TextColor(paletteOf(c).Surface).Label("已选中")
				}
			})
			subheading(c, modeLabel(mode)).TextColor(rowTitleColor(c, selected))
			muted(c, description)
		})
	})
	if panel.Clicked() && !selected {
		a.form.mode = mode
		if a.form.name == "" {
			a.form.name = snap.NodeName
		}
		if a.form.listen == "" {
			a.form.listen = snap.ListenAddr
		}
		if mode == host.Host {
			a.store.StopDiscovery()
		} else {
			if a.form.address == "" && snap.Prefs.Mode != host.Host && (a.editingRole || snap.Prefs.Mode != "") {
				a.form.address, a.form.useSaved = snap.HubURL, !snap.AuthFailed && snap.HubURL != ""
			}
			if a.form.tlsCA == "" && !a.editingRole {
				a.form.tlsCA = snap.TLSCA
			}
			a.store.Discover()
		}
		c.Invalidate()
	}
}

func (a *App) remoteFields(c *native.Context, snap state.AppSnapshot) {
	if a.form.showInvite {
		if secondary(c, "返回手动配对", snap.Busy) {
			a.form.showInvite = false
			c.Invalidate()
		}
		field(c, "一次性邀请链接", "粘贴 banyan://join#…", &a.form.invite, true)
		a.pathField(c, "或选择邀请二维码图片", &a.form.inviteFile, snap.Busy, func() {
			a.pickPath("打开邀请二维码", a.form.inviteFile, false, []mygo.FileFilter{{Name: "二维码", Extensions: []string{"png", "jpg", "jpeg"}}}, func(path string) { a.form.inviteFile = path; a.form.invite = "" })
		})
		muted(c, "仅接受可信主机发来的邀请。二维码图片优先于链接。")
		native.Collapsible(c, "高级连接设置", &a.form.advanced, func() {
			field(c, "中继私有 CA（可选）", "PEM 文件路径", &a.form.bridgeCA, false)
			field(c, "直连 HTTPS CA（可选）", "PEM 文件路径", &a.form.tlsCA, false)
		})
		return
	}
	if secondary(c, "使用邀请链接或二维码", snap.Busy) {
		a.form.showInvite = true
		c.Invalidate()
	}
	native.Row(c).Justify(native.SpaceBetween).Children(func() {
		subheading(c, "局域网主机")
		if action(c, "重新查找", iconRefresh, false, snap.Busy || snap.Discovering) {
			a.store.Discover()
		}
	})
	switch {
	case snap.Discovering:
		busyLine(c, "正在查找局域网中的主机…")
	case snap.DiscoveryError != "":
		muted(c, snap.DiscoveryError)
	case len(snap.Discovered) == 0:
		muted(c, "未找到主机，可手动填写主机地址")
	default:
		native.Scroll(c).FillWidth().Height(float32(min(len(snap.Discovered), 3) * 58)).Children(func() {
			native.Column(c).FillWidth().Gap(theme.Space1).Children(func() {
				for _, match := range snap.Discovered {
					selected := a.form.address == match.Address
					row := rowButton(c.Key(match.Address), match.HubName+" · "+match.Host, snap.Busy).
						Checked(selected).MinHeight(52).Padding(4, theme.Space3).Gap(theme.Space3)
					hoverSurface(c, row, paletteOf(c).Surface, paletteOf(c).Line, selected, snap.Busy)
					row.Children(func() {
						native.Icon(c, iconHost).Size(16, 16).TextColor(paletteOf(c).Forest)
						native.Column(c).Grow(1).MinWidth(0).Children(func() {
							text(c, match.HubName).TextColor(rowTitleColor(c, selected)).FontWeight(550).MaxLines(1)
							muted(c, match.Host).MaxLines(1)
						})
						badge(c, fmt.Sprintf("%d 台在线", match.OnlineNodes), good)
					})
					if row.Clicked() {
						a.form.address = match.Address
						c.Invalidate()
					}
				}
			})
		})
	}
	field(c, "主机地址", "例如 192.168.1.50:7788", &a.form.address, false)
	if a.form.manualToken {
		field(c, "Token", "输入主机 Token", &a.form.token, true)
	} else {
		text(c, "6 位配对码").FontWeight(550)
		native.TextInput(c, &a.form.code).FillWidth().MinHeight(46).Font(theme.Mono).FontSize(22).MaxLength(6).
			Label("6 位配对码").Placeholder("000000").Disabled(snap.Busy)
		muted(c, "在主机上选择「添加设备」获取配对码")
	}
	label := "手动输入 Token"
	if a.form.manualToken {
		label = "使用配对码"
	}
	native.Row(c).Justify(native.Start).Children(func() {
		if secondary(c, label, snap.Busy) {
			a.form.manualToken = !a.form.manualToken
			c.Invalidate()
		}
	})
	if a.form.useSaved && a.form.address == snap.HubURL &&
		strings.TrimSpace(a.form.code) == "" && strings.TrimSpace(a.form.token) == "" {
		muted(c, "留空将沿用已保存的连接凭据")
	}
	native.Collapsible(c, "高级连接设置", &a.form.advanced, func() {
		a.tlsCAField(c, &a.form.tlsCA, snap.Busy, func() bool {
			return a.form.mode != "" && a.form.mode != host.Host
		})
	})
}

func (a *App) tlsCAField(c *native.Context, value *string, disabled bool, editable func() bool) {
	a.pathField(c, "自定义 TLS CA 证书（可选）", value, disabled, func() {
		a.pickPath("选择 TLS CA 证书", *value, false,
			[]mygo.FileFilter{{Name: "PEM 证书", Extensions: []string{"pem", "crt", "cer"}}}, func(path string) {
				if editable() {
					*value = path
				}
			})
	})
}
