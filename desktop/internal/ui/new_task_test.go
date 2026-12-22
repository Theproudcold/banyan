package ui

import (
	"testing"
	"time"

	"banyan/desktop/internal/state"
	native "github.com/egoist/mygo/ui"
)

func TestNewTaskDialogFooterFits(t *testing.T) {
	for _, tc := range []struct {
		name          string
		width, height int
		errorMessage  string
	}{
		{"agent warning", 1012, 760, ""},
		{"validation and warning", 800, 600, "请填写任务说明"},
		{"narrow window", 560, 540, "请填写任务说明"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := desktopFixture()
			app := New(&state.AppStore{}, nil, nil)
			app.openTask(snap, "runner")
			app.tasks.form.error = tc.errorMessage
			tester := native.NewTester(func(c *native.Context) {
				c.SetTheme(app.nativeTheme(false))
				app.newTaskDialog(c, snap)
			}, tc.width, tc.height)
			tester.Frame()
			requireText(t, tester, "未检测到已就绪的 codex")
			dialog, ok := tester.AccessByRole(native.RoleDialog, "")
			if !ok {
				t.Fatal("missing task dialog")
			}
			for _, label := range []string{"关闭", "提交任务"} {
				button, ok := tester.AccessByRole(native.RoleButton, label)
				b, d := button.Bounds, dialog.Bounds
				if !ok || button.Offscreen || b.H < 34 || b.Y+b.H >= d.Y+d.H || b.X+b.W >= d.X+d.W {
					t.Errorf("%s outside dialog: button=%+v dialog=%+v", label, b, d)
				}
			}
			if tc.errorMessage == "" {
				return
			}
			before, _ := tester.Find("提交任务")
			target, _ := tester.Find("目标设备")
			tester.Scroll(target.X+5, target.Y+5, 0, 500)
			tester.Advance(400 * time.Millisecond)
			after, _ := tester.Find("提交任务")
			last, ok := tester.Find("更多选项")
			if !ok || last.H <= 0 || last.Y+last.H >= after.Y || after != before {
				t.Errorf("expected only the form to scroll: last field %v, submit %v -> %v", last, before, after)
			}
		})
	}
}
