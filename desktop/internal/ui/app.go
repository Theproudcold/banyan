package ui

import (
	"cmp"
	"context"
	"fmt"
	"time"

	"banyan/desktop/assets"
	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/protocol"
	"github.com/egoist/mygo"
	native "github.com/egoist/mygo/ui"
)

type page string

const (
	nodesPage    page = "设备"
	jobsPage     page = "任务"
	pluginsPage  page = "插件与接入"
	settingsPage page = "设置"
	networkPage  page = "网络与跨网连接"
)

var navigation = []struct {
	page page
	icon *native.SVG
	key  native.Key
}{
	{nodesPage, iconDevice, native.Key1},
	{jobsPage, iconTask, native.Key2},
	{pluginsPage, iconPlugin, native.Key3},
	{networkPage, iconNetwork, native.Key5},
	{settingsPage, iconSettings, native.Key4},
}

type App struct {
	openNetwork                               bool
	store                                     *state.AppStore
	window                                    *mygo.Window
	lightColors, darkColors                   *native.Theme
	appliedTheme                              host.ThemeMode
	markLight, markDark                       *native.SVG
	page                                      page
	form                                      connectionForm
	editingRole                               bool
	settings                                  settingsForm
	updateOpen                                bool
	promptedVersion                           string
	tasks                                     tasksView
	devices                                   deviceView
	cluster                                   clusterView
	integrations                              integrationsView
	pairOpen                                  bool
	nodeConfigOpen                            bool
	nodeConfig                                nodeConfigForm
	pairTab                                   int
	pairScope                                 string
	inviteScope, inviteTarget, inviteImageKey string
	inviteImage                               native.ImageSource
	deviceTab                                 int
	sshForm                                   *sshHostForm
	sshLogOpen, sshRemoveOpen                 bool
	sshLogID, sshRemoveID                     string
	sshCleanupRemote                          bool
	sshLogPane                                codePane
	pairAddress                               string
	pairCommandPane                           codePane
	confirmOpen                               bool
	confirmTitle, confirmBody, confirmButton  string
	confirmAction                             func()
	exit                                      func()
	setLogin                                  func(bool) error
	exiting                                   bool
	toast                                     string
	copied                                    map[string]time.Time
	trayError                                 bool
	picking                                   bool
	loginLaunch                               bool
}

func (a *App) SetLoginLaunch(fromLogin bool) { a.loginLaunch = fromLogin }

func shouldShowWindowOnStart(trayAvailable, fromLogin bool, prefs host.DesktopConfig, loadFailed bool) bool {
	if !trayAvailable || !prefs.Onboarded || loadFailed || !prefs.StartMinimized {
		return true
	}
	return !fromLogin && prefs.StartOnLogin
}

func New(store *state.AppStore, exit func(), setLogin func(bool) error) *App {
	return &App{store: store, lightColors: theme.NativeFor(false), darkColors: theme.NativeFor(true),
		markLight: native.MustParseSVG(assets.BrandMarkLight), markDark: native.MustParseSVG(assets.BrandMarkDark),
		page: nodesPage, exit: exit, setLogin: setLogin}
}

func ThemeSource(mode host.ThemeMode) mygo.ThemeSource {
	switch mode {
	case host.ThemeLight:
		return mygo.ThemeLight
	case host.ThemeDark:
		return mygo.ThemeDark
	default:
		return mygo.ThemeSystem
	}
}

func resolveDark(c *native.Context, mode host.ThemeMode) bool {
	switch mode {
	case host.ThemeLight:
		return false
	case host.ThemeDark:
		return true
	default:
		return c.Theme().Dark
	}
}

func paletteOf(c *native.Context) theme.Palette { return theme.For(c.Theme().Dark) }

func (a *App) nativeTheme(dark bool) *native.Theme {
	if dark {
		return a.darkColors
	}
	return a.lightColors
}

func (a *App) syncTheme(mode host.ThemeMode) {
	mode = host.NormalizeTheme(mode)
	if a.window == nil || a.appliedTheme == mode {
		return
	}
	a.appliedTheme = mode
	source := ThemeSource(mode)
	mygo.Theme.SetSource(source)
	a.window.SetWindowButtonsTheme(source)
}

func (a *App) setTheme(mode host.ThemeMode) {
	a.store.SetTheme(mode)
	a.syncTheme(mode)
}

func (a *App) Attach(ctx context.Context, window *mygo.Window, tray *Tray, trayFailed bool) {
	a.window, a.trayError = window, trayFailed
	first := true
	update := func() {
		snap := a.store.Snapshot()
		if snap.Update.Restart {
			a.beginExit()
			return
		}
		if snap.Ready {
			a.syncTheme(snap.Prefs.Theme)
		}
		if tray != nil {
			tray.Sync(snap)
		}
		if first && snap.Ready && !snap.Busy {
			first = false
			a.store.StartUpdates()
			if a.openNetwork {
				a.openNetwork = false
				a.OpenNetworkSettings()
				a.Show()
			} else if shouldShowWindowOnStart(tray != nil, a.loginLaunch, snap.Prefs, snap.LoadFailed) {
				a.Show()
			}
		}
	}
	update()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-a.store.Changes():
				window.Update(update)
			}
		}
	}()
}

func (a *App) OpenNetworkSettings() {
	if a.window == nil || !a.store.Snapshot().Ready {
		a.openNetwork = true
		return
	}
	if a.editingRole || a.otherDialogOpen() {
		return
	}
	a.navigate(networkPage, a.store.Snapshot())
	a.window.Invalidate()
}

func (a *App) Show() {
	if a.window == nil {
		return
	}
	a.window.Show()
	if a.window.IsMinimized() {
		a.window.Restore()
	}
	a.window.Focus()
}

func (a *App) View(c *native.Context) {
	snap := a.store.Snapshot()
	c.SetTheme(a.nativeTheme(resolveDark(c, snap.Prefs.Theme)))
	if a.exiting {
		native.Column(c).Fill().DragWindow().AlignItems(native.Center).Justify(native.Center).Children(func() {
			busyLine(c, "正在停止本机服务…")
		})
		return
	}
	if a.toast != "" {
		c.Toast(a.toast)
		a.toast = ""
	}
	if !snap.Busy && a.form.submitted && snap.Revision > a.form.submittedAt {
		a.form.submitted = false
		if snap.Prefs.Onboarded && !snap.Notice.Error {
			a.editingRole = false
			a.form = connectionForm{}
			a.page = nodesPage
			a.tasks = tasksView{}
			a.cluster = clusterView{}
			a.integrations = integrationsView{}
		}
	}
	switch {
	case !snap.Ready:
		native.Column(c).Fill().DragWindow().AlignItems(native.Center).Justify(native.Center).Children(func() {
			busyLine(c, "正在读取配置…")
		})
	case snap.LoadFailed:
		bar := c.TitleBar()
		native.Column(c).Fill().DragWindow().Padding(max(bar.Height, bar.Bottom, 32), 32, 32, 32).Gap(theme.Gap).Children(func() {
			a.brand(c, 40)
			heading(c, "无法读取配置")
			banner(c, snap.Notice.Message, bad)
			if secondary(c, "重新读取", snap.Busy) {
				a.store.RetryLoad()
			}
		})
	case !snap.Prefs.Onboarded || a.editingRole:
		a.onboarding(c, snap)
	default:
		a.shell(c, snap)
	}
	a.confirmDialog(c)
}

func (a *App) brand(c *native.Context, size float32) {
	p := paletteOf(c)
	mark, ink := a.markLight, p.Trunk
	if c.Theme().Dark {
		mark, ink = a.markDark, p.Ink
	}
	native.Row(c).Gap(theme.Space2).Children(func() {
		if mark != nil {
			native.Image(c, mark).Size(size, size)
		}
		native.Text(c, "banyan").FontSize(23).FontWeight(700).TextColor(ink)
	})
}

func windowChromeTop(bar native.TitleBar) (dragHeight, contentTop float32) {
	h := max(bar.Height, bar.Bottom)
	if h > 0 {
		return h, theme.Space2
	}
	return theme.Gap, theme.Space1
}

func (a *App) shell(c *native.Context, snap state.AppSnapshot) {
	if snap.WorkerOnly {
		a.devices = deviceView{}
		if a.page == jobsPage {
			a.page, a.tasks.form.open = nodesPage, false
		}
		a.pairOpen, a.sshLogOpen, a.sshRemoveOpen = false, false, false
		if a.nodeConfigOpen {
			a.closeNodeConfig()
		}
	}
	if a.store != nil {
		a.store.SetViewInterest(state.ViewInterest{
			OnDevices:  a.page == nodesPage,
			OnJobs:     a.page == jobsPage,
			RouterOpen: a.cluster.routerOpen,
			SSHOpen:    a.sshForm != nil || a.sshLogOpen || a.sshRemoveOpen,
		})
	}
	width, _ := c.Size()
	bar := c.TitleBar()
	dragHeight, contentTop := windowChromeTop(bar)
	sidebarTop := float32(theme.Gap)
	if bar.Left > 0 {
		sidebarTop = max(bar.Bottom, bar.Height) + theme.Space3
	}
	navWidth := float32(208)
	if width < 980 {
		navWidth = 164
	}
	a.syncUpdatePrompt(snap)
	if !a.otherDialogOpen() && !a.settings.updatesOpen && !a.updateOpen {
		for _, item := range navigation {
			if c.Shortcut(native.Cmd, item.key) {
				a.navigate(item.page, snap)
			}
		}
		if c.Shortcut(native.Cmd, native.KeyN) && snap.Connection == state.Connected && !snap.Submitting && canDispatch(snap) {
			a.openTask(snap, "")
		}
	}
	entries := deviceEntries(snap)
	online, running := deviceTotals(entries)
	native.Row(c).Fill().AlignItems(native.Stretch).Children(func() {
		native.Column(c.Key("sidebar")).Width(navWidth).Shrink(0).Gap(theme.Space2).
			Padding(sidebarTop, theme.Space3, theme.Gap, theme.Space3).Background(paletteOf(c).SidebarBg).DragWindow().Children(func() {
			a.brand(c, 34)
			roleText := activeModeLabel(snap)
			roleIcon := iconHost
			switch snap.Prefs.Mode {
			case host.Worker:
				roleIcon = iconWorker
			case host.Control:
				roleIcon = iconControl
			}
			palette := paletteOf(c)
			roleEnabled := !snap.Busy && !snap.Submitting
			roleButton := native.ButtonBase(c.Key("role-switch")).Label(roleText).Role(native.RoleButton).
				FillWidth().MinHeight(34).Padding(6, 10).Gap(6).Radius(theme.Control).AlignItems(native.Center).
				Shrink(0).Disabled(!roleEnabled).Tooltip("切换角色或连接")
			if roleEnabled {
				roleButton.Cursor(native.CursorPointer)
			}
			hoverSurface(c, roleButton, palette.Surface, palette.Line, false, !roleEnabled)
			roleButton.Children(func() {
				native.Icon(c, roleIcon).Size(14, 14).Shrink(0).TextColor(palette.Forest)
				native.Text(c, roleText).FontSize(theme.Small).FontWeight(550).TextColor(palette.Ink).SingleLine()
				native.Box(c).Grow(1).MinWidth(0)
				native.Text(c, "切换").FontSize(12).TextColor(palette.Muted).Shrink(0).SingleLine()
			})
			if roleButton.Clicked() {
				a.editConnection(snap, false)
				c.Invalidate()
			}
			native.Box(c).Height(theme.Space1)
			for _, item := range navigation {
				if snap.WorkerOnly && item.page == jobsPage {
					continue
				}
				if item.page == settingsPage && !snap.WorkerOnly {
					a11yLabel := "告警"
					if snap.UnackedAlerts > 0 {
						a11yLabel = fmt.Sprintf("告警（%d）", snap.UnackedAlerts)
					}
					alert := rowButton(c.Key("alerts"), a11yLabel, false).MinHeight(42).Gap(theme.Space2)
					ghostHover(c, alert)
					iconInk := palette.Muted
					if snap.UnackedAlerts > 0 {
						iconInk = palette.Amber
					}
					alert.Children(func() {
						native.Box(c).Width(3).Height(24).Shrink(0).Radius(2).Background(native.Color{})
						native.Icon(c, iconWarning).Size(16, 16).Shrink(0).TextColor(iconInk)
						native.Text(c, "告警").TextColor(rowTitleColor(c, false)).FontSize(theme.Small).FontWeight(550).Shrink(0)
						native.Box(c).Grow(1).MinWidth(0)
						if snap.UnackedAlerts > 0 {
							native.Text(c, fmt.Sprint(snap.UnackedAlerts)).Font(theme.Mono).FontSize(11).
								Shrink(0).Padding(2, 6).Background(palette.AmberSurface).TextColor(palette.Amber).Radius(theme.Badge)
						}
						native.Box(c).Width(1).Shrink(0)
					})
					if alert.Clicked() {
						a.cluster.watchdogOpen = true
						c.Invalidate()
					}
				}
				selected := a.page == item.page
				title := string(item.page)
				if item.page == networkPage {
					title = "网络设置"
				}
				button := rowButton(c.Key(item.page), title, false).MinHeight(42).Gap(theme.Space2).Checked(selected)
				bg, ink, accent := palette.SidebarBg, rowTitleColor(c, selected), palette.SidebarBg
				switch {
				case selected:
					bg, accent = palette.SageTint, palette.Forest
				case button.Hovered():
					bg = palette.SurfaceHover
					accent = bg
				}
				button.Background(button.AnimateColor("nav", bg, interaction)).TextColor(ink).Children(func() {
					native.Box(c).Width(3).Height(24).Shrink(0).Radius(2).Background(accent)
					native.Icon(c, item.icon).Size(16, 16).Shrink(0)
					native.Text(c, title).TextColor(ink).FontSize(theme.Small).FontWeight(550).Shrink(0)
					native.Box(c).Grow(1).MinWidth(0)
					var count int
					switch item.page {
					case nodesPage:
						count = online
					case jobsPage:
						count = running
					}
					if item.page == settingsPage && snap.Update.Available != "" {
						badge(c, "有更新", good)
					}
					if item.page == nodesPage || (item.page == jobsPage && running > 0) {
						countInk := ink
						if c.Theme().Dark {
							countInk = palette.Muted
							if selected {
								countInk = palette.Ink
							}
						}
						native.Text(c, fmt.Sprint(count)).Font(theme.Mono).FontSize(11).
							Shrink(0).Padding(2, 5).Background(palette.Page).TextColor(countInk).Radius(theme.Badge)
					}
					native.Box(c).Width(1).Shrink(0)
				})
				if button.Clicked() {
					a.navigate(item.page, snap)
					c.Invalidate()
				}
			}
			native.Box(c).Grow(1)
			if _, h := c.Size(); h >= 770 {
				native.Image(c, artGrove).Size(navWidth-24, (navWidth-24)*.78)
			}
			native.Box(c).FillWidth().Height(1).Shrink(0).Background(palette.Line)
			hubHost := hubHostLabel(snap.HubURL)
			hubPrimary := cmp.Or(snap.HubName, hubHost)
			hubTip := hubPrimary
			if snap.HubName != "" && hubHost != "" {
				hubTip = snap.HubName + " · " + hubHost
			}
			native.Column(c).FillWidth().Gap(2).Tooltip(hubTip).Children(func() {
				native.Text(c, hubPrimary).FontSize(13).FontWeight(600).TextColor(palette.Ink).MaxLines(1)
				if snap.HubName != "" && hubHost != "" {
					muted(c, hubHost).Font(theme.Mono).FontSize(11.5).MaxLines(1)
				}
			})
			native.Row(c).FillWidth().Shrink(0).Gap(theme.Space1).AlignItems(native.Center).Justify(native.SpaceBetween).Children(func() {
				native.Box(c).Grow(1).MinWidth(0).Children(func() { a.sidebarConnection(c, snap) })
				a.themeShortcut(c)
			})
		})
		native.Box(c).Width(1).FillHeight().Shrink(0).Background(paletteOf(c).Line)
		native.Column(c).Grow(1).MinWidth(0).FillHeight().Children(func() {
			native.Box(c.Key("window-drag")).FillWidth().Height(dragHeight).Shrink(0).DragWindow()
			pageContainer := native.Scroll
			if a.page == jobsPage {
				pageContainer = native.Column
			}
			pageBody := pageContainer(c.Key(a.page)).Grow(1).FillWidth().MinWidth(0)
			if a.page == jobsPage {
				pageBody.MinHeight(0)
			}
			pageBody.Children(func() {
				content := native.Column(c).FillWidth().MaxWidth(theme.ContentMax).AlignSelf(native.Center).
					Padding(contentTop, 24, 24, 24).Gap(theme.Space4)
				if a.page == jobsPage {
					content.Grow(1).MinHeight(0).Padding(contentTop, 24, 16, 24).Gap(theme.Space3)
				}
				content.Children(func() {
					if snap.ConnectionError != "" {
						if snap.AuthFailed {
							ink, background := bad.colors(c)
							native.Row(c.Key("reconnect")).FillWidth().Gap(theme.Space2).AlignItems(native.Center).
								Padding(theme.Space2, theme.Space3).Background(background).Radius(theme.Control).Children(func() {
								text(c, snap.ConnectionError).Grow(1).MinWidth(0).TextColor(ink)
								if secondary(c, "重新连接", snap.Busy || snap.Submitting) {
									a.editConnection(snap, true)
									c.Invalidate()
								}
							})
						} else {
							banner(c, snap.ConnectionError, bad)
						}
						if !snap.LastSuccess.IsZero() {
							muted(c, "上次连接  "+snap.LastSuccess.Local().Format("01-02 15:04:05"))
						}
					}
					if a.trayError {
						banner(c, "系统托盘不可用，关闭窗口将退出 Banyan。", caution)
					}
					colors := good
					if snap.Notice.Error {
						colors = bad
					}
					if !a.pairOpen {
						banner(c, snap.Notice.Message, colors)
					}
					switch a.page {
					case nodesPage:
						a.nodes(c, snap, entries)
					case jobsPage:
						a.jobs(c, snap)
					case pluginsPage:
						a.plugins(c, snap)
					case settingsPage:
						a.settingsPage(c, snap)
					case networkPage:
						a.networkPage(c, snap)
					}
				})
			})
		})
	})
	a.deviceInspector(c, snap)
	a.pairDialog(c, snap)
	a.nodeConfigDialog(c, snap)
	a.sshHostDialogs(c, snap)
	a.clusterDialogs(c, snap)
	if a.page == jobsPage {
		a.newTaskDialog(c, snap)
	}
	if a.updateOpen && !a.otherDialogOpen() {
		a.updateDialog(c, snap)
	}
}

func (a *App) otherDialogOpen() bool {
	return a.confirmOpen || a.pairOpen || a.nodeConfigOpen || a.tasks.form.open || a.sshLogOpen || a.sshRemoveOpen ||
		a.devices.inspecting || a.cluster.watchdogOpen || a.cluster.routerOpen || a.cluster.tokensOpen
}

func (a *App) sidebarConnection(c *native.Context, snap state.AppSnapshot) {
	status, colors := connectionStatus(snap)
	if snap.Connection == state.Disconnected || snap.AuthFailed {
		hint := "重新检查主机连接"
		if snap.AuthFailed {
			hint = "更新连接凭据"
		}
		button := rowButton(c.Key("connection-status"), "重新连接", snap.Busy || snap.Submitting).
			Gap(theme.Space1).Tooltip(hint)
		button.Children(func() {
			statusPill(c, status, colors)
			native.Icon(c, iconArrow).Size(14, 14).TextColor(paletteOf(c).Muted)
		})
		if button.Clicked() {
			if snap.AuthFailed {
				a.editConnection(snap, true)
			} else {
				a.navigate(settingsPage, snap)
				a.settings.testing = true
				a.store.TestHubConnection()
			}
			c.Invalidate()
		}
		return
	}
	native.Row(c).Gap(theme.Space1).AlignItems(native.Center).Children(func() {
		statusPill(c, status, colors)
		if snap.Connection == state.Connecting {
			native.Spinner(c).Size(14, 14).TextColor(paletteOf(c).Forest).Label(status)
		}
	})
}

func (a *App) themeShortcut(c *native.Context) {
	mode, icon, label := host.ThemeDark, iconMoon, "切换为深色主题"
	if c.Theme().Dark {
		mode, icon, label = host.ThemeLight, iconSun, "切换为浅色主题"
	}
	button := native.ButtonBase(c.Key("theme-shortcut")).Size(30, 30).Shrink(0).Center().Radius(theme.Control).
		Role(native.RoleButton).Label(label).Tooltip(label)
	ghostHover(c, button)
	button.Children(func() {
		native.Icon(c, icon).Size(16, 16).TextColor(paletteOf(c).Muted)
	})
	if button.Clicked() {
		a.setTheme(mode)
		c.Invalidate()
	}
}

func connectionStatus(snap state.AppSnapshot) (string, tone) {
	switch {
	case snap.AuthFailed:
		return "凭据已失效", bad
	case snap.Connection == state.Connected:
		if snap.Prefs.Mode == host.Host && snap.Runtime.ExternalHub {
			return "已连本机主机", good
		}
		return "主机已连接", good
	case snap.Connection == state.Connecting:
		return "正在连接主机", caution
	default:
		return "主机未连接", bad
	}
}

func (a *App) navigate(next page, snap state.AppSnapshot) {
	if a.page == next || snap.WorkerOnly && next == jobsPage {
		return
	}
	if a.page == networkPage && next == settingsPage {
		a.backFromNetwork(snap)
		return
	}
	if next == networkPage && a.page != settingsPage {
		a.settings = newSettingsForm(snap)
	}
	a.page = next
	if next != jobsPage {
		a.tasks.fromDevices, a.tasks.fromAlerts, a.tasks.openLog = false, false, ""
	}
	switch next {
	case settingsPage:
		a.settings = newSettingsForm(snap)
	case networkPage:
		a.settings.network = newNetworkForm(snap.Network)
	case pluginsPage:
		if !a.integrations.started {
			a.integrations.started = true
			a.store.CheckDoctor()
			if !snap.WorkerOnly {
				a.store.RefreshMCP()
			}
		}
	}
}

func (a *App) openTask(snap state.AppSnapshot, target string) {
	if snap.WorkerOnly || snap.Connection != state.Connected || snap.Submitting || !canDispatch(snap) {
		return
	}
	a.devices.inspecting = false
	if a.page == nodesPage {
		a.tasks.fromDevices = true
	}
	a.navigate(jobsPage, snap)
	if a.tasks.form.kind == "" {
		a.tasks.formRevision++
		a.tasks.form = newTaskForm()
		if snap.Access.Scope == "operator" {
			a.tasks.form.kind = protocol.Command
		}
	}
	if a.tasks.form.target != target {
		a.tasks.form.agentChosen = false
	}
	a.tasks.form.target = target
	if target != "" {
		a.store.SetTaskViewMode(state.TaskViewJobs)
	}
	a.tasks.form.open = true
}

func jobKind(kind string) string {
	switch kind {
	case protocol.Command:
		return "命令任务"
	case protocol.Pipeline:
		return "流水线"
	case protocol.RemoteCodex:
		return "远程 Codex"
	case protocol.RemoteAgent:
		return "远程 Agent"
	case protocol.PluginJob:
		return "插件任务"
	case protocol.SyncRepoJob:
		return "仓库同步"
	case protocol.TransferFilesJob:
		return "文件传输"
	default:
		return "任务"
	}
}

func jobStatus(status string) (string, tone) {
	switch status {
	case protocol.Dispatched:
		return "已分派", neutral
	case protocol.Running:
		return "运行中", good
	case protocol.Cancelling:
		return "取消中", caution
	case protocol.Succeeded:
		return "已完成", good
	case protocol.Failed:
		return "失败", bad
	case protocol.Cancelled:
		return "已取消", neutral
	case protocol.Skipped:
		return "已跳过", neutral
	default:
		return "状态未知", neutral
	}
}

func jobOutcome(status, failureKind string, exitCode int) (string, tone) {
	if status == protocol.Failed {
		kind := protocol.JobResult{Status: status, FailureKind: failureKind, ExitCode: exitCode}.NormalizedFailureKind()
		switch kind {
		case protocol.FailureTransport:
			return "链路中断", bad
		case protocol.FailureTimeout:
			return "执行超时", caution
		case protocol.FailureExecError:
			return "远端无法启动", caution
		default:
			return fmt.Sprintf("退出码 %d", exitCode), caution
		}
	}
	return jobStatus(status)
}

func sessionOutcome(session protocol.SessionSummary) (string, tone) {
	if session.Status == protocol.Failed {
		if session.DeliveryFailedCount > 0 {
			return "链路中断", bad
		}
		return jobOutcome(protocol.Failed, session.LatestFailureKind, session.LatestExitCode)
	}
	return jobStatus(session.Status)
}

func deliveryLinkLabel(path, region string) string {
	switch path {
	case "lan":
		return "局域网直连"
	case "direct":
		return "直连"
	case "bridge":
		if region != "" {
			return "加密中继 · " + region
		}
		return "加密中继"
	case "ssh":
		return "SSH 穿透"
	default:
		return path
	}
}

func jobDeliverySummary(job protocol.JobRecord) string {
	var text string
	switch {
	case job.Status == protocol.Dispatched:
		text = "已派发 · 等待设备确认"
	case !job.Terminal():
		text = "已送达 · 执行中"
	case job.TransportFailed():
		text = "链路中断 · 未收到回执"
	default:
		text = "已送达并回传"
	}
	if link := deliveryLinkLabel(job.DeliveryPath, job.DeliveryRegion); link != "" {
		return text + "（" + link + "）"
	}
	return text
}

func (a *App) confirm(title, body, button string, action func()) {
	a.confirmOpen, a.confirmTitle, a.confirmBody, a.confirmButton, a.confirmAction = true, title, body, button, action
	if a.window != nil {
		a.window.Invalidate()
	}
}

func (a *App) confirmDialog(c *native.Context) {
	modalDialog(c, "confirmation", &a.confirmOpen, func() {
		native.Column(c).Width(400).Gap(theme.Space3).Children(func() {
			subheading(c, a.confirmTitle)
			text(c, a.confirmBody)
			native.Row(c).Justify(native.End).Gap(theme.Space2).Children(func() {
				if secondary(c, "返回", false) {
					a.confirmOpen = false
				}
				if danger(c, a.confirmButton, false) {
					a.confirmOpen = false
					if a.confirmAction != nil {
						a.confirmAction()
					}
				}
			})
		})
	})
}

func (a *App) RequestExit() {
	if a.exiting {
		return
	}
	snap := a.store.Snapshot()
	if snap.Update.Installing {
		return
	}
	_, running := snap.OnlineAndRunning()
	local, _ := snap.LocalNode()
	if (snap.Runtime.HubRunning && !snap.Runtime.ExternalHub && running > 0) || local.Metrics.ActiveJobs > 0 {
		a.Show()
		a.confirm("退出 Banyan", "退出会停止本机托管服务，并中断正在执行的本机任务。", "退出 Banyan", a.beginExit)
		return
	}
	a.beginExit()
}

func (a *App) beginExit() {
	if a.exiting {
		return
	}
	a.exiting = true
	if a.window != nil {
		a.window.Invalidate()
	}
	a.exit()
}

func remainingText(remaining time.Duration) string {
	seconds := max(0, int((remaining+time.Second-time.Nanosecond)/time.Second))
	return fmt.Sprintf("%02d:%02d", seconds/60, seconds%60)
}
