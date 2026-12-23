package ui

import (
	"strings"
	"testing"

	"banyan/desktop/internal/state"
	"banyan/internal/protocol"
	"banyan/internal/sshhost"
	native "github.com/egoist/mygo/ui"
)

func duplicateDeviceFixture() state.AppSnapshot {
	snap := desktopFixture()
	worker := state.Node{ID: "DESKTOP-TEST", Name: "DESKTOP-TEST", RemoteAddr: "10.20.30.69",
		OS: "windows", Arch: "amd64", Role: protocol.Workstation, Online: true, Plugins: []string{"legacy-plugin"}}
	worker.Network.Path = "lan"
	runner := worker
	runner.ID, runner.Role, runner.Plugins = "sub-win", protocol.Runner, []string{"ego-lite"}
	snap.Nodes = []state.Node{worker, snap.Nodes[1], runner}
	return snap
}

func TestDuplicateDeviceDisplayAndDispatch(t *testing.T) {
	snap := duplicateDeviceFixture()
	for range 2 {
		entries := deviceEntries(snap)
		if len(entries) != 2 || !entries[0].local || entries[1].node.ID != "sub-win" {
			t.Fatalf("unexpected devices: %+v", entries)
		}
		if !entries[1].matches("legacy-plugin") || !entries[1].matches("EGO-LITE") {
			t.Fatal("search must include both registrations")
		}
		if got := deviceChoices(snap, "自动", "", true); len(got) != 3 || got[1].value != "sub-win" {
			t.Fatalf("dispatch targets: %+v", got)
		}
		snap.Nodes[0], snap.Nodes[2] = snap.Nodes[2], snap.Nodes[0]
	}
	store, _ := newUIStore(t)
	app := New(store, nil, nil)
	tester := shellTester(app, snap, 1200, 850)
	requireText(t, tester, "2 / 2 台在线")
	clickControl(t, tester, native.RoleRadio, "列表")
	tester.Frame()
	requireText(t, tester, "2 / 2 台在线")
	if got := deviceChoices(snap, "全部", "", false); len(got) != 4 {
		t.Fatalf("history lost an ID: %+v", got)
	}
	id := snap.Nodes[0].ID
	if got := deviceChoices(snap, "自动", id, true); len(got) != 3 || got[1].value != id {
		t.Fatalf("explicit target changed: %+v", got)
	}
	form := newTaskForm()
	form.kind = protocol.Command
	if msg, ok := taskAvailability(snap, &form); !ok || !strings.HasPrefix(msg, "2 台设备") {
		t.Fatal(msg)
	}
	snap.Access.Scope, snap.Access.Target = "operator", id
	if got := deviceChoices(snap, "自动", "", true); len(got) != 2 || got[1].value != id {
		t.Fatalf("operator choices: %+v", got)
	}
	snap.Nodes[2].Online = false
	if status, _, _ := trayStatus(snap); status == "有设备离线" {
		t.Fatal("stale registration caused offline warning")
	}
	if entries := deviceEntries(snap); len(entries) != 2 || entries[1].node.ID != id {
		t.Fatal("online registration should replace offline runner")
	}
}

func TestDuplicateDeviceJobsKeepOwner(t *testing.T) {
	snap := duplicateDeviceFixture()
	id := snap.Nodes[0].ID
	snap.Nodes[0].Metrics.ActiveJobs = 1
	snap.Nodes[2].Metrics.ActiveJobs = 2
	snap.Watchdog = &protocol.WatchdogStatus{ActiveJobs: []protocol.WatchdogJobHealth{
		{NodeID: id, JobID: secondFixtureJob, Title: "副机编译", Status: protocol.Running},
	}}
	if online, running := deviceTotals(deviceEntries(snap)); online != 2 || running != 3 {
		t.Fatalf("online %d, running %d", online, running)
	}
	snap.Nodes[2].Metrics.ActiveJobs = 0
	store, _ := newUIStore(t)
	app := New(store, nil, nil)
	tester := shellTester(app, snap, 1200, 850)
	click(t, tester, "副机编译")
	if got := store.Snapshot(); got.JobFilter.NodeID != id || got.SelectedJobID != secondFixtureJob {
		t.Fatalf("log opened on wrong registration: %+v, %s", got.JobFilter, got.SelectedJobID)
	}
}

func TestDeviceGroupingUsesVerifiedIdentity(t *testing.T) {
	snap := duplicateDeviceFixture()
	a, b := &snap.Nodes[0], &snap.Nodes[2]
	a.DeviceFingerprint = strings.Repeat("a", 64)
	if len(deviceGroups(snap)) != 3 {
		t.Fatal("legacy registration merged with verified device")
	}
	b.DeviceFingerprint = strings.Repeat("b", 64)
	if len(deviceGroups(snap)) != 3 {
		t.Fatal("different keys merged by LAN address")
	}
	b.DeviceFingerprint, b.Name, b.RemoteAddr = a.DeviceFingerprint, "changed", "10.0.0.2"
	if len(deviceGroups(snap)) != 2 {
		t.Fatal("same device split after IP/name change")
	}
	b.HardwareChanged = true
	if len(deviceGroups(snap)) != 3 {
		t.Fatal("hardware warning hidden by device grouping")
	}
}

func TestDeviceGroupFollowsHubPrimaryAndRetainsAlias(t *testing.T) {
	snap := duplicateDeviceFixture()
	a, b := &snap.Nodes[0], &snap.Nodes[2]
	a.Group = state.RegistrationGroup{PrimaryID: a.ID, Revision: "v1", Confirmed: true}
	b.Group.PrimaryID = a.ID
	a.DeviceFingerprint, b.DeviceFingerprint = strings.Repeat("a", 64), strings.Repeat("b", 64)
	a.Metrics.ActiveJobs = 1
	b.Metrics.ActiveJobs = 2
	entries := deviceEntries(snap)
	if len(entries) != 2 || entries[1].node.ID != a.ID || entries[1].running != 3 {
		t.Fatal("lost Hub grouping or active jobs")
	}
	if got := deviceChoices(snap, "自动", b.ID, true); len(got) != 3 || got[1].value != b.ID {
		t.Fatal("explicit alias selection lost")
	}
	if got := deviceChoices(snap, "全部", "", false); len(got) != 4 {
		t.Fatal("history missing registration")
	}
	store, _ := newUIStore(t)
	app := New(store, nil, nil)
	app.devices.inspected(b.ID)
	tester := shellTester(app, snap, 1200, 850)
	requireText(t, tester, "撤销手动合并")
}

func TestDeviceGroupingNeedsMatchingLANIdentity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*state.Node)
	}{
		{"other IP", func(n *state.Node) { n.RemoteAddr = "10.20.30.70" }},
		{"other host", func(n *state.Node) { n.Name = "other" }},
		{"other OS", func(n *state.Node) { n.OS = "linux" }},
		{"other arch", func(n *state.Node) { n.Arch = "arm64" }},
		{"missing name", func(n *state.Node) { n.Name = "" }},
		{"bridge", func(n *state.Node) { n.Network.Path = "bridge" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := duplicateDeviceFixture()
			tc.change(&snap.Nodes[2])
			if len(deviceEntries(snap)) != 3 {
				t.Fatal("distinct registrations collapsed")
			}
		})
	}
	snap := duplicateDeviceFixture()
	snap.Nodes[2].Name, snap.Nodes[2].RemoteAddr = " desktop-test ", "::ffff:10.20.30.69"
	if len(deviceEntries(snap)) != 2 {
		t.Fatal("equivalent names and IPv4 addresses should match")
	}
	snap.SSHHosts = []sshhost.HostView{{}}
	snap.SSHHosts[0].Config.ID = "sub-win"
	if len(deviceEntries(snap)) != 3 {
		t.Fatal("managed SSH host must keep separate controls")
	}
	for _, addr := range []string{"", "127.0.0.1", "203.0.113.8"} {
		snap.SSHHosts = nil
		snap.Nodes[0].RemoteAddr, snap.Nodes[2].RemoteAddr = addr, addr
		if len(deviceEntries(snap)) != 3 {
			t.Fatalf("unsafe address %q merged", addr)
		}
	}
}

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
