package ui

import (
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
	snap.Update = state.UpdateStatus{Available: "v1.4.0", Message: "v1.4.0 已下载并通过校验"}
	app.page, app.settings = settingsPage, newSettingsForm(snap)
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.shell(c, snap)
		app.confirmDialog(c)
	}, 1040, 900)
	click(t, tester, "软件更新")
	tester.Frame()
	requireText(t, tester, "当前版本 v1.3.0")
	requireText(t, tester, snap.Update.Message)
	click(t, tester, "重启更新")
	tester.Frame()
	if !app.confirmOpen || app.exiting {
		t.Fatal("restart without confirmation")
	}
	click(t, tester, "返回")
	tester.Frame()
	if app.confirmOpen || app.exiting || store.Snapshot().Update.Installing {
		t.Fatal("cancelled restart")
	}
}
