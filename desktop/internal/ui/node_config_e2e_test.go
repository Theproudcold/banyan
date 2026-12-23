package ui

import (
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"banyan/desktop/internal/client"
	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/internal/config"
	"banyan/internal/protocol"
	native "github.com/egoist/mygo/ui"
)

func TestDesktopNodeConfigE2E(t *testing.T) {
	// Exercise the real Hub, Worker and persistence hooks without starting
	// programs installed on the runner (notably docker info and adb devices).
	toolHome := t.TempDir()
	for _, key := range []string{"PATH", "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA"} {
		t.Setenv(key, toolHome)
	}
	const (
		workerID     = "desktop-config-worker"
		originalName = "E2E 副机"
		updatedName  = "E2E 更新后的副机"
		plugin       = "chrome-devtools"
		updatedJobs  = 4
		updatedCPU   = 72.0
		claudeBin    = "e2e-claude"
		claudeArg    = "--e2e"
	)
	newInstance := func() (host.Paths, config.Config) {
		t.Helper()
		dir := t.TempDir()
		paths, err := host.ConfigPaths(filepath.Join(dir, "banyan.json"))
		if err != nil {
			t.Fatal(err)
		}
		cfg := config.Defaults()
		cfg.DataDir, cfg.WorkspaceRoot = filepath.Join(dir, "data"), filepath.Join(dir, "workspace")
		return paths, cfg
	}
	startStore := func(paths host.Paths) *state.AppStore {
		t.Helper()
		// The regular desktop startup owns the Runtime and installs its persistence hooks.
		store := state.New(paths, nil)
		t.Cleanup(store.Close)
		return store
	}
	mainPaths, mainCfg := newInstance()
	mainCfg.ListenAddr, mainCfg.Token = "127.0.0.1:0", "desktop-config-e2e-admin"
	mainCfg.NodeID, mainCfg.NodeName = "desktop-config-host", "E2E 主机"
	if err := mainPaths.Save(mainCfg, host.DesktopConfig{SchemaVersion: 1, Mode: host.Host, Onboarded: true}); err != nil {
		t.Fatal(err)
	}
	main := startStore(mainPaths)
	awaitSnapshot(t, main, func(s state.AppSnapshot) bool {
		return s.Prefs.Mode == host.Host && s.Runtime.HubRunning && s.Connection == state.Connected && !s.Busy
	})
	admin, err := client.New(main.Snapshot().HubURL, mainCfg.Token)
	if err != nil {
		t.Fatal(err)
	}
	credential, err := admin.IssueToken(t.Context(), workerID)
	if err != nil {
		t.Fatal(err)
	}

	workerPaths, workerCfg := newInstance()
	workerCfg.HubURL, workerCfg.Token = main.Snapshot().HubURL, credential.Token
	workerCfg.NodeID, workerCfg.NodeName, workerCfg.Role = workerID, originalName, protocol.Runner
	workerCfg.MaxConcurrentJobs = 1
	workerCfg.Plugins = []config.PluginConfig{{Name: plugin, Command: "docker", Capabilities: []string{plugin}}}
	workerCfg.Offload = config.OffloadConfig{
		Mode: config.OffloadManual, CustomRules: "E2E worker rules", SyncClientRules: new(false),
	}
	if err := workerPaths.Save(workerCfg, host.DesktopConfig{
		SchemaVersion: 1, Mode: host.Worker, Onboarded: true, LocalWorker: true,
	}); err != nil {
		t.Fatal(err)
	}
	worker := startStore(workerPaths)
	workerReady := func(s state.AppSnapshot) bool {
		node, ok := s.LocalNode()
		return s.WorkerOnly && s.Prefs.Mode == host.Worker && s.Runtime.WorkerRunning &&
			s.Connection == state.Connected && ok && node.Online
	}
	awaitSnapshot(t, worker, workerReady)
	workerBefore := worker.Snapshot()
	findWorker := func(s state.AppSnapshot) state.Node {
		for _, node := range s.Nodes {
			if node.ID == workerID {
				return node
			}
		}
		return state.Node{}
	}
	awaitSnapshot(t, main, func(s state.AppSnapshot) bool { return findWorker(s).Online })
	if node := findWorker(main.Snapshot()); node.Name != originalName || slices.Contains(node.Plugins, plugin) {
		t.Fatalf("initial host device list: %+v", node)
	}

	app := New(main, nil, nil)
	tester := native.NewTester(func(c *native.Context) {
		c.SetTheme(app.nativeTheme(false))
		app.shell(c, main.Snapshot())
		app.confirmDialog(c)
	}, 1100, 1000)
	awaitConfig := func(revision uint64) *protocol.NodeConfigSnapshot {
		t.Helper()
		if pending := main.Snapshot().NodeConfig; pending.NodeID != workerID || (!pending.Loading && !pending.Saving && pending.Revision <= revision && pending.Error == "") {
			t.Fatalf("no configuration request for %s: %+v", workerID, pending)
		}
		awaitSnapshot(t, main, func(s state.AppSnapshot) bool {
			return s.NodeConfig.Revision > revision || s.NodeConfig.Error != ""
		})
		remote := main.Snapshot().NodeConfig
		if remote.Error != "" || remote.Snapshot == nil || remote.Snapshot.NodeID != workerID || !remote.Snapshot.Writable {
			t.Fatalf("host node configuration: %+v", remote)
		}
		return remote.Snapshot
	}
	click(t, tester, originalName)
	click(t, tester, "管理能力")
	initial := awaitConfig(0)
	if initial.NodeName != originalName || initial.MaxConcurrentJobs != 1 ||
		!slices.ContainsFunc(initial.Plugins, func(p protocol.NodePluginSetting) bool { return p.Name == plugin && !p.Enabled }) {
		t.Fatalf("initial dialog configuration: %+v", initial)
	}
	tester.Frame()
	click(t, tester, "启用Chrome DevTools")
	click(t, tester, "Agent")
	clickControl(t, tester, native.RolePopUpButton, "配置 Agent")
	click(t, tester, "claude")
	clickControl(t, tester, native.RolePopUpButton, "启用方式")
	click(t, tester, "禁用")
	clickControl(t, tester, native.RoleTextField, "可执行文件（留空使用默认）")
	tester.Type(claudeBin)
	clickControl(t, tester, native.RoleTextField, "默认参数（每行一项）")
	tester.Type(claudeArg)
	click(t, tester, "执行设置")
	replace := func(label, value string) {
		t.Helper()
		clickControl(t, tester, native.RoleTextField, label)
		tester.Key(native.Cmd, native.KeyA)
		tester.Type(value)
	}
	replace("设备名称", updatedName)
	replace("最大并发任务数（0 表示不限）", "4")
	replace("CPU 保护上限 %", "72")
	saveRevision := main.Snapshot().NodeConfig.Revision
	click(t, tester, "保存并生效")
	saved := awaitConfig(saveRevision)
	assertCard := func(phase string, node state.Node) {
		t.Helper()
		if !node.Online || node.Name != updatedName || !slices.Contains(node.Plugins, plugin) || !slices.Contains(node.Capabilities, plugin) {
			t.Fatalf("%s host device list: %+v", phase, node)
		}
	}
	assertCard("immediately after save", findWorker(main.Snapshot()))
	assertRemote := func(phase string, snap *protocol.NodeConfigSnapshot) {
		t.Helper()
		claude := snap.Agents["claude"]
		if snap.NodeName != updatedName || snap.MaxConcurrentJobs != updatedJobs || snap.WorkstationMaxCPU != updatedCPU ||
			!slices.ContainsFunc(snap.Plugins, func(p protocol.NodePluginSetting) bool { return p.Name == plugin && p.Enabled }) ||
			claude.Enabled == nil || *claude.Enabled || claude.Bin != claudeBin || !slices.Equal(claude.Args, []string{claudeArg}) {
			t.Fatalf("%s remote node configuration: %+v", phase, snap)
		}
	}
	assertRemote("save response", saved)

	assertLocal := func(phase string, snap state.AppSnapshot) {
		t.Helper()
		claude := snap.Settings.Agents["claude"]
		if snap.NodeName != updatedName || snap.Runtime.NodeName != updatedName || snap.Settings.NodeName != updatedName ||
			snap.Settings.MaxConcurrentJobs != updatedJobs || snap.Settings.WorkstationMaxCPU != updatedCPU ||
			!slices.ContainsFunc(snap.Plugins, func(p host.PluginState) bool { return p.Name == plugin && p.Enabled }) ||
			claude.Enabled == nil || *claude.Enabled || claude.Bin != claudeBin || !slices.Equal(claude.Args, []string{claudeArg}) {
			t.Fatalf("%s local configuration: name=%q, settings=%+v, plugins=%+v", phase, snap.NodeName, snap.Settings, snap.Plugins)
		}
	}
	awaitSnapshot(t, worker, func(s state.AppSnapshot) bool { return s.RuntimeConfigRevision > workerBefore.RuntimeConfigRevision })
	assertLocal("live worker", worker.Snapshot())
	persisted, err := config.Load(workerPaths.Core)
	if err != nil {
		t.Fatal(err)
	}
	claude := persisted.Agents["claude"]
	if persisted.NodeName != updatedName || persisted.MaxConcurrentJobs != updatedJobs || persisted.WorkstationMaxCPU != updatedCPU ||
		!slices.ContainsFunc(persisted.Plugins, func(p config.PluginConfig) bool { return p.Name == plugin && p.Enabled }) ||
		claude.Enabled == nil || *claude.Enabled || claude.Bin != claudeBin || !slices.Equal(claude.Args, []string{claudeArg}) {
		t.Fatal("updated worker settings were not saved to banyan.json")
	}
	if persisted.Token != workerCfg.Token || persisted.HubURL != workerCfg.HubURL || !reflect.DeepEqual(persisted.Offload, workerCfg.Offload) {
		t.Fatal("worker token, Hub URL or Offload configuration changed")
	}

	tester.Frame()
	click(t, tester, "关闭")
	requireText(t, tester, updatedName)
	worker.Close()
	awaitSnapshot(t, main, func(s state.AppSnapshot) bool {
		node := findWorker(s)
		return node.ID == workerID && !node.Online
	})
	restarted := startStore(workerPaths)
	awaitSnapshot(t, restarted, workerReady)
	assertLocal("restarted worker", restarted.Snapshot())
	awaitSnapshot(t, main, func(s state.AppSnapshot) bool { return findWorker(s).Online })
	assertCard("after worker restart", findWorker(main.Snapshot()))
	tester.Frame()
	restartRevision := main.Snapshot().NodeConfig.Revision
	click(t, tester, updatedName)
	click(t, tester, "管理能力")
	assertRemote("after worker restart", awaitConfig(restartRevision))
}
