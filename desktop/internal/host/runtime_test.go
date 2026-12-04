package host

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/hub"
)

func testCore(t *testing.T) config.Config {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Defaults()
	cfg.DataDir, cfg.WorkspaceRoot = filepath.Join(dir, "data"), filepath.Join(dir, "work")
	return cfg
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
