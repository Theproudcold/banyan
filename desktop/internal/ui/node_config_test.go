package ui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	native "github.com/egoist/mygo/ui"
)

func TestRemoteNodeConfigEntryPermissions(t *testing.T) {
	for _, tt := range []struct {
		name       string
		connection state.Connection
		online     bool
		busy       bool
		workerOnly bool
	}{
		{name: "offline", connection: state.Connected},
		{name: "disconnected", connection: state.Disconnected, online: true},
		{name: "busy", connection: state.Connected, online: true, busy: true},
		{name: "worker only", connection: state.Connected, online: true, workerOnly: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			snap := desktopFixture()
			snap.Connection, snap.Nodes[0].Online = tt.connection, tt.online
			snap.Busy, snap.WorkerOnly = tt.busy, tt.workerOnly
			app := New(nil, nil, nil)
			tester := native.NewTester(func(c *native.Context) {
				c.SetTheme(app.nativeTheme(false))
				app.shell(c, snap)
			}, 1100, 900)
			if !tt.workerOnly {
				click(t, tester, "构建设备")
			}
			button, visible := tester.AccessByRole(native.RoleButton, "管理能力")
			if tt.workerOnly && visible || !tt.workerOnly && (!visible || !button.Disabled) {
				t.Fatalf("unexpected capability management entry: visible=%v, control=%+v", visible, button)
			}
		})
	}
}

func TestRemoteNodeConfigDialog(t *testing.T) {
	const nodeID = "remote-1"
	initial := protocol.NodeConfigSnapshot{
		NodeID: nodeID, NodeName: "构建设备", WorkspaceRoot: "E:/work", CodexBin: "codex",
		Plugins:       []protocol.NodePluginSetting{{Name: "demo", Label: "构建插件", Tools: []string{"npx"}, Enabled: true}},
		Tools:         []protocol.NodeToolStatus{{Name: "npx", Status: "ready"}},
		Agents:        map[string]protocol.NodeAgentSetting{"custom": {Bin: "custom-cli", Args: []string{"--keep"}}},
		AgentStatuses: []protocol.AgentStatus{{Name: "claude", Status: protocol.AgentReady, AuthStatus: protocol.AuthAuthenticated}},
	}
	var latest atomic.Pointer[protocol.NodeConfigSnapshot]
	latest.Store(&initial)
	var loads, probes, saves atomic.Int32
	requests := make(chan protocol.UpdateNodeConfigRequest, 2)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(hub.Status{Nodes: []protocol.NodeInfo{{
			NodeID: nodeID, Name: latest.Load().NodeName, Online: true, Metrics: protocol.NodeMetrics{ActiveJobs: 1},
		}}})
	})
	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("[]")) })
	mux.HandleFunc("GET /api/nodes/"+nodeID+"/config", func(w http.ResponseWriter, r *http.Request) {
		response := *latest.Load()
		switch r.URL.Query().Get("tools") {
		case "0":
			loads.Add(1)
			response.Tools = nil
		case "1":
			probes.Add(1)
		default:
			t.Errorf("expected tool detection, got %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(response)
	})
	mux.HandleFunc("PUT /api/nodes/"+nodeID+"/config", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.UpdateNodeConfigRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode update: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests <- req
		if saves.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "写入失败"})
			return
		}
		next := initial
		next.NodeName = *req.NodeName
		next.MaxConcurrentJobs = *req.MaxConcurrentJobs
		next.Agents = req.Agents
		next.Plugins = []protocol.NodePluginSetting{{Name: "demo", Label: "构建插件", Tools: []string{"npx"}}}
		next.Tools = nil
		latest.Store(&next)
		_ = json.NewEncoder(w).Encode(protocol.UpdateNodeConfigResponse{
			NodeID: nodeID, Changed: true, Config: &next, Node: &protocol.NodeInfo{NodeID: nodeID, Name: next.NodeName},
		})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	store, _ := newUIStore(t)
	store.Connect(state.ConnectionInput{Mode: host.Control, Address: server.URL, Token: "test-token"})
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return s.Connection == state.Connected && len(s.Nodes) == 1 })
	app := New(store, nil, nil)
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.shell(c, store.Snapshot())
		app.confirmDialog(c)
	}, 1100, 900)
	click(t, tester, "构建设备")
	click(t, tester, "管理能力")
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return s.NodeConfig.Revision == 1 && !s.NodeConfig.Probing })
	tester.Frame()
	for _, label := range []string{"构建设备", nodeID, "副机", "构建插件", "npx · 可用", "运行环境详情", "仅本次运行"} {
		requireText(t, tester, label)
	}
	if button, ok := tester.AccessByRole(native.RoleButton, "保存并生效"); !ok || !button.Disabled {
		t.Fatal("save should be disabled for an unchanged form")
	}
	click(t, tester, "启用构建插件")
	click(t, tester, "重新检测")
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return s.NodeConfig.Revision == 2 && !s.NodeConfig.Probing })
	tester.Frame()
	if enabled, edited := app.nodeConfig.plugins["demo"]; !edited || enabled || loads.Load() != 2 || probes.Load() != 2 {
		t.Fatal("probing lost the plugin edit")
	}
	click(t, tester, "Agent")
	requireText(t, tester, "已检测到凭据")
	clickControl(t, tester, native.RolePopUpButton, "配置 Agent")
	requireText(t, tester, "custom")
	click(t, tester, "claude")
	clickControl(t, tester, native.RolePopUpButton, "启用方式")
	click(t, tester, "强制启用")
	clickControl(t, tester, native.RoleTextField, "可执行文件（留空使用默认）")
	tester.Type("claude-custom")
	clickControl(t, tester, native.RoleTextField, "默认参数（每行一项）")
	tester.Type("--demo")
	click(t, tester, "执行设置")
	replace := func(label, value string) {
		t.Helper()
		clickControl(t, tester, native.RoleTextField, label)
		tester.Key(native.Cmd, native.KeyA)
		tester.Type(value)
	}
	replace("设备名称", "新的构建设备")
	replace("最大并发任务数（0 表示不限）", "4")
	replace("CPU 保护上限 %", "101")
	click(t, tester, "保存并生效")
	requireText(t, tester, "CPU 保护上限须在 0 到 100 之间")
	replace("CPU 保护上限 %", "72")
	click(t, tester, "保存并生效")
	requireText(t, tester, "设备有任务正在执行。关闭的插件进程会立即停止。")
	if saves.Load() != 0 {
		t.Fatal("save started before confirmation")
	}
	click(t, tester, "确认保存")
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return s.NodeConfig.Error != "" })
	tester.Frame()
	requireText(t, tester, "写入失败")
	if !app.nodeConfig.dirty() || app.nodeConfig.execution.name != "新的构建设备" || app.nodeConfig.agents["claude"].bin != "claude-custom" {
		t.Fatalf("save error lost draft edits: %+v", app.nodeConfig)
	}
	click(t, tester, "保存并生效")
	click(t, tester, "确认保存")
	awaitSnapshot(t, store, func(s state.AppSnapshot) bool { return s.NodeConfig.Revision == 3 })
	for range 2 {
		select {
		case req := <-requests:
			claude, custom := req.Agents["claude"], req.Agents["custom"]
			if req.NodeName == nil || *req.NodeName != "新的构建设备" || *req.MaxConcurrentJobs != 4 ||
				*req.WorkstationMaxCPU != 72 || !slices.Equal(claude.Args, []string{"--demo"}) || claude.Bin != "claude-custom" ||
				claude.Enabled == nil || !*claude.Enabled || custom.Bin != "custom-cli" || !req.ReplaceAgents ||
				len(req.Plugins) != 1 || req.Plugins["demo"] {
				t.Fatalf("unexpected update: %+v, Agents %+v", req, req.Agents)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("save request did not arrive")
		}
	}
	tester.Frame()
	requireText(t, tester, "新的构建设备")
	if app.nodeConfig.dirty() {
		t.Fatal("successful save should clear the draft")
	}
	click(t, tester, "关闭")
	if app.nodeConfigOpen || store.Snapshot().NodeConfig.NodeID != "" {
		t.Fatal("closing the dialog should clear remote config")
	}
}
