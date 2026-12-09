package host

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"banyan/desktop/internal/client"
	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
)

func TestRuntimeStartsHTTPSHubAndLocalWorker(t *testing.T) {
	cfg := testCore(t)
	cfg.Token = "test-admin"
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	defer fixture.Close()
	key, err := x509.MarshalPKCS8PrivateKey(fixture.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg.TLSCert, cfg.TLSKey = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	cfg.TLSCA = cfg.TLSCert
	for path, block := range map[string]*pem.Block{
		cfg.TLSCert: {Type: "CERTIFICATE", Bytes: fixture.Certificate().Raw},
		cfg.TLSKey:  {Type: "PRIVATE KEY", Bytes: key},
	} {
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	partial := cfg
	partial.TLSKey = ""
	runtime := NewRuntime(partial, nil)
	if err := runtime.StartAsHub(t.Context(), "TLS Hub", "127.0.0.1:0", false); err == nil {
		runtime.StopLocalServices()
		t.Fatal("incomplete TLS key pair accepted")
	}
	runtime = NewRuntime(cfg, nil)
	t.Cleanup(runtime.StopLocalServices)
	if err := runtime.StartAsHub(t.Context(), "TLS Hub", "127.0.0.1:0", true); err != nil {
		t.Fatal(err)
	}
	active, health := runtime.Config(), runtime.LocalHealth()
	if !strings.HasPrefix(active.HubURL, "https://") || health.HubURL != active.HubURL || !health.HubRunning || !health.WorkerRunning {
		t.Fatalf("unexpected TLS runtime health: %+v", health)
	}
	api, err := client.NewWithTLS(health.HubURL, active.Token, cfg.TLSCA)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, err := api.FetchStatus(t.Context())
		if err != nil || status.HubName != "TLS Hub" {
			t.Fatalf("HTTPS status: %+v, %v", status, err)
		}
		if len(status.Nodes) == 1 && status.Nodes[0].NodeID == cfg.NodeID && status.Nodes[0].Online {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("local worker did not register over WSS")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func testCore(t *testing.T) config.Config {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Defaults()
	cfg.DataDir, cfg.WorkspaceRoot = filepath.Join(dir, "data"), filepath.Join(dir, "work")
	return cfg
}

func TestRuntimePersistsRemoteWorkerConfig(t *testing.T) {
	hubConfig := testCore(t)
	hubConfig.Token = "remote-admin"
	mesh, err := hub.New(hubConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	server := httptest.NewServer(mesh)
	defer server.Close()
	cfg := testCore(t)
	cfg.NodeID, cfg.NodeName = "remote-worker", "原副机"
	cfg.HubURL, cfg.Token = server.URL, hubConfig.Token
	cfg.Offload = config.OffloadConfig{Mode: config.OffloadManual, SyncClientRules: new(false)}
	cfg.Plugins = []config.PluginConfig{{Name: "demo", Command: "demo-tool", Capabilities: []string{"demo"}}}
	paths, err := ConfigPaths(filepath.Join(t.TempDir(), "banyan.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := paths.SaveCore(cfg); err != nil {
		t.Fatal(err)
	}
	runtime := NewRuntime(cfg, nil)
	defer runtime.StopLocalServices()
	var reject atomic.Bool
	applied := make(chan LocalRuntimeStatus, 2)
	runtime.SetWorkerConfigHooks(nil, func(next config.Config) error {
		if reject.Load() {
			return errors.New("配置文件不可写")
		}
		return paths.SaveCore(next)
	}, func(next config.Config) {
		health := runtime.LocalHealth()
		if health.NodeName != next.NodeName {
			t.Errorf("notification preceded runtime update: %+v", health)
		}
		applied <- health
	})
	if err := runtime.JoinAsWorker(t.Context(), cfg.HubURL, cfg.Token, cfg.NodeName, ""); err != nil {
		t.Fatal(err)
	}
	api, _ := client.New(cfg.HubURL, cfg.Token)
	waitConfig := func(name string) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for {
			snapshot, err := api.GetNodeConfig(t.Context(), cfg.NodeID, false)
			if err == nil && snapshot.NodeName == name && snapshot.Writable {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("worker configuration %q unavailable: %+v, %v", name, snapshot, err)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	waitConfig(cfg.NodeName)
	reject.Store(true)
	req := protocol.UpdateNodeConfigRequest{NodeName: new("远程改名"), Plugins: map[string]bool{"demo": true}, MaxConcurrentJobs: new(3)}
	if _, err := api.UpdateNodeConfig(t.Context(), cfg.NodeID, req); err == nil || !strings.Contains(err.Error(), "配置文件不可写") {
		t.Fatalf("save error = %v", err)
	}
	if runtime.Config().NodeName != cfg.NodeName || len(applied) != 0 {
		t.Fatal("failed save changed running configuration")
	}
	settings := SettingsFrom(cfg)
	settings.NodeName = "本机改名"
	if err := runtime.UpdateSettings(t.Context(), settings, paths.SaveCore); err != nil {
		t.Fatal(err)
	}
	waitConfig(settings.NodeName)
	reject.Store(false)
	result, err := api.UpdateNodeConfig(t.Context(), cfg.NodeID, req)
	if err != nil || result.Config == nil || !result.Config.Writable || !result.Changed {
		t.Fatalf("remote update = %+v, %v", result, err)
	}
	persisted, err := config.Load(paths.Core)
	if err != nil || persisted.NodeName != *req.NodeName || persisted.MaxConcurrentJobs != 3 ||
		len(persisted.Plugins) != 1 || !persisted.Plugins[0].Enabled || persisted.Token != cfg.Token ||
		persisted.HubURL != cfg.HubURL || !reflect.DeepEqual(persisted.Offload, cfg.Offload) {
		t.Fatalf("persisted worker config = %+v, %v", persisted, err)
	}
	select {
	case health := <-applied:
		if health.NodeName != *req.NodeName || !health.WorkerRunning {
			t.Fatalf("unexpected notification: %+v", health)
		}
	default:
		t.Fatal("missing applied notification")
	}
}

func TestAgentSettingsRoundTrip(t *testing.T) {
	cfg := testCore(t)
	enabled := true
	cfg.CodexArgs = []string{"--legacy"}
	cfg.Agents = map[string]config.AgentConfig{
		"claude": {Enabled: &enabled, Bin: "claude-tool", Args: []string{"--before"}, Env: map[string]string{"KEEP": "original"},
			SandboxArgs: map[string][]string{"read-only": {"--safe"}}, HealthArgs: []string{"version"}},
		"codex": {Adapter: "codex"},
	}
	settings := SettingsFrom(cfg)
	claude := settings.Agents["claude"]
	*claude.Enabled = false
	claude.Args[0], claude.Env["KEEP"], claude.SandboxArgs["read-only"][0], claude.HealthArgs[0] = "--changed", "changed", "--other", "--version"
	if original := cfg.Agents["claude"]; !*original.Enabled || original.Bin != "claude-tool" || original.Args[0] != "--before" ||
		original.Env["KEEP"] != "original" || original.SandboxArgs["read-only"][0] != "--safe" || original.HealthArgs[0] != "version" {
		t.Fatalf("settings aliased the original configuration: %+v", original)
	}
	if inherited, err := settings.Apply(cfg); err != nil ||
		inherited.EffectiveAgents()["codex"].Bin != cfg.CodexBin || !slices.Equal(inherited.EffectiveAgents()["codex"].Args, cfg.CodexArgs) {
		t.Fatalf("legacy Codex settings were not inherited: %+v, %v", inherited.Agents["codex"], err)
	}
	settings.Agents["codex"] = config.AgentConfig{Bin: "codex-override", Args: []string{}}
	next, err := settings.Apply(cfg)
	if err != nil || next.CodexBin != "codex-override" || next.CodexArgs == nil || len(next.CodexArgs) != 0 {
		t.Fatalf("explicit override did not sync to Codex settings: %q %v, %v", next.CodexBin, next.CodexArgs, err)
	}
	paths, _ := ConfigPaths(filepath.Join(t.TempDir(), "banyan.json"))
	if err := paths.SaveCore(next); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(paths.Core)
	if err != nil || !reflect.DeepEqual(next.Agents, loaded.Agents) {
		t.Fatalf("agents did not round-trip: %+v, %v", loaded.Agents, err)
	}
	*claude.Enabled = true
	claude.Args[0], claude.Env["KEEP"], claude.SandboxArgs["read-only"][0], claude.HealthArgs[0] = "later", "later", "later", "later"
	if !reflect.DeepEqual(next.Agents, loaded.Agents) {
		t.Fatal("applied configuration aliased the input")
	}

	legacy := SettingsFrom(next)
	legacy.Agents = nil
	legacy.CodexBin, legacy.CodexArgs = "codex-legacy-editor", []string{"--updated"}
	updated, err := legacy.Apply(next)
	if effective := updated.EffectiveAgents()["codex"]; err != nil || effective.Bin != legacy.CodexBin ||
		!slices.Equal(effective.Args, legacy.CodexArgs) || !reflect.DeepEqual(updated.Agents["claude"], next.Agents["claude"]) {
		t.Fatalf("legacy settings edit lost agent overrides: %+v, %v", updated.Agents, err)
	}
	legacy.Agents = map[string]config.AgentConfig{}
	if cleared, err := legacy.Apply(updated); err != nil || len(cleared.Agents) != 0 {
		t.Fatalf("explicit empty settings did not clear agents: %+v, %v", cleared.Agents, err)
	}
}

func TestChangingAgentSettingsReloadsWorker(t *testing.T) {
	cfg := testCore(t)
	cfg.Agents = map[string]config.AgentConfig{"claude": {Args: []string{"--before"}}}
	rt := NewRuntime(cfg, log.New(io.Discard, "", 0))
	t.Cleanup(rt.StopLocalServices)
	if err := rt.StartAsHub(t.Context(), cfg.NodeName, "127.0.0.1:0", true); err != nil {
		t.Fatal(err)
	}
	done := rt.workerDone
	save := func(config.Config) error { return nil }
	settings := SettingsFrom(rt.Config())
	if err := rt.UpdateSettings(t.Context(), settings, save); err != nil || rt.workerDone != done {
		t.Fatalf("unchanged agent settings reloaded the worker: %v", err)
	}
	settings.Agents["claude"].Args[0] = "--after"
	if err := rt.UpdateSettings(t.Context(), settings, save); err != nil || rt.workerDone == done ||
		rt.Config().Agents["claude"].Args[0] != "--after" {
		t.Fatalf("changed agent settings did not reload the worker: %v", err)
	}
}

func TestOffloadSettingsUpdateKeepsWorker(t *testing.T) {
	cfg := testCore(t)
	syncRules := true
	cfg.Offload.SyncClientRules = &syncRules
	rt := NewRuntime(cfg, log.New(io.Discard, "", 0))
	t.Cleanup(rt.StopLocalServices)
	if err := rt.StartAsHub(t.Context(), cfg.NodeName, "127.0.0.1:0", true); err != nil {
		t.Fatal(err)
	}
	done := rt.workerDone
	settings := SettingsFrom(cfg)
	cloned := settings.Clone()
	cloned.Offload.Mode = config.OffloadManual
	*cloned.Offload.SyncClientRules = false
	if !settings.Offload.ShouldSyncClientRules() || !cfg.Offload.ShouldSyncClientRules() {
		t.Fatal("changing cloned settings modified the original offload policy")
	}
	next, err := cloned.Apply(cfg)
	if err != nil || !reflect.DeepEqual(next.Offload, cloned.Offload) {
		t.Fatalf("apply offload policy = %+v, %v", next.Offload, err)
	}
	cloned.Offload.Mode = "invalid"
	if _, err := cloned.Apply(cfg); err == nil {
		t.Fatal("Apply accepted an invalid offload policy")
	}
	failure := errors.New("save failed")
	if err := rt.UpdateOffload(next.Offload, func(config.Config) error { return failure }); !errors.Is(err, failure) ||
		rt.workerDone != done || rt.Config().Offload.Mode != cfg.Offload.Mode {
		t.Fatalf("failed save changed runtime state: %v", err)
	}
	if err := rt.UpdateOffload(next.Offload, func(saved config.Config) error {
		if !reflect.DeepEqual(saved.Offload, next.Offload) {
			t.Errorf("persisted policy = %+v", saved.Offload)
		}
		return nil
	}); err != nil || rt.workerDone != done || !reflect.DeepEqual(rt.Config().Offload, next.Offload) {
		t.Fatalf("policy update restarted the worker or lost the update: %v", err)
	}
}

func TestHostLifecycleAndWorkerControls(t *testing.T) {
	cfg := testCore(t)
	host := NewRuntime(cfg, log.New(io.Discard, "", 0))
	t.Cleanup(host.StopLocalServices)
	ctx := t.Context()
	if err := host.StartAsHub(ctx, "工作室", "127.0.0.1:0", true); err != nil {
		t.Fatal(err)
	}
	current := host.Config()
	if current.Token == "" || current.HubURL == "http://127.0.0.1:0" {
		t.Fatalf("invalid effective configuration: %s", current.HubURL)
	}
	status := host.LocalHealth()
	if !status.HubRunning || !status.WorkerRunning || status.Mode != Host {
		t.Fatalf("host not running: %+v", status)
	}
	waitFor := func(online bool) {
		t.Helper()
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, current.HubURL+"/api/status", nil)
			req.Header.Set("Authorization", "Bearer "+current.Token)
			resp, err := (&http.Client{Timeout: time.Second}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			var remote hub.Status
			err = json.NewDecoder(resp.Body).Decode(&remote)
			resp.Body.Close()
			if err != nil || resp.StatusCode != 200 {
				t.Fatalf("cannot fetch status: HTTP %d, %v", resp.StatusCode, err)
			}
			if len(remote.Nodes) == 1 && remote.Nodes[0].Name == "工作室" && remote.Nodes[0].Online == online {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("local worker online did not become %t", online)
	}
	waitFor(true)
	if err := host.SetLocalWorkerEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	waitFor(false)
	if err := host.RestartWorker(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(true)
	host.StopLocalServices()
	if after := host.LocalHealth(); after.HubRunning || after.WorkerRunning {
		t.Fatalf("services still running: %+v", after)
	}
	listener, err := net.Listen("tcp", status.ListenAddr)
	if err != nil {
		t.Fatalf("HTTP listener was not released: %v", err)
	}
	listener.Close()
}

func TestAttachExternalHubLifecycle(t *testing.T) {
	cfg := testCore(t)
	cfg.Token = config.GenerateToken()
	mesh, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mesh.Close)
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	rt := NewRuntime(testCore(t), log.New(io.Discard, "", 0))
	t.Cleanup(rt.StopLocalServices)
	listenAddr := server.Listener.Addr().String()
	if err := rt.AttachExternalHub(t.Context(), server.URL, cfg.Token, "本机执行", " "+listenAddr+" ", true); err != nil {
		t.Fatal(err)
	}
	status := rt.LocalHealth()
	if status.Mode != Host || !status.HubRunning || !status.ExternalHub || !status.WorkerRunning ||
		status.HubURL != server.URL || status.ListenAddr != listenAddr || status.NodeName != "本机执行" ||
		rt.server != nil || len(status.Addresses) == 0 {
		t.Fatalf("unexpected external runtime: %+v", status)
	}
	waitOnline := func(want int) {
		t.Helper()
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			if mesh.OnlineNodeCount() == want {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("expected %d online workers, got %d", want, mesh.OnlineNodeCount())
	}
	waitOnline(1)
	rt.StopLocalServices()
	waitOnline(0)
	if after := rt.LocalHealth(); after.HubRunning || after.WorkerRunning || after.ExternalHub {
		t.Fatalf("desktop runtime still attached: %+v", after)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+cfg.Token)
	response, err := (&http.Client{Timeout: time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("external Hub stopped serving authenticated requests: HTTP %d", response.StatusCode)
	}
}

func TestInvalidAndOccupiedListenAddresses(t *testing.T) {
	instance := NewRuntime(testCore(t), nil)
	t.Cleanup(instance.StopLocalServices)
	if err := instance.StartAsHub(t.Context(), "test", "127.0.0.1", false); err == nil || !strings.Contains(err.Error(), "监听地址") {
		t.Fatalf("invalid address error: %v", err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	addr := listener.Addr().(*net.TCPAddr)
	err = instance.StartAsHub(t.Context(), "test", addr.String(), false)
	var occupied *PortInUseError
	if !errors.As(err, &occupied) || occupied.Port != addr.Port || occupied.Addr != addr.String() ||
		!strings.Contains(err.Error(), "已被占用") {
		t.Fatalf("occupied port error: %v", err)
	}
}

func TestLoopbackHubURL(t *testing.T) {
	for address, want := range map[string]string{
		"0.0.0.0:7788":     "http://127.0.0.1:7788",
		":7788":            "http://127.0.0.1:7788",
		"[::]:7788":        "http://[::1]:7788",
		"[2001:db8::1]:80": "http://[2001:db8::1]:80",
		"127.0.0.1:7788":   "http://127.0.0.1:7788",
		"  hub.local:80  ": "http://hub.local:80",
		"127.0.0.1:0":      "",
		"127.0.0.1:-1":     "",
		"127.0.0.1:65536":  "",
		"localhost:http":   "",
		"localhost":        "",
		"bad host:7788":    "",
		"[bad:host]:7788":  "",
		"":                 "",
	} {
		if got := LoopbackHubURL(address); got != want {
			t.Errorf("LoopbackHubURL(%q) = %q, want %q", address, got, want)
		}
	}
}

func TestConfigPathsImplicitAndExplicit(t *testing.T) {
	dir, home, cwd := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("APPDATA", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Chdir(cwd)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	paths, err := ConfigPaths("")
	if err != nil {
		t.Fatal(err)
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(home, ".banyan", "banyan.json"), filepath.Join(cwd, "banyan.json"), filepath.Join(filepath.Dir(exe), "banyan.json")}
	if !paths.AllowEnv || !slices.Equal(paths.ExistingConfigs, want) ||
		paths.Core != filepath.Join(configDir, "Banyan", "banyan.json") || paths.Desktop != filepath.Join(configDir, "Banyan", "desktop.json") {
		t.Fatalf("unexpected implicit paths: %+v", paths)
	}
	explicit, err := ConfigPaths(paths.Core)
	if err != nil || explicit.AllowEnv || explicit.ExistingConfigs != nil || explicit.Core != paths.Core || explicit.Desktop != paths.Desktop {
		t.Fatalf("unexpected explicit paths: %+v, %v", explicit, err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.Core), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Dir(paths.Core))
	deduped, err := ConfigPaths("")
	if err != nil || !slices.Equal(deduped.ExistingConfigs, []string{want[0], want[2]}) {
		t.Fatalf("implicit paths contain the core path again: %+v, %v", deduped, err)
	}
}

func TestCandidateConfigs(t *testing.T) {
	dir := t.TempDir()
	paths, err := ConfigPaths(filepath.Join(dir, "banyan.json"))
	if err != nil {
		t.Fatal(err)
	}
	if paths.DesktopExists() || len(paths.CandidateConfigs()) != 0 {
		t.Fatal("found configuration files before they were created")
	}
	external := filepath.Join(dir, "cli.json")
	for _, path := range []string{paths.Core, paths.Desktop, external} {
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	paths.ExistingConfigs = []string{dir, paths.Desktop, dir + string(os.PathSeparator) + "." + string(os.PathSeparator) + "banyan.json", external}
	for alias, original := range map[string]string{"core-link.json": paths.Core, "desktop-link.json": paths.Desktop} {
		path := filepath.Join(dir, alias)
		if err := os.Link(original, path); err == nil {
			paths.ExistingConfigs = append(paths.ExistingConfigs, path)
		} else {
			t.Logf("could not create hard link: %v", err)
		}
	}
	if got := paths.CandidateConfigs(); !paths.DesktopExists() || !slices.Equal(got, []string{paths.Core, external}) {
		t.Fatalf("unexpected candidates: %v", got)
	}
}

func TestHostStillServesWhenDiscoveryPortIsOccupied(t *testing.T) {
	blocker, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: hub.DiscoverPort})
	if err != nil {
		t.Skipf("could not reserve UDP discovery port: %v", err)
	}
	defer blocker.Close()
	var logs strings.Builder
	instance := NewRuntime(testCore(t), log.New(&logs, "", 0))
	t.Cleanup(instance.StopLocalServices)
	if err := instance.StartAsHub(t.Context(), "test", "127.0.0.1:0", false); err != nil {
		t.Fatal(err)
	}
	status := instance.LocalHealth()
	if !status.HubRunning || !strings.Contains(logs.String(), "发现应答器启动失败") {
		t.Fatalf("expected running HTTP and a discovery warning: %+v, %s", status, logs.String())
	}
}

func TestDesktopPreferencesNeverContainToken(t *testing.T) {
	paths, err := ConfigPaths(filepath.Join(t.TempDir(), "chosen.json"))
	if err != nil {
		t.Fatal(err)
	}
	core, prefs, err := paths.Load()
	if err != nil {
		t.Fatal(err)
	}
	core.Token = "test-token"
	prefs.Mode, prefs.Onboarded = Control, true
	if err := paths.Save(core, prefs); err != nil {
		t.Fatal(err)
	}
	coreAgain, prefsAgain, err := paths.Load()
	if err != nil || coreAgain.Token != core.Token || prefsAgain != prefs {
		t.Fatalf("configuration did not round-trip: %v", err)
	}
	raw, err := os.ReadFile(paths.Desktop)
	if err != nil || strings.Contains(string(raw), core.Token) || strings.Contains(string(raw), "token") {
		t.Fatalf("desktop preferences contain credentials or could not be read: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(paths.Core)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 for core file: %v, %v", info, err)
		}
	}
	if err := os.WriteFile(paths.Desktop, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := paths.Load(); err == nil {
		t.Fatal("expected malformed file to be reported")
	}
	if _, err := ConfigPaths(paths.Desktop); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected separate file paths: %v", err)
	}
}

func TestPreferencesSaveFailureRestoresCore(t *testing.T) {
	paths, _ := ConfigPaths(filepath.Join(t.TempDir(), "banyan.json"))
	core := testCore(t)
	core.Token = "original"
	if err := paths.SaveCore(core); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(paths.Desktop, 0o700); err != nil {
		t.Fatal(err)
	}
	core.Token = "candidate"
	if err := paths.Save(core, DesktopConfig{SchemaVersion: 1}); err == nil {
		t.Fatal("expected desktop rename failure")
	}
	saved, err := config.Load(paths.Core)
	if err != nil || saved.Token != "original" {
		t.Fatalf("previous core was not restored: %v", err)
	}
}
