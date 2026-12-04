package ui

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/desktop/internal/theme"
	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	native "github.com/egoist/mygo/ui"
)

func TestBuiltInIconsRender(t *testing.T) {
	icons := []struct {
		name string
		art  *native.SVG
	}{
		{"device", iconDevice}, {"task", iconTask}, {"plugin", iconPlugin}, {"settings", iconSettings},
		{"plus", iconPlus}, {"copy", iconCopy}, {"check", iconCheck}, {"refresh", iconRefresh},
		{"pause", iconPause}, {"play", iconPlay}, {"more", iconMore}, {"terminal", iconTerminal},
		{"pipeline", iconPipeline}, {"codex", iconCodex}, {"desktop", iconDesktop}, {"warning", iconWarning},
		{"search", iconSearch}, {"folder", iconFolder}, {"host", iconHost}, {"worker", iconWorker},
		{"control", iconControl}, {"arrow", iconArrow},
	}
	const cell = 24
	img := native.Render(func(c *native.Context) {
		c.SetTheme(theme.Native())
		native.Row(c).Fill().Background(theme.Page).Children(func() {
			for _, icon := range icons {
				native.Box(c.Key(icon.name)).Size(cell, cell).Shrink(0).Center().Children(func() {
					native.Icon(c, icon.art).Size(16, 16).TextColor(theme.Forest)
				})
			}
		})
	}, cell*len(icons), cell, 1)
	background := img.RGBAAt(0, 0)
	for i, icon := range icons {
		pixels := 0
		for y := 3; y < cell-3; y++ {
			for x := i*cell + 3; x < (i+1)*cell-3; x++ {
				if img.RGBAAt(x, y) != background {
					pixels++
				}
			}
		}
		if pixels < 8 {
			t.Errorf("%s did not draw a visible icon (%d pixels)", icon.name, pixels)
		}
	}
}

const (
	firstFixtureJob  = "00000000000000000000000000000001"
	secondFixtureJob = "00000000000000000000000000000002"
)

func desktopFixture() state.AppSnapshot {
	return state.AppSnapshot{
		Ready: true, Connection: state.Connected,
		Prefs:    host.DesktopConfig{Onboarded: true, Mode: host.Host},
		NodeName: "本地工作站", HubName: "开发主机", HubURL: "http://127.0.0.1:7788",
		Runtime: host.LocalRuntimeStatus{Mode: host.Host, HubRunning: true, WorkerRunning: true, NodeID: "local"},
		Nodes: []state.Node{
			{ID: "runner", Name: "构建设备", OS: "linux", Arch: "amd64", Online: true},
			{ID: "local", Name: "本地工作站", OS: "windows", Arch: "amd64", Online: true},
		},
		Jobs: []state.Job{
			{ID: firstFixtureJob, NodeID: "runner", Kind: protocol.Command, Command: "go test", Status: protocol.Succeeded},
			{ID: secondFixtureJob, NodeID: "local", Kind: protocol.Command, Command: "go build", Status: protocol.Running},
		},
		SelectedJobID: firstFixtureJob,
		SelectedJob: &protocol.JobRecord{
			JobID: firstFixtureJob, NodeID: "runner", Status: protocol.Succeeded,
			Request: protocol.JobRequest{Kind: protocol.Command, Command: "go test"},
		},
		Plugins: []host.PluginState{
			{Name: "playwright", Label: "浏览器插件", Description: "控制浏览器", Tools: []string{"npx"}},
		},
		Doctor: host.DoctorReport{Tools: []host.ToolState{{Name: "npx", Status: host.ToolReady}}},
	}
}

func shellTester(app *App, fixture state.AppSnapshot, width, height int) *native.Tester {
	return native.NewTester(func(c *native.Context) {
		c.SetTheme(app.colors)
		snap := fixture
		current := app.store.Snapshot()
		snap.JobFilter, snap.SessionFilter = current.JobFilter, current.SessionFilter
		app.shell(c, snap)
	}, width, height)
}

func click(t *testing.T, tester *native.Tester, label string) {
	t.Helper()
	if err := tester.Click(label); err != nil {
		t.Fatalf("%v; visible labels: %v", err, tester.Texts())
	}
}

func requireText(t *testing.T, tester *native.Tester, label string) {
	t.Helper()
	if !tester.HasText(label) {
		t.Fatalf("missing %q in %v", label, tester.Texts())
	}
}

func TestOnboardingRoleCard(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	app.form.mode = host.Worker
	snap := state.AppSnapshot{Ready: true, NodeName: "本地工作站", ListenAddr: "0.0.0.0:7788", Discovering: true}
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.colors)
		app.onboarding(c, snap)
	}, 900, 740)
	requireText(t, tester, "正在查找局域网中的主机")
	// Click the description, away from the role title and badge.
	click(t, tester, "在这台电脑调度任务，也可执行任务")
	if app.form.mode != host.Host || app.form.name != snap.NodeName {
		t.Fatalf("role card did not select the host: %+v", app.form)
	}
	requireText(t, tester, "启动主机")
	if tester.HasText("0.0.0.0:7788") {
		t.Fatal("listen address should start collapsed")
	}
	click(t, tester, "高级：修改监听地址")
	requireText(t, tester, "监听地址")
}

func TestDeviceActions(t *testing.T) {
	for _, label := range []string{"查看任务", "派发任务"} {
		t.Run(label, func(t *testing.T) {
			store := &state.AppStore{}
			app := New(store, nil, nil)
			tester := shellTester(app, desktopFixture(), 1200, 820)
			// The fixture lists the remote device first. The first action
			// on screen belongs to the promoted local device.
			click(t, tester, label)
			if app.page != jobsPage || store.Snapshot().TaskViewMode != state.TaskViewJobs {
				t.Fatalf("device action did not open the job list: %q, %q", app.page, store.Snapshot().TaskViewMode)
			}
			if label == "查看任务" {
				if filter := store.Snapshot().JobFilter; filter.NodeID != "local" || filter.Status != "" {
					t.Fatalf("wrong device filter: %+v", filter)
				}
			} else {
				requireText(t, tester, "目标设备")
				if !app.tasks.form.open || app.tasks.form.target != "local" {
					t.Fatalf("new task target = %q, open = %t", app.tasks.form.target, app.tasks.form.open)
				}
			}
		})
	}

	app := New(&state.AppStore{}, nil, nil)
	snap := desktopFixture()
	snap.Nodes = snap.Nodes[:1]
	snap.Runtime.WorkerRunning = false
	tester := shellTester(app, snap, 840, 740)
	click(t, tester, "本机管理")
	if menu := tester.Menu(); len(menu) != 3 || menu[1] != "启动本机执行" {
		t.Fatalf("local service fallback menu: %v", menu)
	}
}

func TestPairingCopyFeedback(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := desktopFixture()
	snap.Pair = hub.PairCode{Code: "217483", ExpiresAt: time.Now().Add(time.Minute)}
	app.pairOpen, app.pairAddress = true, snap.HubURL
	tester := shellTester(app, snap, 1080, 780)
	requireText(t, tester, "剩余")
	click(t, tester, "217483")
	if tester.Clipboard() != snap.Pair.Code {
		t.Fatal("clicking the pairing code did not copy it")
	}
	requireText(t, tester, "已复制")
	tester.Advance(1501 * time.Millisecond)
	if _, found := tester.Find("已复制"); found {
		t.Fatal("copy feedback did not expire")
	}
	click(t, tester, "Linux 命令行加入")
	requireText(t, tester, "复制加入命令")
}

func TestJobsSplitTabsAndSearch(t *testing.T) {
	store, _ := newUIStore(t)
	app := New(store, nil, nil)
	tester := shellTester(app, desktopFixture(), 1200, 820)
	tester.Key(native.Cmd, native.Key2)
	if app.page != jobsPage || app.tasks.splitWidth != 300 {
		t.Fatalf("keyboard navigation or initial split failed: %q, %.0f", app.page, app.tasks.splitWidth)
	}
	divider, ok := tester.Find("Divider")
	if !ok {
		t.Fatalf("splitter not rendered: %v", tester.Texts())
	}
	x, y := divider.X+divider.W/2, divider.Y+divider.H/2
	tester.Press(x, y)
	tester.Move(x+200, y)
	tester.Release(x+200, y)
	if app.tasks.splitWidth != 440 {
		t.Fatalf("splitter width after drag = %v, want 440", app.tasks.splitWidth)
	}
	divider, _ = tester.Find("Divider")
	x = divider.X + divider.W/2
	tester.ClickAt(x, y)
	tester.ClickAt(x, y)
	if app.tasks.splitWidth != 300 {
		t.Fatalf("splitter width after reset = %v, want 300", app.tasks.splitWidth)
	}
	click(t, tester, "变更 Diff")
	requireText(t, tester, "这项任务没有变更补丁")
	click(t, tester, "完整日志")
	requireText(t, tester, "这项任务暂无完整日志")
	click(t, tester, "截图原图")
	requireText(t, tester, "这项任务没有截图")
	click(t, tester, "摘要")
	requireText(t, tester, "退出码")

	click(t, tester, "go test，已完成")
	tester.Key(0, native.KeyDown)
	if id, focused := store.Snapshot().SelectedJobID, tester.Focused("go build，运行中"); id != secondFixtureJob || !focused {
		t.Fatalf("down arrow: selected %q, next row focused: %t", id, focused)
	}
	tester.Key(0, native.KeyUp)
	if id, focused := store.Snapshot().SelectedJobID, tester.Focused("go test，已完成"); id != firstFixtureJob || !focused {
		t.Fatalf("up arrow: selected %q, previous row focused: %t", id, focused)
	}

	click(t, tester, "搜索任务")
	tester.Type("本地工作站")
	requireText(t, tester, "go build，运行中")
	if tester.HasText("go test，已完成") {
		t.Fatal("device-name search left a nonmatching row visible")
	}
	tester.SetSize(860, 740)
	click(t, tester, "返回列表")
	if app.tasks.narrowDetail {
		t.Fatal("narrow detail did not return to task list")
	}
	tester.Key(native.Cmd, native.KeyN)
	requireText(t, tester, "目标设备")
}

func TestSessionTaskView(t *testing.T) {
	store, _ := newUIStore(t)
	app := New(store, nil, nil)
	snap := desktopFixture()
	snap.TaskViewMode = state.TaskViewSessions
	now := time.Now()
	summary := protocol.SessionSummary{
		SessionID: "build", Title: "构建工作区", Origin: protocol.OriginDesktop, ClientName: "banyan-desktop",
		Status: protocol.Running, JobCount: 2, ActiveCount: 1, FailedCount: 1, DiffCount: 1,
		Workspace: "/work/build", NodeIDs: []string{"runner"}, CreatedAt: now, UpdatedAt: now,
	}
	failure := protocol.JobRecord{
		JobResult: protocol.JobResult{JobID: firstFixtureJob, Status: protocol.Failed, ErrorHighlights: []string{"测试失败"}},
		NodeID:    "runner", Request: protocol.JobRequest{Kind: protocol.Command, Command: "go test"},
	}
	running := protocol.JobRecord{
		JobResult: protocol.JobResult{JobID: secondFixtureJob, Status: protocol.Running, ChangedFiles: []string{"build.go"}},
		NodeID:    "runner", Request: protocol.JobRequest{Kind: protocol.Command, Command: "go build"},
	}
	snap.Sessions = []protocol.SessionSummary{summary}
	snap.SelectedSessionID = summary.SessionID
	snap.SelectedSession = &protocol.SessionDetail{SessionSummary: summary, Jobs: []protocol.JobRecord{failure, running}}
	snap.SelectedJob = &failure
	app.page = jobsPage
	tester := shellTester(app, snap, 1400, 950)
	requireText(t, tester, "构建工作区")
	requireText(t, tester, "变更 Diff (1)")
	requireText(t, tester, "测试失败")
	click(t, tester, "查看失败明细")
	requireText(t, tester, "退出码")
	requireText(t, tester, "完整日志")
	click(t, tester, "截图原图")
	requireText(t, tester, "本会话暂无截图")

	click(t, tester, "已完成")
	if filter := store.Snapshot().SessionFilter; filter.Status != protocol.Succeeded {
		t.Fatalf("quick status did not filter sessions: %+v", filter)
	}
	click(t, tester, "更多状态")
	if err := tester.ChooseMenuItem("已取消"); err != nil {
		t.Fatal(err)
	}
	if filter := store.Snapshot().SessionFilter; filter.Status != protocol.Cancelled {
		t.Fatalf("extra status did not filter sessions: %+v", filter)
	}
	click(t, tester, "全部")
	if filter := store.Snapshot().SessionFilter; filter.Status != "" {
		t.Fatalf("quick status did not clear the extra filter: %+v", filter)
	}
	click(t, tester, "搜索任务")
	tester.Type("构建设备")
	requireText(t, tester, "构建工作区，运行中")
	tester.Key(native.Cmd, native.KeyA)
	tester.Type("没有匹配的设备")
	requireText(t, tester, "没有符合搜索条件的会话")

	click(t, tester, "停止会话")
	if !app.confirmOpen || app.confirmBody != "将取消会话中仍在进行的调用。" || app.confirmAction == nil {
		t.Fatal("stop session did not open confirmation")
	}
}

func TestPluginPendingChanges(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	app.page = pluginsPage
	tester := shellTester(app, desktopFixture(), 1120, 820)
	requireText(t, tester, "npx · 可用")
	if tester.HasText("已修改") {
		t.Fatal("plugin change bar displayed before editing")
	}
	click(t, tester, "启用浏览器插件")
	if !app.integrations.toggles["playwright"] {
		t.Fatal("plugin switch did not stage a change")
	}
	requireText(t, tester, "已修改 1 项插件")
	requireText(t, tester, "应用并重载")
	click(t, tester, "还原")
	if len(app.integrations.toggles) != 0 || tester.HasText("已修改") {
		t.Fatal("reset did not clear the plugin change bar")
	}
}

func newUIStore(t *testing.T) (*state.AppStore, host.Paths) {
	t.Helper()
	dir := t.TempDir()
	paths, err := host.ConfigPaths(filepath.Join(dir, "banyan.json"))
	if err != nil {
		t.Fatal(err)
	}
	core := config.Defaults()
	core.WorkspaceRoot, core.DataDir = dir, filepath.Join(dir, "data")
	if err := paths.Save(core, host.DesktopConfig{SchemaVersion: 1}); err != nil {
		t.Fatal(err)
	}
	store := state.New(paths, nil)
	t.Cleanup(store.Close)
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return s.Ready && !s.Busy })
	return store, paths
}

func awaitSnapshot(t *testing.T, store *state.AppStore, check func(state.AppSnapshot) bool) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for !check(store.Snapshot()) {
		select {
		case <-store.Changes():
		case <-deadline.C:
			t.Fatalf("store did not publish the expected state: %+v", store.Snapshot().Notice)
		}
	}
}

func TestSettingsSaveDesktopPreferences(t *testing.T) {
	store, paths := newUIStore(t)
	before, err := os.ReadFile(paths.Core)
	if err != nil {
		t.Fatal(err)
	}
	login := make(chan bool, 1)
	app := New(store, nil, func(value bool) error { login <- value; return nil })
	app.page, app.settings = settingsPage, newSettingsForm(store.Snapshot())
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.colors)
		app.shell(c, store.Snapshot())
	}, 1040, 900)
	requireText(t, tester, "保存执行设置")
	click(t, tester, "高级执行设置")
	requireText(t, tester, "Codex 默认参数（每行一项）")
	click(t, tester, "切换登录后启动")
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return s.Prefs.StartOnLogin && !s.Busy })
	select {
	case enabled := <-login:
		if !enabled {
			t.Fatal("login callback received the wrong preference")
		}
	default:
		t.Fatal("login callback was not invoked")
	}
	prefs, err := paths.LoadDesktop()
	if err != nil || !prefs.StartOnLogin {
		t.Fatalf("desktop preference not saved: %v, %v", prefs, err)
	}
	after, err := os.ReadFile(paths.Core)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("desktop preference changed the core config: %v", err)
	}
}
