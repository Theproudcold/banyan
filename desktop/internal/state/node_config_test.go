package state

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"banyan/desktop/internal/client"
	"banyan/desktop/internal/host"
	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
)

func TestNodeConfigAvailableWhileToolsAreBlocked(t *testing.T) {
	started, canceled := make(chan struct{}), make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/nodes/worker/config", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("tools") == "1" {
			close(started)
			<-r.Context().Done()
			close(canceled)
			return
		}
		_ = json.NewEncoder(w).Encode(protocol.NodeConfigSnapshot{NodeID: "worker", NodeName: "原名称", Writable: true})
	})
	mux.HandleFunc("PUT /api/nodes/worker/config", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.UpdateNodeConfigResponse{NodeID: "worker", Config: &protocol.NodeConfigSnapshot{NodeID: "worker", NodeName: "已保存", Writable: true}})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	api, err := client.New(server.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	s := &AppStore{ctx: ctx, cancel: cancel, api: api, changes: make(chan struct{}, 1), wake: make(chan struct{}, 1)}
	defer s.Close()
	s.LoadNodeConfig("worker", true)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("tool probe did not start")
	}
	// The server cannot return a tool result until the client cancels it.
	loaded := s.Snapshot().NodeConfig
	if loaded.Loading || !loaded.Probing || loaded.Snapshot == nil || loaded.Snapshot.NodeName != "原名称" {
		t.Fatalf("tool detection blocked configuration: %+v", loaded)
	}
	s.SaveNodeConfig("worker", protocol.UpdateNodeConfigRequest{NodeName: new("已保存")})
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("saving failed to supersede the tool probe")
	}
	saved := waitSnapshot(t, s, func(s AppSnapshot) bool { return s.NodeConfig.Revision > loaded.Revision }).NodeConfig
	if saved.Snapshot.NodeName != "已保存" || saved.Error != "" || saved.Probing || saved.ProbeError != "" {
		t.Fatalf("save lost to probe: %+v", saved)
	}
}

func TestNodeConfigRejectsStaleTools(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := protocol.NodeConfigSnapshot{NodeID: "worker", ConfigRevision: 1, NodeName: "当前配置"}
		if r.URL.Query().Get("tools") == "1" {
			reply.ConfigRevision = 2
			reply.NodeName = "已更新配置"
			reply.Tools = []protocol.NodeToolStatus{{Name: "docker", Status: "ready"}}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer server.Close()
	api, err := client.New(server.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	s := &AppStore{ctx: ctx, cancel: cancel, api: api, changes: make(chan struct{}, 1), wake: make(chan struct{}, 1)}
	defer s.Close()
	s.LoadNodeConfig("worker", true)
	final := waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.NodeConfig.Loading && !s.NodeConfig.Probing }).NodeConfig
	if final.Error != "" || final.ProbeError == "" || final.Snapshot == nil || final.Snapshot.NodeName != "当前配置" || len(final.Snapshot.Tools) != 0 || final.Revision != 1 {
		t.Fatalf("probe replaced editable configuration or mixed revisions: %+v", final)
	}
}

func TestRemoteNodeConfigState(t *testing.T) {
	slow, canceled := make(chan struct{}), make(chan struct{})
	const nodeID = "worker"
	snapshot := protocol.NodeConfigSnapshot{
		NodeID: nodeID, NodeName: "原副机", Writable: true, CodexArgs: []string{"--original"},
		Agents:        map[string]protocol.NodeAgentSetting{"claude": {Enabled: new(true), Args: []string{"--test"}}},
		Plugins:       []protocol.NodePluginSetting{{Name: "demo", Tools: []string{"npx"}, Capabilities: []string{"demo"}}},
		Tools:         []protocol.NodeToolStatus{{Name: "npx", Status: "ready"}},
		AgentStatuses: []protocol.AgentStatus{{Name: "claude", Models: []string{"test-model"}}},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/nodes/{id}/config", func(w http.ResponseWriter, r *http.Request) {
		switch r.PathValue("id") {
		case "slow":
			close(slow)
			<-r.Context().Done()
			close(canceled)
		case nodeID:
			response := snapshot
			switch r.URL.Query().Get("tools") {
			case "0":
				response.Tools = nil
			case "1":
			default:
				t.Errorf("unexpected query: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(response)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "副机离线"})
		}
	})
	mux.HandleFunc("PUT /api/nodes/{id}/config", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.UpdateNodeConfigRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode update: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.NodeName == nil {
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "配置文件不可写"})
			return
		}
		next := snapshot
		next.NodeName, next.Tools = *req.NodeName, nil
		_ = json.NewEncoder(w).Encode(protocol.UpdateNodeConfigResponse{
			NodeID: nodeID, Changed: true, Config: &next, Node: &protocol.NodeInfo{
				NodeID: nodeID, Name: next.NodeName, Plugins: []protocol.PluginSummary{{Name: "demo"}}, Capabilities: []string{"demo"},
			},
		})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	api, _ := client.New(server.URL, "test")
	ctx, cancel := context.WithCancel(t.Context())
	s := &AppStore{ctx: ctx, cancel: cancel, api: api, changes: make(chan struct{}, 1), wake: make(chan struct{}, 1),
		snap: AppSnapshot{Nodes: []Node{{ID: nodeID, Name: "原副机", Online: true, Paused: true, RemoteAddr: "192.0.2.5"}}}}
	defer s.Close()
	s.LoadNodeConfig("slow", false)
	select {
	case <-slow:
	case <-time.After(5 * time.Second):
		t.Fatal("initial request did not start")
	}
	s.LoadNodeConfig(nodeID, true)
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("superseded request was not canceled")
	}
	loaded := waitSnapshot(t, s, func(s AppSnapshot) bool { return s.NodeConfig.Revision == 1 && !s.NodeConfig.Probing })
	if loaded.NodeConfig.Loading || loaded.NodeConfig.Error != "" || loaded.NodeConfig.NodeID != nodeID {
		t.Fatalf("load state = %+v", loaded.NodeConfig)
	}
	copy := loaded.NodeConfig.Snapshot
	copy.CodexArgs[0], copy.Agents["claude"].Args[0], *copy.Agents["claude"].Enabled = "changed", "changed", false
	copy.Plugins[0].Tools[0], copy.Plugins[0].Capabilities[0], copy.AgentStatuses[0].Models[0] = "x", "x", "x"
	again := s.Snapshot().NodeConfig.Snapshot
	if again.CodexArgs[0] != "--original" || again.Agents["claude"].Args[0] != "--test" || !*again.Agents["claude"].Enabled ||
		again.Plugins[0].Tools[0] != "npx" || again.Plugins[0].Capabilities[0] != "demo" || again.AgentStatuses[0].Models[0] != "test-model" {
		t.Fatalf("node configuration snapshot was aliased: %+v", again)
	}
	s.SaveNodeConfig(nodeID, protocol.UpdateNodeConfigRequest{})
	failed := waitSnapshot(t, s, func(s AppSnapshot) bool { return s.NodeConfig.Error != "" })
	if failed.NodeConfig.Saving || failed.NodeConfig.Revision != 1 || failed.NodeConfig.Snapshot == nil ||
		!strings.Contains(failed.NodeConfig.Error, "配置文件不可写") {
		t.Fatalf("save error state = %+v", failed.NodeConfig)
	}
	oldPoll := s.responseRevision
	s.SaveNodeConfig(nodeID, protocol.UpdateNodeConfigRequest{NodeName: new("已更新")})
	saved := waitSnapshot(t, s, func(s AppSnapshot) bool { return s.NodeConfig.Revision == 2 })
	s.applyPoll(oldPoll, hub.Status{Nodes: []protocol.NodeInfo{{NodeID: nodeID, Name: "旧轮询"}}}, nil, client.JobPage{}, nil, host.LocalRuntimeStatus{})
	node := s.Snapshot().Nodes[0]
	if node.Name != "已更新" || !node.Online || !node.Paused || node.RemoteAddr != "192.0.2.5" ||
		!slices.Equal(node.Plugins, []string{"demo"}) || !slices.Equal(node.Capabilities, []string{"demo"}) {
		t.Fatalf("updated card = %+v", node)
	}
	if saved.NodeConfig.Error != "" || saved.NodeConfig.Saving || len(saved.NodeConfig.Snapshot.Tools) != 1 ||
		saved.Notice.Message != "设备配置已保存并生效" {
		t.Fatalf("save result = %+v, %+v", saved.NodeConfig, saved.Notice)
	}
	select {
	case <-s.wake:
	default:
		t.Fatal("save did not wake polling")
	}
	s.LoadNodeConfig("offline", false)
	offline := waitSnapshot(t, s, func(s AppSnapshot) bool { return s.NodeConfig.Error != "" })
	if offline.NodeConfig.Loading || offline.NodeConfig.Snapshot != nil || !strings.Contains(offline.NodeConfig.Error, "副机离线") {
		t.Fatalf("load error state = %+v", offline.NodeConfig)
	}
	s.ClearNodeConfig()
	if cleared := s.Snapshot().NodeConfig; cleared.NodeID != "" || cleared.Error != "" || cleared.Revision != 2 {
		t.Fatalf("clear state = %+v", cleared)
	}
}

func TestRemoteWorkerConfigUpdatesLocalStore(t *testing.T) {
	hubConfig := testExistingHub(t)
	paths := testConfigPaths(t)
	cfg := config.Defaults()
	cfg.NodeID, cfg.NodeName = "desktop-worker", "原副机"
	cfg.DataDir, cfg.WorkspaceRoot = t.TempDir(), t.TempDir()
	cfg.HubURL = hubConfig.HubURL
	cfg.Offload = config.OffloadConfig{Mode: config.OffloadManual}
	cfg.Plugins = []config.PluginConfig{{Name: "demo", Command: "demo-tool"}}
	admin, _ := client.New(hubConfig.HubURL, hubConfig.Token)
	token, err := admin.IssueToken(t.Context(), cfg.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Token = token.Token
	if err := paths.Save(cfg, host.DesktopConfig{SchemaVersion: 1, Mode: host.Worker, Onboarded: true, LocalWorker: true}); err != nil {
		t.Fatal(err)
	}
	s := New(paths, nil)
	defer s.Close()
	before := waitSnapshot(t, s, func(s AppSnapshot) bool {
		node, ok := s.LocalNode()
		return s.WorkerOnly && s.Connection == Connected && ok && node.Online
	})
	newWorkspace := t.TempDir()
	req := protocol.UpdateNodeConfigRequest{
		NodeName: new("远程更新的副机"), WorkspaceRoot: &newWorkspace, MaxConcurrentJobs: new(4),
		Plugins: map[string]bool{"demo": true}, Agents: map[string]protocol.NodeAgentSetting{"claude": {Enabled: new(false), Bin: "custom-claude"}},
	}
	if result, err := admin.UpdateNodeConfig(t.Context(), cfg.NodeID, req); err != nil || result.Config == nil || !result.Config.Writable {
		t.Fatalf("remote worker update: %+v, %v", result, err)
	}
	after := waitSnapshot(t, s, func(s AppSnapshot) bool { return s.RuntimeConfigRevision > before.RuntimeConfigRevision })
	if after.NodeName != *req.NodeName || after.Runtime.NodeName != *req.NodeName || after.Settings.NodeName != *req.NodeName ||
		after.Settings.WorkspaceRoot != newWorkspace || after.Settings.MaxConcurrentJobs != 4 ||
		after.Settings.Agents["claude"].Bin != "custom-claude" || after.HubName != before.HubName ||
		!slices.ContainsFunc(after.Plugins, func(p host.PluginState) bool { return p.Name == "demo" && p.Enabled }) {
		t.Fatalf("local snapshot did not update: %+v", after)
	}
	persisted, err := config.Load(paths.Core)
	if err != nil || persisted.NodeName != after.NodeName || persisted.Token != cfg.Token || persisted.HubURL != cfg.HubURL ||
		persisted.Offload.Mode != cfg.Offload.Mode {
		t.Fatalf("remote save did not update desktop config: %+v, %v", persisted, err)
	}
}

func TestSnapshotIsolationAndConcurrentToolProbe(t *testing.T) {
	s := New(testConfigPaths(t), nil)
	defer s.Close()

	s.mu.Lock()
	s.snap.Regions = []bridge.RegionStatus{{Name: "east", Addr: "east.example:8443"}}
	s.snap.NodeConfig.Snapshot = &protocol.NodeConfigSnapshot{
		NodeID:         "n1",
		ConfigRevision: 1,
		Tools:          []protocol.NodeToolStatus{{Name: "go", Status: "ready"}},
	}
	s.mu.Unlock()

	snap := s.Snapshot()
	snap.Regions[0].Name = "mutated"
	snap.NodeConfig.Snapshot.Tools[0].Name = "mutated"
	check := s.Snapshot()
	if check.Regions[0].Name != "east" || check.NodeConfig.Snapshot.Tools[0].Name != "go" {
		t.Fatalf("snapshot mutation leaked into store: regions=%+v tools=%+v", check.Regions, check.NodeConfig.Snapshot.Tools)
	}

	// Simulate concurrent copy-on-write Updates while Snapshot() reads.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			s.mu.Lock()
			if s.snap.NodeConfig.Snapshot != nil {
				cloned := *s.snap.NodeConfig.Snapshot
				cloned.Tools = []protocol.NodeToolStatus{{Name: "node", Status: "ready"}}
				s.snap.NodeConfig.Snapshot = &cloned
			}
			s.mu.Unlock()
		}
	}()
	for range 200 {
		_ = s.Snapshot()
	}
	<-done
}
