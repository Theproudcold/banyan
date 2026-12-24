package state

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"banyan/desktop/internal/client"
	"banyan/desktop/internal/host"
	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
)

func TestPhase2SubmissionSelectionAndArtifacts(t *testing.T) {
	const first = "10000000000000000000000000000000"
	const pipeline = "20000000000000000000000000000000"
	const codex = "30000000000000000000000000000000"
	const nodeID = "device"
	var finished atomic.Bool
	startedSlow, cancelledSlow := make(chan struct{}), make(chan struct{})
	mux := http.NewServeMux()
	record := func(id string) protocol.JobRecord {
		kind := map[string]string{first: protocol.Command, pipeline: protocol.Pipeline, codex: protocol.RemoteCodex}[id]
		job := protocol.JobRecord{JobResult: protocol.JobResult{JobID: id, Status: protocol.Running}, NodeID: nodeID,
			Request: protocol.JobRequest{Kind: kind, Args: []string{"original"}, Env: map[string]string{"KEY": "original"}}}
		if id == first && finished.Load() {
			job.Status, job.ArtifactID, job.DiffPatch, job.DiffPatchEncoding = protocol.Succeeded, "log", "K2NoYW5nZQo=", "base64"
			job.ChangedFiles = []string{"changed.go"}
			job.Plugin = &protocol.PluginOutput{ImageArtifacts: []string{"image"},
				Images: []protocol.MCPContent{{Type: "image", Data: "aW5saW5l", MIMEType: "image/png"}}}
		}
		return job
	}
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(hub.Status{Nodes: []protocol.NodeInfo{{NodeID: nodeID, Online: true}}})
	})
	mux.HandleFunc("GET /api/jobs", func(w http.ResponseWriter, r *http.Request) {
		// The selected job is off the filtered page for its entire run.
		_ = json.NewEncoder(w).Encode([]protocol.JobRecord{})
	})
	mux.HandleFunc("GET /api/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(record(r.PathValue("id")))
	})
	mux.HandleFunc("POST /api/jobs/{kind}", func(w http.ResponseWriter, r *http.Request) {
		kind := r.PathValue("kind")
		if kind == "run" {
			var req protocol.JobRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Command == "bad" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "missing executable"})
				return
			}
		}
		id := map[string]string{"run": first, "pipeline": pipeline, "codex": codex}[kind]
		_ = json.NewEncoder(w).Encode(record(id))
	})
	mux.HandleFunc("GET /api/artifacts/{node}/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("grep") == "slow" {
			close(startedSlow)
			<-r.Context().Done()
			close(cancelledSlow)
			return
		}
		_ = json.NewEncoder(w).Encode(protocol.ReadArtifactResponse{Lines: []string{"output"}, TotalLines: 1})
	})
	mux.HandleFunc("GET /api/artifacts/{node}/{id}/raw", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("external"))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	paths, _ := host.ConfigPaths(filepath.Join(t.TempDir(), "banyan.json"))
	s := New(paths, nil)
	defer s.Close()
	waitSnapshot(t, s, func(s AppSnapshot) bool { return s.Ready && !s.Busy })
	s.Connect(ConnectionInput{Mode: host.Control, Address: server.URL, Token: "test"})
	waitSnapshot(t, s, func(s AppSnapshot) bool { return s.Connection == Connected && !s.Busy })
	s.FilterJobs(nodeID, protocol.Failed)
	s.SubmitCommand(protocol.JobRequest{Command: "go"})
	waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.Submitting && s.Submission.JobID == first })
	finished.Store(true)
	s.RefreshJobs()
	completed := waitSnapshot(t, s, func(s AppSnapshot) bool {
		return s.SelectedJob != nil && s.SelectedJob.Status == protocol.Succeeded
	})
	completed.SelectedJob.Request.Args[0] = "mutated"
	completed.SelectedJob.Request.Env["KEY"] = "mutated"
	completed.SelectedJob.ChangedFiles[0] = "mutated"
	completed.SelectedJob.Plugin.Images[0].Data = "mutated"
	job := s.Snapshot().SelectedJob
	if job.Request.Args[0] != "original" || job.Request.Env["KEY"] != "original" ||
		job.ChangedFiles[0] != "changed.go" || job.Plugin.Images[0].Data == "mutated" {
		t.Fatalf("selected job leaked mutable state: %+v", job)
	}
	s.LoadDiffArtifact(nodeID, "", 1, 80)
	s.LoadLogArtifact(nodeID, "log", 1, 80, "")
	s.LoadImageArtifact(nodeID, "image")
	waitSnapshot(t, s, func(s AppSnapshot) bool {
		return s.Log.Text == "output" && s.Diff.Text == "+change\n" && string(s.Image.Bytes()) == "external"
	})
	s.LoadImageArtifact(nodeID, InlineImageID(0))
	waitSnapshot(t, s, func(s AppSnapshot) bool { return string(s.Image.Bytes()) == "inline" })
	s.LoadLogArtifact(nodeID, "log", 1, 80, "slow")
	select {
	case <-startedSlow:
	case <-time.After(5 * time.Second):
		t.Fatal("log request did not start")
	}
	s.SelectJob(pipeline)
	select {
	case <-cancelledSlow:
	case <-time.After(5 * time.Second):
		t.Fatal("stale log request was not cancelled")
	}
	selected := waitSnapshot(t, s, func(s AppSnapshot) bool { return s.SelectedJob != nil && s.SelectedJob.JobID == pipeline })
	if selected.Log != (TextArtifact{}) || selected.Diff != (TextArtifact{}) || selected.Image.HasData() {
		t.Fatalf("old artifacts remained: %+v", selected)
	}
	s.SubmitPipeline(protocol.PipelineRequest{Steps: []protocol.PipelineStep{{Command: "go"}}})
	waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.Submitting && s.Submission.JobID == pipeline })
	s.SubmitCodex(protocol.RemoteCodexRequest{Prompt: "执行测试"})
	waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.Submitting && s.SelectedJobID == codex })
	s.SubmitCommand(protocol.JobRequest{Command: "bad"})
	failed := waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.Submitting && s.Submission.Error != "" })
	if failed.SelectedJobID != codex || failed.Submission.Uncertain || !strings.Contains(failed.Submission.Error, "missing executable") {
		t.Fatalf("unexpected failure state: %+v", failed.Submission)
	}
}

func TestPhase2ReloadPluginsAndSaveSettings(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	offloadTestHome(t)
	paths, _ := host.ConfigPaths(filepath.Join(t.TempDir(), "banyan.json"))
	s := New(paths, nil)
	defer s.Close()
	waitSnapshot(t, s, func(s AppSnapshot) bool { return s.Ready && !s.Busy })
	s.Connect(ConnectionInput{Mode: host.Host, NodeName: "保存测试", ListenAddr: "127.0.0.1:0", LocalWorker: true})
	initial := waitSnapshot(t, s, func(s AppSnapshot) bool {
		return !s.Busy && s.Connection == Connected && s.Runtime.WorkerRunning
	})
	s.ApplyPlugins(map[string]bool{"docker": true})
	waitSnapshot(t, s, func(s AppSnapshot) bool {
		node, _ := s.LocalNode()
		return !s.Busy && node.Online && strings.Contains(strings.Join(node.Plugins, ","), "docker")
	})
	offload := config.OffloadConfig{Mode: config.OffloadAggressive, CustomRules: "先检查副机能力"}
	s.SaveOffload(offload)
	waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.Busy && s.Settings.Offload == offload })
	if active := s.runtime.Config().Offload; active != offload {
		t.Fatalf("runtime policy was not updated: %+v", active)
	}
	settings := FullSettings{CoreSettings: initial.Settings, StartOnLogin: true, StartMinimized: true, CloseToTray: false}
	settings.NodeName, settings.WorkspaceRoot = "已改名设备", filepath.Join(filepath.Dir(paths.Core), "new work")
	settings.MaxConcurrentJobs, settings.WorkstationMaxCPU, settings.WorkstationMinFreeMemMB = 2, 62.5, 2048
	settings.CodexBin, settings.CodexArgs = "codex-custom", []string{"--flag", "with space"}
	settings.Agents = map[string]config.AgentConfig{"claude": {Bin: "claude-custom", Env: map[string]string{"KEEP": "original"}}}
	var login bool
	s.SaveSettings(settings, func(value bool) error { login = value; return nil })
	settings.Agents["claude"].Env["KEEP"] = "changed after save"
	updated := waitSnapshot(t, s, func(s AppSnapshot) bool {
		node, _ := s.LocalNode()
		return !s.Busy && node.Online && node.Name == "已改名设备"
	})
	if !login || !updated.Runtime.HubRunning || updated.HubURL != initial.HubURL || !updated.Prefs.StartMinimized {
		t.Fatalf("unexpected reload state: %+v", updated)
	}
	core, prefs, err := paths.Load()
	if err != nil || core.WorkspaceRoot != settings.WorkspaceRoot || core.CodexBin != "codex-custom" ||
		len(core.CodexArgs) != 2 || core.CodexArgs[1] != "with space" ||
		core.Agents["claude"].Bin != "claude-custom" || core.Agents["claude"].Env["KEEP"] != "original" ||
		core.WorkstationMaxCPU != 62.5 || core.WorkstationMinFreeMemMB != 2048 || core.MaxConcurrentJobs != 2 ||
		!prefs.StartOnLogin || !prefs.StartMinimized || prefs.CloseToTray || core.Offload != offload {
		t.Fatalf("configured settings not persisted: %+v, %+v, %v", host.SettingsFrom(core), prefs, err)
	}
	s.TestHubConnection()
	waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.Busy && s.HubTest.Message == "主机已连通" })
}

func TestSaveOffloadPersistsAndSyncsDefaultClients(t *testing.T) {
	home := offloadTestHome(t)
	paths := testConfigPaths(t)
	core := config.Defaults()
	core.NodeName = "分流测试设备"
	core.WorkspaceRoot, core.DataDir = t.TempDir(), t.TempDir()
	core.Agents = map[string]config.AgentConfig{"claude": {Bin: "custom-claude"}}
	prefs := host.DesktopConfig{SchemaVersion: 1, CloseToTray: true}
	if err := paths.Save(core, prefs); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	custom := filepath.Join(t.TempDir(), "custom-mcp.json")
	for client, path := range map[host.MCPClient]string{host.Antigravity: "", host.Codex: "", host.Cursor: custom} {
		if _, err := host.InstallMCP(client, path, paths.Core, exe); err != nil {
			t.Fatal(err)
		}
	}
	installedCore, installedPrefs, err := paths.Load()
	if err != nil {
		t.Fatal(err)
	}
	desktopRaw, err := os.ReadFile(paths.Desktop)
	if err != nil {
		t.Fatal(err)
	}

	s := New(paths, nil)
	defer s.Close()
	waitSnapshot(t, s, func(s AppSnapshot) bool { return s.Ready && !s.Busy })
	s.ChooseMCPPath(host.Cursor, custom)
	waitSnapshot(t, s, func(s AppSnapshot) bool { return s.MCP[host.Cursor].Configured && !s.MCP[host.Cursor].Busy })
	codexUnavailable := true
	var calls []host.MCPClient
	s.offloadRuleSyncer = func(client host.MCPClient, path string, cfg config.OffloadConfig) (host.OffloadRuleSyncResult, error) {
		if rel, err := filepath.Rel(home, path); err != nil || !filepath.IsLocal(rel) {
			return host.OffloadRuleSyncResult{}, errors.New("unexpected rule outside test home")
		}
		calls = append(calls, client)
		if client == host.Codex && codexUnavailable {
			return host.OffloadRuleSyncResult{}, errors.New("测试规则不可用")
		}
		return host.SyncClientOffloadRule(client, path, cfg)
	}
	waitSaved := func() AppSnapshot {
		return waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.Busy && s.Notice.Message != "" })
	}
	syncRules := true
	offload := config.OffloadConfig{Mode: config.OffloadAggressive, SyncClientRules: &syncRules,
		Categories: config.OffloadCategories{Docker: config.OffloadActionLocal}, CustomRules: "先核对环境"}
	s.SaveOffload(offload)
	snap := waitSaved()
	if !snap.Notice.Error || !strings.Contains(snap.Notice.Message, "已同步至 Antigravity") ||
		!strings.Contains(snap.Notice.Message, "Codex（测试规则不可用）") ||
		!reflect.DeepEqual(calls, []host.MCPClient{host.Antigravity, host.Codex}) {
		t.Fatalf("unexpected feedback or sync callbacks: %+v, %v", snap.Notice, calls)
	}
	if path := host.DefaultOffloadRulePath(host.Antigravity); !strings.HasPrefix(path, home+string(filepath.Separator)) {
		t.Fatalf("rule path escaped test home: %s", path)
	} else if raw, err := os.ReadFile(path); err != nil || !strings.Contains(string(raw), offload.CustomRules) {
		t.Fatalf("saved policy was not sent to the client: %q, %v", raw, err)
	}
	installedCore.Offload = offload
	savedCore, savedPrefs, err := paths.Load()
	if err != nil || !reflect.DeepEqual(savedCore, installedCore) || savedPrefs != installedPrefs ||
		!reflect.DeepEqual(snap.Settings.Offload, offload) {
		t.Fatalf("wrong config after policy save: %+v, %+v, %v", savedCore.Offload, savedPrefs, err)
	}
	assertFileBytes(t, paths.Desktop, desktopRaw)
	*snap.Settings.Offload.SyncClientRules = false
	if !s.Snapshot().Settings.Offload.ShouldSyncClientRules() {
		t.Fatal("snapshot exposed the stored sync preference pointer")
	}

	codexUnavailable = false
	s.SaveOffload(offload)
	if notice := waitSaved().Notice; notice.Error || !strings.Contains(notice.Message, "Antigravity、Codex") {
		t.Fatalf("retry did not sync both clients: %+v", notice)
	}
	offload.Mode = config.OffloadManual
	s.SaveOffload(offload)
	if notice := waitSaved().Notice; notice.Error || !strings.Contains(notice.Message, "已清理受管规则：Antigravity、Codex") {
		t.Fatalf("manual mode did not clean both clients: %+v", notice)
	}
	if _, err := os.Stat(host.DefaultOffloadRulePath(host.Antigravity)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("standalone rule was not removed: %v", err)
	}
	assertFileBytes(t, host.DefaultOffloadRulePath(host.Codex), []byte{})

	count := len(calls)
	s.SaveOffload(config.OffloadConfig{Mode: "invalid"})
	if failed := waitSaved(); !failed.Notice.Error || failed.Settings.Offload.Mode != config.OffloadManual || len(calls) != count {
		t.Fatalf("invalid policy changed state or triggered sync: %+v", failed.Notice)
	}
	if saved, _, err := paths.Load(); err != nil || !reflect.DeepEqual(saved.Offload, offload) {
		t.Fatalf("invalid policy changed the core file: %+v, %v", saved.Offload, err)
	}
}

func TestDefaultMCPInstallAndUninstallSyncOffloadRules(t *testing.T) {
	home := offloadTestHome(t)
	paths := testConfigPaths(t)
	s := &AppStore{paths: paths, ctx: t.Context(), changes: make(chan struct{}, 1)}
	defer s.wg.Wait()
	var calls []string
	s.offloadRuleSyncer = func(client host.MCPClient, path string, cfg config.OffloadConfig) (host.OffloadRuleSyncResult, error) {
		if path != filepath.Join(home, ".codex", "AGENTS.md") || client != host.Codex {
			return host.OffloadRuleSyncResult{}, errors.New("unexpected rule path or client")
		}
		calls = append(calls, cfg.Effective().Mode)
		return host.OffloadRuleSyncResult{}, errors.New("测试规则不可用")
	}
	status := func() MCPState {
		return waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.MCP[host.Codex].Busy }).MCP[host.Codex]
	}
	s.InstallMCP(host.Codex, "")
	if result := status(); !result.Configured || result.InstallError != "" || !strings.Contains(result.OffloadRuleError, "分流规则更新失败") {
		t.Fatalf("rule sync failure interfered with default install: %+v", result)
	}
	s.UninstallMCP(host.Codex, "")
	if result := status(); result.Configured || !result.Removed || result.InstallError != "" || !strings.Contains(result.OffloadRuleError, "分流规则清理失败") {
		t.Fatalf("rule sync failure interfered with default uninstall: %+v", result)
	}
	custom := filepath.Join(t.TempDir(), "custom.toml")
	s.InstallMCP(host.Codex, custom)
	if result := status(); !result.Configured || result.OffloadRuleError != "" {
		t.Fatalf("custom install touched default rules: %+v", result)
	}
	s.UninstallMCP(host.Codex, custom)
	if result := status(); !result.Removed || result.OffloadRuleError != "" {
		t.Fatalf("custom uninstall touched default rules: %+v", result)
	}
	disabled := false
	s.core.Offload.SyncClientRules = &disabled
	s.InstallMCP(host.Codex, filepath.Join(home, ".codex", "config.toml"))
	if result := status(); !result.Configured || result.OffloadRuleError != "" {
		t.Fatalf("default install with sync disabled updated rules: %+v", result)
	}
	if want := []string{config.OffloadAuto, config.OffloadManual}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("sync callbacks = %v, want %v", calls, want)
	}
}

func offloadTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

func TestSnapshotIsolationAndStalePoll(t *testing.T) {
	s := &AppStore{changes: make(chan struct{}, 1), responseRevision: 4}
	s.applyPoll(3, hub.Status{GlobalPaused: true}, nil, client.JobPage{}, nil, host.LocalRuntimeStatus{})
	if s.Snapshot().Paused {
		t.Fatal("outdated poll overwrote current state")
	}
	latest := hub.Status{GlobalPaused: true, Nodes: []protocol.NodeInfo{
		{NodeID: "one", Online: true, Metrics: protocol.NodeMetrics{ActiveJobs: 2}, Plugins: []protocol.PluginSummary{{Name: "plugin"}},
			Capabilities: []string{"agent:claude"}, CapabilityRev: 11,
			Agents: []protocol.AgentStatus{{Name: "claude", Models: []string{"sonnet"}}},
			Env:    &protocol.NodeEnvironment{Devices: &protocol.DeviceCapabilities{GPUs: []string{"test gpu"}}}},
	}}
	job := protocol.JobRecord{
		JobResult: protocol.JobResult{JobID: "job-1"},
		Request:   protocol.JobRequest{Kind: protocol.Command, Command: "cmd", Args: []string{"/c", "echo task"}},
	}
	agentJob := protocol.JobRecord{JobResult: protocol.JobResult{JobID: "job-2", Agent: "claude", Model: "sonnet"},
		Request: protocol.JobRequest{Kind: protocol.RemoteAgent}}
	s.snap.Doctor.Agents = []protocol.AgentStatus{{Name: "claude", Models: []string{"sonnet"}}}
	s.snap.Settings.Agents = map[string]config.AgentConfig{"claude": {Args: []string{"--safe"}}}
	s.applyPoll(4, latest, nil, client.JobPage{Items: []protocol.JobRecord{job, agentJob}, Total: 2},
		nil, host.LocalRuntimeStatus{Addresses: []string{"http://127.0.0.1:7788"}})
	snap := s.Snapshot()
	if online, jobs := snap.OnlineAndRunning(); online != 1 || jobs != 2 {
		t.Fatalf("incorrect summary: %d, %d", online, jobs)
	}
	if got := snap.Jobs[0].CommandSummary; got != "cmd /c echo task" {
		t.Fatalf("polled command summary = %q", got)
	}
	if got := snap.Jobs[1]; got.Agent != "claude" || got.Model != "sonnet" || got.CommandSummary != "claude · sonnet" {
		t.Fatalf("polled agent job = %+v", got)
	}
	agentJob.Model = ""
	if got := JobCommandSummary(agentJob); got != "claude" {
		t.Fatalf("model-less agent summary = %q", got)
	}
	if snap.Nodes[0].CapabilityRev != 11 {
		t.Fatalf("polled capability revision = %d", snap.Nodes[0].CapabilityRev)
	}
	snap.Nodes[0].Plugins[0] = "changed"
	snap.Nodes[0].Capabilities[0] = "changed"
	snap.Nodes[0].Agents[0].Models[0] = "changed"
	snap.Nodes[0].Agents[0].Name = "changed"
	snap.Nodes[0].Devices.GPUs[0] = "changed"
	snap.Nodes[0].Devices.DockerReady = true
	snap.Doctor.Agents[0].Models[0] = "changed"
	snap.Settings.Agents["claude"].Args[0] = "changed"
	snap.Nodes[0].ID = "changed"
	snap.Jobs[0].ID = "changed"
	snap.Runtime.Addresses[0] = "changed"
	next := s.Snapshot()
	if !next.Paused || next.Nodes[0].Plugins[0] != "plugin" || next.Nodes[0].ID != "one" ||
		next.Nodes[0].Capabilities[0] != "agent:claude" || next.Nodes[0].Agents[0].Name != "claude" ||
		next.Nodes[0].Agents[0].Models[0] != "sonnet" || next.Nodes[0].Devices.GPUs[0] != "test gpu" ||
		next.Nodes[0].Devices.DockerReady || next.Doctor.Agents[0].Models[0] != "sonnet" ||
		next.Settings.Agents["claude"].Args[0] != "--safe" ||
		next.Jobs[0].ID != "job-1" || next.Runtime.Addresses[0] == "changed" {
		t.Fatalf("published state was mutable: %+v", next)
	}
}

func TestSubmitAgentAndRefreshNodeCapabilities(t *testing.T) {
	const nodeID = "worker/一号"
	const jobID = "30000000000000000000000000000001"
	refreshStarted, completeRefresh := make(chan struct{}), make(chan struct{})
	var refreshCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/jobs/agent", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.RemoteAgentRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Agent != "claude" || req.Model != "sonnet" ||
			req.Snapshot != nil || len(req.ExtraArgs) != 1 || req.ExtraArgs[0] != "--safe" ||
			len(req.Selector.RequireCaps) != 1 || req.Selector.RequireCaps[0] != "agent:claude" {
			t.Errorf("unexpected agent request: %+v, %v", req, err)
		}
		_ = json.NewEncoder(w).Encode(protocol.JobRecord{
			JobResult: protocol.JobResult{JobID: jobID, Status: protocol.Succeeded, Agent: "claude", Model: "sonnet"},
			NodeID:    nodeID, Request: protocol.JobRequest{Kind: protocol.RemoteAgent},
		})
	})
	mux.HandleFunc("POST /api/nodes/{id}/refresh", func(w http.ResponseWriter, r *http.Request) {
		if id := r.PathValue("id"); id != nodeID {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "设备离线"})
			return
		}
		var req protocol.RefreshNodeRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !req.Deep {
			t.Errorf("expected deep refresh: %+v, %v", req, err)
		}
		if refreshCalls.Add(1) == 1 {
			close(refreshStarted)
		}
		select {
		case <-completeRefresh:
		case <-r.Context().Done():
			return
		}
		_ = json.NewEncoder(w).Encode(protocol.NodeInfo{NodeID: nodeID, Online: true, Capabilities: []string{"agent:claude"},
			CapabilityRev: 2, Agents: []protocol.AgentStatus{{Name: "claude", Status: protocol.AgentReady}},
			Env: &protocol.NodeEnvironment{Devices: &protocol.DeviceCapabilities{DockerReady: true}}})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	api, _ := client.New(server.URL, "test")
	ctx, cancel := context.WithCancel(t.Context())
	s := &AppStore{ctx: ctx, cancel: cancel, api: api, changes: make(chan struct{}, 1), wake: make(chan struct{}, 1),
		snap: AppSnapshot{Nodes: []Node{{ID: nodeID, CapabilityRev: 1}, {ID: "offline"}}}}
	defer s.Close()

	req := protocol.RemoteAgentRequest{Agent: "claude", Model: "sonnet", ExtraArgs: []string{"--safe"},
		Selector: protocol.ScheduleSelector{RequireCaps: []string{"agent:claude"}}, Snapshot: &protocol.SyncPayload{}}
	s.SubmitAgent(req)
	req.ExtraArgs[0], req.Selector.RequireCaps[0] = "changed", "changed"
	submitted := waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.Submitting && s.Submission.JobID == jobID })
	if submitted.SelectedJob == nil || submitted.SelectedJob.Agent != "claude" {
		t.Fatalf("agent job was not selected: %+v", submitted.SelectedJob)
	}
	<-s.wake
	revision := s.responseRevision

	s.RefreshNodeCapabilities(nodeID)
	select {
	case <-refreshStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh request did not start")
	}
	busy := s.Snapshot()
	if !busy.RefreshingNodes[nodeID] || busy.RefreshingNodes["offline"] || busy.Nodes[0].CapabilityRev != 1 {
		t.Fatalf("unexpected refresh state: %+v", busy)
	}
	delete(busy.RefreshingNodes, nodeID)
	if !s.Snapshot().RefreshingNodes[nodeID] {
		t.Fatal("snapshot shared the refreshing map")
	}
	s.RefreshNodeCapabilities(nodeID)
	close(completeRefresh)
	refreshed := waitSnapshot(t, s, func(s AppSnapshot) bool {
		return !s.RefreshingNodes[nodeID] && s.Notice.Message == "设备能力已刷新"
	})
	s.applyPoll(revision, hub.Status{Nodes: []protocol.NodeInfo{{NodeID: nodeID, CapabilityRev: 1}}}, nil,
		client.JobPage{}, nil, host.LocalRuntimeStatus{})
	got := s.Snapshot().Nodes
	if refreshCalls.Load() != 1 || len(got) != 2 || got[0].CapabilityRev != 2 || got[1].ID != "offline" ||
		got[0].Capabilities[0] != "agent:claude" || got[0].Agents[0].Status != protocol.AgentReady ||
		!got[0].Devices.DockerReady || refreshed.Notice.Error {
		t.Fatalf("refresh results were not applied: %+v", got)
	}
	select {
	case <-s.wake:
	default:
		t.Fatal("refresh did not wake polling")
	}
	s.RefreshNodeCapabilities("offline")
	failed := waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.RefreshingNodes["offline"] && s.Notice.Error })
	if !strings.Contains(failed.Notice.Message, "无法刷新设备能力") || len(failed.Nodes) != 2 {
		t.Fatalf("unexpected failure state: %+v", failed)
	}
}

func TestStatusAppliesHubAndNodeIdentity(t *testing.T) {
	s := &AppStore{snap: AppSnapshot{Prefs: host.DesktopConfig{Mode: host.Control}}}
	status := hub.Status{
		HubName: "test-hub",
		Nodes:   []protocol.NodeInfo{{NodeID: "runner", RemoteAddr: "192.0.2.10"}},
	}
	s.applyStatusLocked(status, nil, host.LocalRuntimeStatus{})
	if s.snap.HubName != status.HubName || len(s.snap.Nodes) != 1 || s.snap.Nodes[0].RemoteAddr != status.Nodes[0].RemoteAddr {
		t.Fatalf("snapshot identity: Hub %q, nodes %+v", s.snap.HubName, s.snap.Nodes)
	}
	s.applyStatusLocked(hub.Status{}, nil, host.LocalRuntimeStatus{})
	if s.snap.HubName != status.HubName {
		t.Fatalf("status without a Hub name cleared the known name: %q", s.snap.HubName)
	}
}

func TestControlPairingAndReset(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir, cfg.NodeName = "test-credential", t.TempDir(), "测试主机"
	mesh, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	server := httptest.NewServer(mesh)
	defer server.Close()
	paths, _ := host.ConfigPaths(filepath.Join(t.TempDir(), "banyan.json"))
	s := New(paths, nil)
	t.Cleanup(s.Close)
	waitSnapshot(t, s, func(s AppSnapshot) bool { return s.Ready && !s.Busy })
	s.Connect(ConnectionInput{Mode: host.Control, Address: server.URL, Token: "wrong"})
	waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.Busy && s.Notice.Error })
	if _, err := os.Stat(paths.Core); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed verification wrote configuration: %v", err)
	}
	code, err := mesh.CreatePairCode(0)
	if err != nil {
		t.Fatal(err)
	}
	s.Connect(ConnectionInput{Mode: host.Control, Address: server.URL, Code: code.Code})
	connected := waitSnapshot(t, s, func(s AppSnapshot) bool { return s.Connection == Connected && !s.Busy })
	if connected.HubName != cfg.NodeName || connected.Prefs.Mode != host.Control ||
		connected.Runtime.HubRunning || connected.Runtime.WorkerRunning {
		t.Fatalf("unexpected control state: %+v", connected)
	}
	s.SetPause("", true)
	waitSnapshot(t, s, func(s AppSnapshot) bool { return s.Paused && !s.Busy })
	s.Reset()
	reset := waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.Prefs.Onboarded && !s.Busy })
	if reset.Connection != Disconnected || reset.Paused {
		t.Fatalf("session survived reset: %+v", reset)
	}
	code, err = mesh.CreatePairCode(0)
	if err != nil {
		t.Fatal(err)
	}
	s.Connect(ConnectionInput{Mode: host.Worker, Address: server.URL, Code: code.Code, NodeName: "测试副机"})
	joined := waitSnapshot(t, s, func(s AppSnapshot) bool {
		node, found := s.LocalNode()
		return s.Connection == Connected && !s.Busy && found && node.Online
	})
	if joined.Prefs.Mode != host.Worker || joined.Runtime.HubRunning || !joined.Runtime.WorkerRunning {
		t.Fatalf("unexpected worker state: %+v", joined.Runtime)
	}
}

func TestWorkerPairingUsesScopedTokenOverTLS(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir, cfg.NodeName = "private-admin-token", t.TempDir(), "TLS Hub"
	mesh, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	server := httptest.NewTLSServer(mesh)
	defer server.Close()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	dir := t.TempDir()
	ca := filepath.Join(dir, "first-ca.pem")
	if err := os.WriteFile(ca, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	admin, err := client.NewWithTLS(server.URL, cfg.Token, ca)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := admin.CreatePairCodeWithScope(t.Context(), hub.PairScopeWorker)
	if err != nil {
		t.Fatal(err)
	}
	paths := testConfigPaths(t)
	store := New(paths, nil)
	t.Cleanup(store.Close)
	waitSnapshot(t, store, func(s AppSnapshot) bool { return s.Ready && !s.Busy })
	store.Connect(ConnectionInput{Mode: host.Control, Address: server.URL, Code: pair.Code, TLSCA: ca})
	refused := waitSnapshot(t, store, func(s AppSnapshot) bool { return !s.Busy && s.Notice.Error })
	if refused.Notice.Message != "该配对码仅用于副机接入，请在主机生成控制端配对码" {
		t.Fatalf("unexpected scope error: %s", refused.Notice.Message)
	}
	store.Connect(ConnectionInput{Mode: host.Worker, Address: server.URL, Code: pair.Code, TLSCA: ca, NodeName: "TLS 副机"})
	workerConnected := func(s AppSnapshot) bool {
		node, found := s.LocalNode()
		return !s.Busy && s.Connection == Connected && found && node.Online && s.WorkerOnly && !s.AuthFailed
	}
	connected := waitSnapshot(t, store, workerConnected)
	saved, err := config.Load(paths.Core)
	if err != nil {
		t.Fatal(err)
	}
	if connected.TLSCA != ca || connected.HubName != cfg.NodeName || len(connected.Nodes) != 1 ||
		saved.TLSCA != ca || saved.Token == cfg.Token || saved.Token == "" || saved.NodeID != connected.Runtime.NodeID {
		t.Fatal("worker connection did not save its scoped token, node ID and TLS CA")
	}
	pin := connected.Nodes[0].DeviceFingerprint
	if saved.HubPin != mesh.Status().HubPin || len(pin) != 64 {
		t.Fatal("worker pairing did not bind both device identities")
	}
	store.SaveTLSCA(filepath.Join(dir, "missing.pem"))
	if failed := waitSnapshot(t, store, func(s AppSnapshot) bool { return !s.Busy && s.Notice.Error }); failed.TLSCA != ca {
		t.Fatal("invalid certificate path replaced the active configuration")
	}
	newCA := filepath.Join(dir, "new-ca.pem")
	if err := os.WriteFile(newCA, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	store.SaveTLSCA(newCA)
	waitSnapshot(t, store, func(s AppSnapshot) bool { return workerConnected(s) && s.TLSCA == newCA })
	store.TestHubConnection()
	waitSnapshot(t, store, func(s AppSnapshot) bool { return !s.Busy && s.HubTest.Message == "主机已连通" && !s.AuthFailed })
	store.Close()

	reopened := New(paths, nil)
	t.Cleanup(reopened.Close)
	restored := waitSnapshot(t, reopened, func(s AppSnapshot) bool { return workerConnected(s) && s.TLSCA == newCA })
	if restored.Nodes[0].DeviceFingerprint != pin || restored.Nodes[0].ID != saved.NodeID {
		t.Fatal("restarting the desktop changed the worker identity")
	}
	if err := mesh.RevokeWorkerToken(saved.NodeID); err != nil {
		t.Fatal(err)
	}
	reopened.refresh()
	disconnected := waitSnapshot(t, reopened, func(s AppSnapshot) bool { return s.Connection == Disconnected && s.AuthFailed })
	if !disconnected.WorkerOnly || len(disconnected.Nodes) != 0 {
		t.Fatalf("revoked worker retained an online view: %+v", disconnected.Nodes)
	}
}

func TestFirstLaunchFindsCLIConfigAndRespectsReset(t *testing.T) {
	paths := testConfigPaths(t)
	cfg := testExistingHub(t)
	address := cfg.HubURL
	cfg.HubURL = "" // A hub-only config can be reached through its listen address.
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(t.TempDir(), "banyan.json")
	original := writeCoreFixture(t, external, cfg)
	paths.ExistingConfigs = []string{bad, external}
	s := New(paths, nil)
	t.Cleanup(s.Close)
	snap := waitConnected(t, s)
	if !snap.Prefs.Onboarded || snap.Prefs.Mode != host.Host || snap.Prefs.LocalWorker || !snap.Runtime.ExternalHub || snap.HubURL != address {
		t.Fatalf("unexpected auto-connected state: %+v", snap)
	}
	assertDesktopConfig(t, paths, address, cfg.Token, host.Host)
	assertFileBytes(t, external, original)

	s.Reset()
	waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.Busy && !s.Prefs.Onboarded })
	s.Close()
	restarted := New(paths, nil)
	t.Cleanup(restarted.Close)
	snap = waitSnapshot(t, restarted, func(s AppSnapshot) bool { return s.Ready && !s.Busy })
	assertOnboarding(t, snap)
}

func TestFirstLaunchUsesExplicitConfigWithoutRewritingIt(t *testing.T) {
	paths, cfg := testConfigPaths(t), testExistingHub(t)
	original := writeCoreFixture(t, paths.Core, cfg)
	s := New(paths, nil)
	t.Cleanup(s.Close)
	snap := waitConnected(t, s)
	if !snap.Prefs.Onboarded || snap.Prefs.Mode != host.Host || snap.Prefs.LocalWorker || !snap.Runtime.ExternalHub || snap.HubURL != cfg.HubURL {
		t.Fatalf("unexpected auto-connected state: %+v", snap)
	}
	_, prefs, err := paths.Load()
	if err != nil || !paths.DesktopExists() || prefs != snap.Prefs {
		t.Fatalf("desktop preferences were not saved: %+v, %v", prefs, err)
	}
	assertFileBytes(t, paths.Core, original)
}

func TestFirstLaunchStaysConnectedWhenSavingFails(t *testing.T) {
	paths, cfg := testConfigPaths(t), testExistingHub(t)
	original := writeCoreFixture(t, paths.Core, cfg)
	paths.Desktop = filepath.Join(paths.Core, "desktop.json")
	var logs bytes.Buffer
	s := New(paths, log.New(&logs, "", 0))
	t.Cleanup(s.Close)
	snap := waitConnected(t, s)
	if !snap.Prefs.Onboarded || snap.Prefs.Mode != host.Host || !strings.Contains(logs.String(), "无法保存自动连接配置") {
		t.Fatalf("connection or logging was lost after saving failed: %+v, %s", snap, logs.String())
	}
	assertFileBytes(t, paths.Core, original)
}

func TestFirstLaunchFallsBackToOnboarding(t *testing.T) {
	for _, name := range []string{"unreachable", "wrong token", "malformed config"} {
		t.Run(name, func(t *testing.T) {
			paths := testConfigPaths(t)
			cfg := testExistingHub(t)
			t.Setenv("BANYAN_HUB_URL", cfg.HubURL)
			t.Setenv("BANYAN_TOKEN", cfg.Token)
			switch name {
			case "unreachable":
				closed := httptest.NewServer(nil)
				cfg.HubURL, cfg.ListenAddr = closed.URL, ""
				closed.Close()
			case "wrong token":
				cfg.Token = "wrong"
			}
			if name == "malformed config" {
				if err := os.WriteFile(paths.Core, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				writeCoreFixture(t, paths.Core, cfg)
			}
			s := New(paths, nil)
			t.Cleanup(s.Close)
			assertOnboarding(t, waitSnapshot(t, s, func(s AppSnapshot) bool { return s.Ready && !s.Busy }))
			if paths.DesktopExists() {
				t.Fatal("failed probe wrote desktop preferences")
			}
		})
	}
}

func TestFirstLaunchUsesEnvironmentWhenAllowed(t *testing.T) {
	paths, cfg := testConfigPaths(t), testExistingHub(t)
	paths.AllowEnv = true
	t.Setenv("BANYAN_HUB_URL", cfg.HubURL)
	t.Setenv("BANYAN_TOKEN", cfg.Token)
	s := New(paths, nil)
	t.Cleanup(s.Close)
	waitConnected(t, s)
	assertDesktopConfig(t, paths, cfg.HubURL, cfg.Token, host.Host)
}

func TestHostOnboardingAttachesToExistingHub(t *testing.T) {
	for name, worker := range map[string]bool{"scheduler only": false, "local worker": true} {
		t.Run(name, func(t *testing.T) {
			paths, cfg := testConfigPaths(t), testExistingHub(t)
			external := filepath.Join(t.TempDir(), "banyan.json")
			cfg.HubURL = strings.Replace(cfg.HubURL, "127.0.0.1", "localhost", 1)
			original := writeCoreFixture(t, external, cfg)
			paths.ExistingConfigs = []string{external}
			if err := paths.SaveDesktop(host.DesktopConfig{SchemaVersion: 1}); err != nil {
				t.Fatal(err)
			}
			s := New(paths, nil)
			t.Cleanup(s.Close)
			assertOnboarding(t, waitSnapshot(t, s, func(s AppSnapshot) bool { return s.Ready && !s.Busy }))
			s.Connect(ConnectionInput{Mode: host.Host, ListenAddr: cfg.ListenAddr, LocalWorker: worker, NodeName: "桌面设备"})
			snap := waitConnected(t, s)
			if !snap.Prefs.Onboarded || snap.Prefs.Mode != host.Host || snap.Prefs.LocalWorker != worker || !snap.Runtime.HubRunning || !snap.Runtime.ExternalHub ||
				snap.Runtime.WorkerRunning != worker || snap.HubURL != cfg.HubURL || snap.NodeName != "桌面设备" {
				t.Fatalf("unexpected attached state: %+v", snap)
			}
			if worker {
				if node, found := snap.LocalNode(); !found || !node.Online || node.Name != snap.NodeName {
					t.Fatalf("worker did not register: %+v", snap.Nodes)
				}
			}
			assertDesktopConfig(t, paths, cfg.HubURL, cfg.Token, host.Host)
			assertFileBytes(t, external, original)
		})
	}
}

func TestHostOnboardingReportsOccupiedPort(t *testing.T) {
	for _, banyan := range []bool{true, false} {
		name := "TCP listener"
		if banyan {
			name = "Banyan hub"
		}
		t.Run(name, func(t *testing.T) {
			var address, want string
			if banyan {
				cfg := testExistingHub(t)
				address, want = cfg.ListenAddr, "已有运行中的 Banyan 主机"
			} else {
				listener, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = listener.Close() })
				address, want = listener.Addr().String(), "已被占用"
			}
			paths := testConfigPaths(t)
			s := New(paths, nil)
			t.Cleanup(s.Close)
			waitSnapshot(t, s, func(s AppSnapshot) bool { return s.Ready && !s.Busy })
			s.Connect(ConnectionInput{Mode: host.Host, ListenAddr: address})
			snap := waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.Busy && s.Notice.Error })
			if snap.Prefs.Onboarded || !strings.Contains(snap.Notice.Message, want) || paths.DesktopExists() {
				t.Fatalf("unexpected result of selecting Host on an occupied port: %+v", snap)
			}
		})
	}
}

func TestOnboardedHostAttachesWithoutChangingSavedMode(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for name, worker := range map[string]bool{"scheduler only": false, "local worker": true} {
		t.Run(name, func(t *testing.T) {
			paths, cfg := testConfigPaths(t), testExistingHub(t)
			external := filepath.Join(t.TempDir(), "banyan.json")
			original := writeCoreFixture(t, external, cfg)
			paths.ExistingConfigs = []string{external}
			cfg.Token = "stale-test-token"
			cfg.NodeName = "桌面主机"
			cfg.Agents = map[string]config.AgentConfig{"claude": {Bin: "claude-override"}}
			cfg.Plugins = []config.PluginConfig{{Name: "docker", Command: "docker"}}
			prefs := host.DesktopConfig{SchemaVersion: 1, Mode: host.Host, Onboarded: true, LocalWorker: worker}
			if err := paths.Save(cfg, prefs); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(paths.Desktop)
			if err != nil {
				t.Fatal(err)
			}
			s := New(paths, nil)
			t.Cleanup(s.Close)
			snap := waitConnected(t, s)
			if snap.Prefs.Mode != host.Host || snap.Prefs.LocalWorker != worker || !snap.Runtime.HubRunning ||
				!snap.Runtime.ExternalHub || snap.Runtime.WorkerRunning != worker || snap.NodeName != cfg.NodeName ||
				snap.ListenAddr != cfg.ListenAddr || snap.Settings.WorkspaceRoot != cfg.WorkspaceRoot ||
				snap.Settings.Agents["claude"].Bin != "claude-override" {
				t.Fatalf("unexpected effective runtime: %+v", snap)
			}
			assertFileBytes(t, paths.Desktop, raw)
			s.RestartLocal()
			restarted := waitConnected(t, s)
			if !restarted.Runtime.ExternalHub || restarted.Runtime.WorkerRunning != worker {
				t.Fatalf("restart changed the external runtime: %+v", restarted.Runtime)
			}
			settings := restarted.Settings
			settings.NodeName = "已更新设备名"
			s.SaveSettings(FullSettings{CoreSettings: settings})
			saved := waitConnected(t, s)
			if !saved.Runtime.ExternalHub || saved.NodeName != settings.NodeName || saved.HubName != snap.HubName {
				t.Fatalf("settings changed the external Hub identity: %+v", saved)
			}
			if worker {
				s.ApplyPlugins(map[string]bool{"docker": true})
				updated := waitSnapshot(t, s, func(s AppSnapshot) bool {
					node, _ := s.LocalNode()
					return !s.Busy && (s.Notice.Error || node.Online && strings.Contains(strings.Join(node.Plugins, ","), "docker"))
				})
				if updated.Notice.Error || updated.Prefs.Mode != host.Host || !updated.Runtime.ExternalHub {
					t.Fatalf("plugin reload changed the external runtime: %+v", updated)
				}
			}
			assertFileBytes(t, external, original)
		})
	}
}

func testConfigPaths(t *testing.T) host.Paths {
	t.Helper()
	paths, err := host.ConfigPaths(filepath.Join(t.TempDir(), "banyan.json"))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func testExistingHub(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Defaults()
	dir := t.TempDir()
	cfg.Token = "existing-test-token"
	cfg.DataDir, cfg.WorkspaceRoot = filepath.Join(dir, "data"), filepath.Join(dir, "workspace")
	mesh, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mesh.Close)
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	cfg.HubURL, cfg.ListenAddr = server.URL, server.Listener.Addr().String()
	return cfg
}

func writeCoreFixture(t *testing.T, path string, cfg config.Config) []byte {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return raw
}

func assertFileBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, want) {
		t.Fatalf("configuration file changed: %s (%v)", path, err)
	}
}

func assertDesktopConfig(t *testing.T, paths host.Paths, address, token string, mode host.Mode) {
	t.Helper()
	core, prefs, err := paths.Load()
	dir := filepath.Dir(paths.Core)
	if err != nil || core.HubURL != address || core.Token != token || !prefs.Onboarded || prefs.Mode != mode ||
		core.DataDir != filepath.Join(dir, "data") || core.WorkspaceRoot != filepath.Join(dir, "workspace") {
		t.Fatalf("unexpected saved desktop configuration: %+v, %v", prefs, err)
	}
}

func assertOnboarding(t *testing.T, snap AppSnapshot) {
	t.Helper()
	if snap.Prefs.Onboarded || snap.Connection != Disconnected || snap.LoadFailed || snap.Notice.Error || snap.ConnectionError != "" {
		t.Fatalf("expected onboarding without an error: %+v", snap)
	}
}

func waitConnected(t *testing.T, s *AppStore) AppSnapshot {
	t.Helper()
	snap := waitSnapshot(t, s, func(s AppSnapshot) bool {
		return !s.Busy && (s.Connection == Connected || s.Notice.Error)
	})
	if snap.Connection != Connected || snap.Notice.Error {
		t.Fatalf("connection failed: %+v", snap)
	}
	return snap
}

func waitSnapshot(t *testing.T, s *AppStore, matches func(AppSnapshot) bool) AppSnapshot {
	t.Helper()
	timeout := time.NewTimer(10 * time.Second)
	defer timeout.Stop()
	for {
		snap := s.Snapshot()
		if matches(snap) {
			return snap
		}
		select {
		case <-s.Changes():
		case <-timeout.C:
			t.Fatalf("timed out waiting for state: %+v", s.Snapshot())
		}
	}
}

func TestPollRespectsWindowVisibilityAndViewInterest(t *testing.T) {
	var statusCalls, sshCalls, sessionsCalls, jobsCalls, workflowsCalls, routerCalls, watchdogCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		statusCalls.Add(1)
		_ = json.NewEncoder(w).Encode(hub.Status{HubName: "test"})
	})
	mux.HandleFunc("GET /api/ssh-hosts", func(w http.ResponseWriter, r *http.Request) {
		sshCalls.Add(1)
		_ = json.NewEncoder(w).Encode(client.SSHHostsResponse{})
	})
	mux.HandleFunc("GET /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		sessionsCalls.Add(1)
		_, _ = w.Write([]byte("[]"))
	})
	mux.HandleFunc("GET /api/jobs", func(w http.ResponseWriter, r *http.Request) {
		jobsCalls.Add(1)
		_, _ = w.Write([]byte("[]"))
	})
	mux.HandleFunc("GET /api/workflows", func(w http.ResponseWriter, r *http.Request) {
		workflowsCalls.Add(1)
		_, _ = w.Write([]byte("[]"))
	})
	mux.HandleFunc("GET /api/watchdog", func(w http.ResponseWriter, r *http.Request) {
		watchdogCalls.Add(1)
		_ = json.NewEncoder(w).Encode(protocol.WatchdogStatus{})
	})
	mux.HandleFunc("GET /api/router", func(w http.ResponseWriter, r *http.Request) {
		routerCalls.Add(1)
		_ = json.NewEncoder(w).Encode(protocol.RouterStatus{})
	})
	mux.HandleFunc("GET /api/router/threads", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("[]")) })
	mux.HandleFunc("GET /api/triggers", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("[]")) })
	server := httptest.NewServer(mux)
	defer server.Close()
	api, err := client.New(server.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &AppStore{
		api: api, ctx: ctx, cancel: cancel, windowVisible: true,
		changes: make(chan struct{}, 1), wake: make(chan struct{}, 1), visibilityChanged: make(chan struct{}, 1),
		snap: AppSnapshot{Prefs: host.DesktopConfig{Mode: host.Control}, Connection: Connected, TaskViewMode: TaskViewSessions},
	}
	t.Cleanup(func() { cancel(); s.wg.Wait() })

	s.SetWindowVisible(false)
	s.poll()
	if statusCalls.Load() != 1 || watchdogCalls.Load() != 1 || sshCalls.Load() != 0 || sessionsCalls.Load() != 0 || jobsCalls.Load() != 0 || routerCalls.Load() != 0 {
		t.Fatalf("hidden poll fetched unexpected endpoints: status=%d watchdog=%d ssh=%d sessions=%d jobs=%d router=%d",
			statusCalls.Load(), watchdogCalls.Load(), sshCalls.Load(), sessionsCalls.Load(), jobsCalls.Load(), routerCalls.Load())
	}

	s.SetWindowVisible(true)
	s.SetViewInterest(ViewInterest{OnDevices: true})
	s.poll()
	if sshCalls.Load() != 1 || sessionsCalls.Load() != 0 || jobsCalls.Load() != 0 || routerCalls.Load() != 0 {
		t.Fatalf("devices poll fetched unexpected endpoints: ssh=%d sessions=%d jobs=%d router=%d",
			sshCalls.Load(), sessionsCalls.Load(), jobsCalls.Load(), routerCalls.Load())
	}

	// Opening the router modal triggers an immediate router refresh.
	s.SetViewInterest(ViewInterest{OnDevices: true, RouterOpen: true})
	deadline := time.Now().Add(2 * time.Second)
	for routerCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if routerCalls.Load() != 1 {
		t.Fatalf("opening router dialog did not refresh router: calls=%d", routerCalls.Load())
	}
	s.poll()
	if routerCalls.Load() != 2 || workflowsCalls.Load() != 0 {
		t.Fatalf("router-open devices poll unexpected calls: router=%d workflows=%d", routerCalls.Load(), workflowsCalls.Load())
	}
	s.SetViewInterest(ViewInterest{OnJobs: true})
	s.poll()
	if sessionsCalls.Load() != 1 || sshCalls.Load() != 2 || routerCalls.Load() != 2 {
		t.Fatalf("jobs poll unexpected calls: sessions=%d ssh=%d router=%d", sessionsCalls.Load(), sshCalls.Load(), routerCalls.Load())
	}
}

func TestClusterActionsUseSessionContextAndSaveOffloadPreservesPaused(t *testing.T) {
	var wfCalls, scanCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/workflows", func(w http.ResponseWriter, r *http.Request) {
		wfCalls.Add(1)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"workflow_id":"wf1","status":"dispatched","mode":"relay"}`))
	})
	mux.HandleFunc("POST /api/watchdog/scan", func(w http.ResponseWriter, r *http.Request) {
		scanCalls.Add(1)
		_, _ = w.Write([]byte(`{"enabled":true,"scan_count":1}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	api, err := client.New(server.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &AppStore{
		api: api, ctx: ctx, cancel: cancel, windowVisible: true,
		changes: make(chan struct{}, 1), wake: make(chan struct{}, 1), visibilityChanged: make(chan struct{}, 1),
		streams: liveStreams{events: make(chan struct{}, 1), cadence: make(chan struct{}, 1)},
		snap:    AppSnapshot{Prefs: host.DesktopConfig{Mode: host.Control}, Connection: Connected},
	}
	t.Cleanup(func() { cancel(); s.wg.Wait() })

	// No SSE stream context exists (s.streams.ctx == nil); both actions must still run and finish.
	s.SubmitWorkflow(protocol.WorkflowRequest{Mode: protocol.WorkflowRelay, RepoPath: "repo", Stages: []protocol.WorkflowStageSpec{{Agent: "codex"}}})
	waitSnapshot(t, s, func(snap AppSnapshot) bool { return !snap.Submitting && snap.SelectedWorkflowID == "wf1" })
	s.ScanWatchdog()
	waitSnapshot(t, s, func(snap AppSnapshot) bool { return snap.AdminBusy == "" && snap.Watchdog != nil })
	if wfCalls.Load() != 1 || scanCalls.Load() != 1 {
		t.Fatalf("expected workflow and scan calls without SSE ctx: wf=%d scan=%d", wfCalls.Load(), scanCalls.Load())
	}

	// SaveOffload must preserve live GlobalPaused on a locally hosted Hub.
	paths := testConfigPaths(t)
	core := config.Defaults()
	core.DataDir, core.WorkspaceRoot = t.TempDir(), t.TempDir()
	core.GlobalPaused = false
	if err := paths.SaveCore(core); err != nil {
		t.Fatal(err)
	}
	s2 := &AppStore{
		paths: paths, core: core, ctx: ctx, cancel: cancel,
		changes: make(chan struct{}, 1), wake: make(chan struct{}, 1), visibilityChanged: make(chan struct{}, 1),
		snap: AppSnapshot{Runtime: host.LocalRuntimeStatus{HubRunning: true}, LastSuccess: time.Now(), Paused: true},
	}
	t.Cleanup(func() { s2.wg.Wait() })
	s2.SaveOffload(config.OffloadConfig{Mode: config.OffloadAuto})
	waitSnapshot(t, s2, func(snap AppSnapshot) bool { return !snap.Busy && snap.Notice.Message != "" })
	saved, err := config.Load(paths.Core)
	if err != nil || !saved.GlobalPaused {
		t.Fatalf("SaveOffload cleared GlobalPaused: paused=%v err=%v", saved.GlobalPaused, err)
	}
}
