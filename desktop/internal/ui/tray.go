package ui

import (
	"fmt"

	"banyan/desktop/assets"
	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"github.com/egoist/mygo"
)

type trayIcon int

const (
	warningIcon trayIcon = iota
	healthyIcon
	pausedIcon
)

type Tray struct {
	tray *mygo.Tray
	app  *App
	last trayView
}

type trayView struct {
	label                                            string
	icon                                             trayIcon
	globalEnabled, localEnabled, paused, localPaused bool
}

func NewTray(app *App) (*Tray, error) {
	tray, err := mygo.NewTray(mygo.TrayOptions{
		ID: "banyan-status", Icon: assets.TrayWarn, ToolTip: "Banyan · 正在启动",
	})
	if err != nil {
		return nil, err
	}
	tray.OnClick(app.Show)
	return &Tray{tray: tray, app: app}, nil
}

func (t *Tray) Close() { t.tray.Destroy() }

func (t *Tray) Sync(snap state.AppSnapshot) {
	label, icon, _ := trayStatus(snap)
	node, found := snap.LocalNode()
	enabled := snap.Connection == state.Connected && !snap.Busy && !snap.WorkerOnly
	next := trayView{label: label, icon: icon, globalEnabled: enabled,
		localEnabled: enabled && found && node.Online, paused: snap.Paused, localPaused: node.Paused}
	if next == t.last {
		return
	}
	if next.icon != t.last.icon {
		icons := [...][]byte{assets.TrayWarn, assets.TrayOK, assets.TrayPaused}
		_ = t.tray.SetIcon(icons[next.icon], false)
	}
	t.tray.SetToolTip("Banyan · " + label)
	t.last = next
	globalLabel, localLabel := "全部暂停", "暂停本机接单"
	if next.paused {
		globalLabel = "恢复全部"
	}
	if next.localPaused {
		localLabel = "恢复本机接单"
	}
	t.tray.SetMenu(mygo.NewMenu([]*mygo.MenuItem{
		{Label: label, Disabled: true},
		{Label: "打开 Banyan", Click: func(*mygo.MenuItem, *mygo.Window) { t.app.Show() }},
		{Label: globalLabel, Disabled: !next.globalEnabled, Click: func(*mygo.MenuItem, *mygo.Window) {
			current := t.app.store.Snapshot()
			if !current.Paused {
				t.app.Show()
			}
			t.app.toggleGlobal(current)
		}},
		{Label: localLabel, Disabled: !next.localEnabled, Click: func(*mygo.MenuItem, *mygo.Window) {
			current := t.app.store.Snapshot()
			if local, found := current.LocalNode(); found {
				if !local.Paused {
					t.app.Show()
				}
				t.app.toggleNode(current, local)
			}
		}},
		{Label: "添加设备", Disabled: !next.globalEnabled, Click: func(*mygo.MenuItem, *mygo.Window) {
			t.app.Show()
			t.app.openPair(t.app.store.Snapshot())
		}},
		{Label: "退出 Banyan", Click: func(*mygo.MenuItem, *mygo.Window) { t.app.RequestExit() }},
	}))
}

func trayStatus(snap state.AppSnapshot) (string, trayIcon, tone) {
	switch {
	case snap.LoadFailed:
		return "配置读取失败", pausedIcon, bad
	case !snap.Ready:
		return "正在启动", warningIcon, caution
	case !snap.Prefs.Onboarded:
		return "等待设置", warningIcon, caution
	case !snap.WorkerOnly && snap.Connection == state.Connected && snap.UnackedAlerts > 0:
		return fmt.Sprintf("%d 条未确认告警", snap.UnackedAlerts), warningIcon, caution
	case snap.Paused && snap.Connection == state.Connected:
		return "已暂停全部接单", pausedIcon, bad
	case snap.Connection == state.Connecting:
		return "正在连接主机", warningIcon, caution
	case snap.Connection != state.Connected:
		return "连接主机失败", pausedIcon, bad
	}
	if snap.Prefs.Mode == host.Host && !snap.Runtime.HubRunning {
		return "本机主机已停止", pausedIcon, bad
	}
	if snap.Prefs.Mode != host.Control && snap.Prefs.LocalWorker {
		local, found := snap.LocalNode()
		if !snap.Runtime.WorkerRunning {
			return "本机执行已停止", pausedIcon, bad
		}
		if !found || !local.Online {
			return "本机执行正在连接", warningIcon, caution
		}
		if local.Paused {
			return "本机接单已暂停", pausedIcon, bad
		}
	}
	for _, group := range deviceGroups(snap) {
		if !group[0].Online {
			return "有设备离线", warningIcon, caution
		}
	}
	if snap.Runtime.WorkerRunning && !snap.Runtime.DesktopOK {
		return "本机桌面不可用", warningIcon, caution
	}
	return "连接正常", healthyIcon, good
}
