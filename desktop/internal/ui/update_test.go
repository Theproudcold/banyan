package ui

import (
	"strings"
	"testing"

	"banyan/desktop/internal/state"
	"banyan/internal/version"
	native "github.com/egoist/mygo/ui"
)

func TestUpdateRequiresConfirmation(t *testing.T) {
	previous := version.Version
	version.Version = "v1.3.0"
	t.Cleanup(func() { version.Version = previous })
	store, _ := newUIStore(t)
	app := New(store, nil, nil)
	snap := desktopFixture()
	ready := state.UpdateStatus{Available: "v1.4.0", Notes: "新增任务统计", Message: "v1.4.0 已下载并通过校验"}
	snap.Update = state.UpdateStatus{Checking: true}
	app.page, app.settings = settingsPage, newSettingsForm(snap)
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.shell(c, snap)
		app.confirmDialog(c)
	}, 1040, 900)
	snap.Update = ready
	tester.Frame()
	requireText(t, tester, "Banyan v1.4.0 更新已就绪")
	requireText(t, tester, ready.Notes)
	requireText(t, tester, "安装并重启")
	click(t, tester, "稍后")
	tester.Frame()
	snap.Update = state.UpdateStatus{Checking: true}
	tester.Frame()
	snap.Update = ready
	tester.Frame()
	if app.updateOpen || app.exiting || store.Snapshot().Update.Installing {
		t.Fatal("deferred version prompted again or installed")
	}
	click(t, tester, "软件更新")
	tester.Frame()
	requireText(t, tester, "当前版本 v1.3.0")
	requireText(t, tester, snap.Update.Message)
	click(t, tester, "重启更新")
	tester.Frame()
	requireText(t, tester, ready.Notes)
	if !app.updateOpen || app.exiting {
		t.Fatal("restart without confirmation")
	}
	click(t, tester, "稍后")
	tester.Frame()
	if app.updateOpen || app.exiting || store.Snapshot().Update.Installing {
		t.Fatal("cancelled restart")
	}
	app.confirm("其他操作", "请确认", "继续", nil)
	snap.Update = state.UpdateStatus{Available: "v1.5.0"}
	tester.Frame()
	if app.updateOpen || !app.confirmOpen {
		t.Fatal("update overrode another confirmation")
	}
	click(t, tester, "返回")
	tester.Frame()
	requireText(t, tester, "Banyan v1.5.0 更新已就绪")
	requireText(t, tester, "此版本未提供更新说明。")
	snap.Update = state.UpdateStatus{Error: true, Message: "无效更新"}
	tester.Frame()
	if app.updateOpen {
		t.Fatal("withdrawn update still offered")
	}
}

func TestUpdatePromptAfterManualCheck(t *testing.T) {
	store, _ := newUIStore(t)
	app := New(store, nil, nil)
	snap := desktopFixture()
	app.page, app.settings = settingsPage, newSettingsForm(snap)
	app.settings.updatesOpen = true
	snap.Update = state.UpdateStatus{Checking: true}
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(true))
		app.shell(c, snap)
	}, 860, 560)
	tester.Frame()
	if app.updateOpen || !app.settings.updatesOpen {
		t.Fatal("prompt during download")
	}
	snap.Update = state.UpdateStatus{Available: "v2.0.0", Notes: strings.Repeat("• 新增任务统计\n", 100)}
	snap.Submitting = true
	tester.Frame()
	if app.updateOpen {
		t.Fatal("prompt during task submission")
	}
	snap.Submitting = false
	tester.Frame()
	if !app.updateOpen || app.settings.updatesOpen {
		t.Fatal("expected a single dialog after verification")
	}
	requireText(t, tester, "安装并重启")
	click(t, tester, "稍后")
	tester.Frame()
	if app.updateOpen {
		t.Fatal("long notes obscured the defer button")
	}
}
