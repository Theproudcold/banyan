package ui

import (
	"strings"
	"testing"

	"banyan/desktop/internal/state"
	"banyan/internal/protocol"
	native "github.com/egoist/mygo/ui"
)

func TestDeviceActivityAndReturn(t *testing.T) {
	store, _ := newUIStore(t)
	app := New(store, nil, nil)
	snap := desktopFixture()
	snap.TaskViewMode = state.TaskViewSessions
	snap.Nodes[0].Paused = true
	snap.Nodes[0].Devices = &protocol.DeviceCapabilities{DockerReady: true}
	snap.Watchdog = &protocol.WatchdogStatus{ActiveJobs: []protocol.WatchdogJobHealth{
		{NodeID: "runner", JobID: secondFixtureJob, Kind: protocol.Command, Status: protocol.Running, Title: "构建客户端"},
	}}
	if d := deviceEntries(snap)[1]; !d.matches("DOCKER") || d.states(false) != [5]bool{true, true, false, true, false} {
		t.Fatalf("paused build: %+v", d)
	}
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		current := store.Snapshot()
		if current.TaskViewMode == state.TaskViewJobs {
			snap.TaskViewMode = current.TaskViewMode
			snap.SelectedJobID = current.SelectedJobID
			snap.SelectedJob = &protocol.JobRecord{NodeID: "runner", JobResult: protocol.JobResult{JobID: secondFixtureJob, Status: protocol.Running}}
		}
		app.shell(c, snap)
	}, 1200, 850)
	clickControl(t, tester, native.RoleRadio, "运行中 1")
	clickControl(t, tester, native.RoleRadio, "列表")
	tester.Frame()
	if tester.HasText("本地工作站") {
		t.Fatal("idle worker should be filtered out")
	}
	click(t, tester, "构建客户端")
	tester.Frame()
	got := store.Snapshot()
	if app.page != jobsPage || app.tasks.tab != logTab || got.JobFilter.NodeID != "runner" || got.SelectedJobID != secondFixtureJob || got.TaskViewMode != state.TaskViewJobs {
		t.Fatalf("log shortcut: %s, tab %d, filter %+v, job %s", app.page, app.tasks.tab, got.JobFilter, got.SelectedJobID)
	}
	click(t, tester, "返回设备")
	tester.Frame()
	requireText(t, tester, "构建客户端")
	if app.devices.filter != 1 || app.devices.layout != 1 {
		t.Fatal("return lost the device view")
	}
}

func TestTaskAvailabilityAndPauseScope(t *testing.T) {
	snap := desktopFixture()
	snap.Nodes[0].Agents = []protocol.AgentStatus{{Name: "codex", Status: protocol.AgentReady}}
	snap.Nodes[1].Paused = true
	form := newTaskForm()
	if _, ready := taskAvailability(snap, &form); !ready {
		t.Fatal("ready Agent excluded")
	}
	snap.Nodes[0].Metrics.ActiveJobs = 1
	snap.Nodes[0].MaxConcurrentJobs = 1
	if _, ready := taskAvailability(snap, &form); ready {
		t.Fatal("full worker accepted")
	}
	if got := deviceChoices(snap, "自动选择设备", "", true); len(got) != 1 {
		t.Fatalf("ineligible targets: %+v", got)
	}
	snap.Watchdog = &protocol.WatchdogStatus{ActiveJobs: []protocol.WatchdogJobHealth{
		{Title: "测试窗口", NodeID: "runner", CancelOnPause: true}, {Title: "继续编译", NodeID: "runner"}, {Title: "其他设备", NodeID: "local", CancelOnPause: true},
	}}
	if got := pauseImpact(snap, "runner", "构建设备"); !strings.Contains(got, "测试窗口") || strings.Contains(got, "继续编译") || strings.Contains(got, "其他设备") {
		t.Fatalf("pause scope: %s", got)
	}
}

func TestCommandDraftFromFailure(t *testing.T) {
	job := protocol.JobRecord{JobResult: protocol.JobResult{Status: protocol.Failed}, NodeID: "runner",
		Request: protocol.JobRequest{Kind: protocol.Command, Command: "go", Args: []string{"test", "./..."}, Dir: "src"}}
	draft, ok := retryCommand(job)
	if !ok || !draft.open || draft.command != "go" || draft.args != "test\n./..." || draft.dir != "src" || draft.target != "runner" || draft.submitted != 0 {
		t.Fatalf("retry draft: %+v", draft)
	}
	job.Request.Stdin = "text"
	if _, ok := retryCommand(job); ok {
		t.Fatal("must not drop stdin on retry")
	}
}
