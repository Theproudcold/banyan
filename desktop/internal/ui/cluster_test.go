package ui

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	native "github.com/egoist/mygo/ui"
)

func TestWatchdogDialogAndTray(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	app.page = nodesPage
	snap := desktopFixture()
	snap.Watchdog = &protocol.WatchdogStatus{
		Enabled: true, ScanCount: 2,
		Alerts: []protocol.WatchdogAlert{{AlertID: "alert", NodeID: "runner", JobID: firstFixtureJob,
			Kind: protocol.WatchdogErrorLoop, SampleLine: "connection refused"}},
		ActiveJobs: []protocol.WatchdogJobHealth{{JobID: firstFixtureJob, NodeID: "runner", Status: protocol.Running}},
	}
	snap.UnackedAlerts = 1
	tester := shellTester(app, snap, 1360, 1000)
	click(t, tester, "告警（1）")
	for _, label := range []string{"自动扫描已开启", "已扫描 2 次", "活跃任务（1）", "错误反复出现", "connection refused", "立即扫描", "确认", "取消任务", "重试任务"} {
		requireText(t, tester, label)
	}
	click(t, tester, "重试任务")
	if !app.confirmOpen || app.confirmButton != "重试任务" {
		t.Fatal("restarting the task did not open a confirmation")
	}
	if label, icon, tone := trayStatus(snap); label != "1 条未确认告警" || icon != warningIcon || tone != caution {
		t.Fatalf("tray warning = %q %v %v", label, icon, tone)
	}
}

func TestRouterAndNodeTokensDialogs(t *testing.T) {
	t.Run("router", func(t *testing.T) {
		app := New(&state.AppStore{}, nil, nil)
		app.page = jobsPage
		snap := desktopFixture()
		snap.Router = &protocol.RouterStatus{Enabled: true, RuleCount: 2, ScheduleCount: 1,
			Stats: protocol.RouterStats{TotalTriggers: 4, DroppedFast: 2}}
		snap.Threads = []protocol.ThreadSubscription{
			{ThreadRef: "team/run", Status: protocol.ThreadActive}, {ThreadRef: "team/pause", Status: protocol.ThreadPaused},
		}
		snap.Triggers = []protocol.TriggerRecord{{TriggerID: "id", Event: protocol.TriggerEvent{Source: "custom", EventType: "test"},
			Decision: protocol.DecisionDroppedFast, Reason: "no rule"}}
		tester := shellTester(app, snap, 1400, 1050)
		click(t, tester, "路由与触发")
		for _, label := range []string{"路由器已启用", "team/run", "team/pause", "暂停", "恢复", "关闭线程", "custom · test", "已过滤", "no rule"} {
			requireText(t, tester, label)
		}
		click(t, tester, "发送测试触发")
		tester.Advance(200 * time.Millisecond)
		clickControl(t, tester, native.RoleButton, "发送测试触发")
		requireText(t, tester, "请填写来源与事件")
	})

	t.Run("tokens", func(t *testing.T) {
		app := New(&state.AppStore{}, nil, nil)
		app.page = nodesPage
		snap := desktopFixture()
		snap.HubURL = "https://banyan.local:7788"
		snap.Tokens = []hub.TokenInfo{{NodeID: "static-runner", Source: "config"}, {NodeID: "runner", Source: "store"}}
		snap.IssuedToken = &hub.IssuedToken{NodeID: "runner", Token: "one-time"}
		tester := shellTester(app, snap, 1400, 1000)
		click(t, tester, "集群管理")
		if err := tester.ChooseMenuItem("节点令牌"); err != nil {
			t.Fatal(err)
		}
		tester.Frame()
		for _, label := range []string{"节点 ID", "静态配置", "动态签发", "复制 Token", "复制初始化命令", "吊销"} {
			requireText(t, tester, label)
		}
		click(t, tester, "吊销")
		if !app.confirmOpen || !strings.Contains(app.confirmBody, "设备将断开连接") {
			t.Fatal("revocation did not confirm the immediate disconnection")
		}
	})
}

func TestWorkflowDetailStageJumpAndStop(t *testing.T) {
	store, _ := newUIStore(t)
	app := New(store, nil, nil)
	app.page = jobsPage
	snap := desktopFixture()
	snap.TaskViewMode = state.TaskViewWorkflows
	flow := protocol.WorkflowRecord{
		WorkflowID: "wf", Mode: protocol.WorkflowFanout, Status: protocol.Running, RepoPath: "/workspace/project",
		Stages: []protocol.WorkflowStageResult{{Index: 0, Name: "检查代码", Agent: "codex", Model: "model", NodeID: "runner",
			Status: protocol.Succeeded, JobID: firstFixtureJob, DurationMS: 2000, Summary: "检查完成", ChangedFiles: []string{"one.go"}}},
		FileOverlaps: []protocol.FileOverlap{{Path: "overlap.go", Stages: []string{"检查代码", "修改代码"}}},
	}
	snap.Workflows = []state.WorkflowSummary{{WorkflowID: flow.WorkflowID, Status: flow.Status, Mode: flow.Mode,
		RepoPath: flow.RepoPath, StageCount: 1, ConflictCount: 1}}
	snap.SelectedWorkflowID, snap.SelectedWorkflow = flow.WorkflowID, &flow
	tester := shellTester(app, snap, 1440, 1000)
	for _, label := range []string{"工作流", "并行对比", "/workspace/project", "1 个阶段 · 1 个冲突文件",
		"检查代码", "检查完成", "one.go", "冲突文件（1）", "overlap.go", "查看调用"} {
		requireText(t, tester, label)
	}
	click(t, tester, "停止工作流")
	if !app.confirmOpen || app.confirmButton != "停止工作流" {
		t.Fatal("stopping a workflow did not require confirmation")
	}
	app.confirmOpen = false
	click(t, tester, "查看调用")
	if selected := store.Snapshot(); selected.TaskViewMode != state.TaskViewJobs || selected.SelectedJobID != firstFixtureJob {
		t.Fatalf("stage jump did not select its job: %+v", selected)
	}
}

func TestWorkflowFormSubmission(t *testing.T) {
	received := make(chan protocol.WorkflowRequest, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(hub.Status{Nodes: []protocol.NodeInfo{{NodeID: "runner", Online: true}}})
	})
	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "[]") })
	mux.HandleFunc("GET /api/workflows", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "[]") })
	mux.HandleFunc("GET /api/workflows/wf", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"workflow_id":"wf","status":"dispatched","mode":"relay"}`)
	})
	mux.HandleFunc("POST /api/workflows", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.WorkflowRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode workflow: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		received <- req
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, `{"workflow_id":"wf","status":"dispatched","mode":"relay"}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	store, _ := newUIStore(t)
	store.Connect(state.ConnectionInput{Mode: host.Control, Address: server.URL, Token: "test"})
	awaitSnapshot(t, store, func(snap state.AppSnapshot) bool { return snap.Connection == state.Connected })
	app := New(store, nil, nil)
	app.openTask(store.Snapshot(), "")
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.tasks.acceptSubmission(store.Snapshot())
		app.newTaskDialog(c, store.Snapshot())
	}, 1150, 1050)
	click(t, tester, "工作流")
	requireText(t, tester, "顺序接力")
	requireText(t, tester, "并行对比")
	requireText(t, tester, "传递摘要")
	click(t, tester, "提交任务")
	requireText(t, tester, "请填写主机上的仓库路径")
	form := &app.tasks.form.workflow
	form.repo, form.notes, form.overlay, form.pass = "/repo", "验证改动", true, false
	form.stages = []workflowStageForm{
		{id: 1, name: "检查", agent: "codex", model: "one", node: "runner"},
		{id: 2, name: "复核", agent: "claude", notes: "仅复核测试"},
	}
	tester.Frame()
	click(t, tester, "提交任务")
	select {
	case req := <-received:
		if req.Mode != protocol.WorkflowRelay || req.RepoPath != "/repo" || req.Prompt != "验证改动" ||
			!req.IncludeOverlay || req.PassSummary == nil || *req.PassSummary || req.StopOnFailure == nil || !*req.StopOnFailure ||
			len(req.Stages) != 2 || req.Stages[0].Selector.TargetNode != "runner" || req.Stages[0].Model != "one" ||
			req.Stages[1].Agent != "claude" || req.Stages[1].Prompt != "仅复核测试" {
			t.Fatalf("invalid workflow request: %+v", req)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("workflow was not submitted")
	}
	awaitSnapshot(t, store, func(snap state.AppSnapshot) bool {
		return snap.TaskViewMode == state.TaskViewWorkflows && snap.SelectedWorkflowID == "wf" && !snap.Submitting
	})
	tester.Frame()
	if app.tasks.form.open {
		t.Fatal("successful workflow submission did not close the form")
	}
}

func TestClusterFormValidationAndTokenCommand(t *testing.T) {
	form := newWorkflowForm()
	form.repo = "/repo"
	form.stages[0] = workflowStageForm{id: 1, agent: "codex", node: "invalid"}
	if _, err := form.request(nil); err == nil || !strings.Contains(err.Error(), "说明") {
		t.Fatalf("missing notes validation = %v", err)
	}
	form.notes = "任务"
	if _, err := form.request(nil); err == nil || !strings.Contains(err.Error(), "离线") {
		t.Fatalf("offline device validation = %v", err)
	}
	for _, bad := range []string{"", "test/runner", "runner\n", strings.Repeat("界", 129)} {
		if _, err := validateTokenNode(bad); err == nil {
			t.Fatalf("invalid node ID accepted: %q", bad)
		}
	}
	if id, err := validateTokenNode("  runner 台  "); err != nil || id != "runner 台" {
		t.Fatalf("valid node ID rejected: %q %v", id, err)
	}
	command := tokenInitCommand("https://banyan.local", hub.IssuedToken{NodeID: "runner's node", Token: "token"})
	for _, part := range []string{"banyan init --preset linux-server", "--hub-url 'https://banyan.local'",
		"--node-id 'runner'\"'\"'s node'", "--token 'token'", "--tls-ca \"${BANYAN_TLS_CA:-}\""} {
		if !strings.Contains(command, part) {
			t.Fatalf("initialization command is missing %q: %s", part, command)
		}
	}
}

func TestLiveLogFollowsEndAndUsesTerminalLog(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	job := protocol.JobRecord{JobResult: protocol.JobResult{JobID: firstFixtureJob, Status: protocol.Running}}
	snap := state.AppSnapshot{ClusterFeatures: state.ClusterFeatures{LiveLog: state.LiveJobLog{
		Connected: true, Text: strings.Repeat("输出\n", 100),
	}}}
	tester := native.NewTester(func(c *native.Context) { app.jobLog(c, snap, job) }, 800, 620)
	tester.Frame()
	requireText(t, tester, "实时日志")
	if editor := app.tasks.logEditor.editor; editor == nil || editor.ScrollY() <= 0 {
		t.Fatal("live log did not scroll to the most recent output")
	}
	job.Status, job.ArtifactID = protocol.Succeeded, "final"
	snap.Log = state.TextArtifact{ID: "final", Text: "完整日志内容", Offset: 1, Total: 1, Limit: 80}
	tester.Frame()
	requireText(t, tester, "日志输出")
	requireText(t, tester, "复制当前页")
}

func TestDevicesHomeMovesDangerOpsAndShowsDrainBanner(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := desktopFixture()
	snap.HubPin = strings.Repeat("a", 32)
	tester := shellTester(app, snap, 1280, 820)
	if tester.HasText("全局紧急停止") || tester.HasText("主机指纹") {
		t.Fatal("danger ops or hub pin should not clutter device home")
	}
	click(t, tester, "集群管理")
	menu := tester.Menu()
	if len(menu) < 4 || menu[2] != "进入全局维护" || menu[3] != "全局紧急停止" {
		t.Fatalf("cluster menu missing global maintenance items: %v", menu)
	}
	if err := tester.ChooseMenuItem("全局紧急停止"); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	if !app.confirmOpen || app.confirmButton != "停止并取消" {
		t.Fatal("global emergency stop did not require confirmation")
	}
	app.confirmOpen = false
	snap.GlobalDrain = true
	tester = shellTester(app, snap, 1280, 820)
	requireText(t, tester, "集群处于维护模式，已停止派发新任务")
	requireText(t, tester, "退出全局维护")
}

func TestNewTaskDialogFitsShortViewport(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := desktopFixture()
	app.tasks.form = newTaskForm()
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.newTaskDialog(c, snap)
	}, 1080, 680)
	submit, ok := tester.AccessByRole(native.RoleButton, "提交任务")
	if !ok || submit.Bounds.H <= 0 || submit.Bounds.Y+submit.Bounds.H > 680 {
		t.Fatalf("submit button overflows short viewport: %+v", submit)
	}
}

func TestPairDialogInviteHidesCodeCountdown(t *testing.T) {
	app := New(&state.AppStore{}, nil, nil)
	snap := desktopFixture()
	snap.HubPin = strings.Repeat("b", 32)
	snap.Pair = hub.PairCode{Scope: hub.PairScopeWorker, Code: "217483", ExpiresAt: time.Now().Add(time.Minute)}
	app.pairOpen, app.pairTab = true, 2
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.pairDialog(c, snap)
	}, 960, 760)
	if tester.HasText("剩余 ") {
		t.Fatal("invite tab should not show the 6-digit pairing code countdown")
	}
	requireText(t, tester, "主机指纹")
	requireText(t, tester, "生成一次性邀请")
}

func TestShouldShowWindowOnStartAndRBACGating(t *testing.T) {
	prefs := host.DesktopConfig{Onboarded: true, StartOnLogin: true, StartMinimized: true}
	if shouldShowWindowOnStart(true, true, prefs, false) {
		t.Fatal("--login with StartMinimized should remain hidden in tray")
	}
	if !shouldShowWindowOnStart(true, false, prefs, false) {
		t.Fatal("manual launch with StartOnLogin+StartMinimized should show window")
	}
	prefsNoLogin := host.DesktopConfig{Onboarded: true, StartOnLogin: false, StartMinimized: true}
	if shouldShowWindowOnStart(true, false, prefsNoLogin, false) {
		t.Fatal("StartMinimized without StartOnLogin should stay hidden")
	}
	if !shouldShowWindowOnStart(false, true, prefs, false) {
		t.Fatal("missing tray must show window")
	}

	app := New(&state.AppStore{}, nil, nil)
	app.page = jobsPage
	snap := desktopFixture()
	snap.Access = hub.Access{Scope: "viewer"}
	tester := shellTester(app, snap, 1360, 960)
	if tester.HasText("路由与触发") || tester.HasText("新建任务") {
		t.Fatal("viewer should not see router or new task buttons")
	}

	app2 := New(&state.AppStore{}, nil, nil)
	app2.page = jobsPage
	opSnap := desktopFixture()
	opSnap.Access = hub.Access{Scope: "operator", Target: "runner"}
	opTester := shellTester(app2, opSnap, 1360, 960)
	if opTester.HasText("路由与触发") || !opTester.HasText("新建任务") {
		t.Fatal("operator should see new task button but not router button")
	}
	app2.openTask(opSnap, "")
	if app2.tasks.form.kind != protocol.Command {
		t.Fatalf("operator task form defaulted to %q, want command", app2.tasks.form.kind)
	}

	app3 := New(&state.AppStore{}, nil, nil)
	entry := state.MCPState{MCPClientStatus: host.MCPClientStatus{
		Path: "cursor.json", Configured: true, Matches: false, MismatchReason: "路径已变更",
	}}
	path := integrationPath{value: "cursor.json"}
	tool := mcpIntegration{client: host.Cursor, label: "Cursor", extension: "json"}
	intTester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app3.nativeTheme(false))
		app3.mcpDetails(c, tool, entry, &path, "cursor.json", false)
	}, 720, 480)
	requireText(t, intTester, "移除接入")
	if intTester.HasText("重新写入") {
		t.Fatal("mismatched MCP entry should not show 重新写入")
	}
}
