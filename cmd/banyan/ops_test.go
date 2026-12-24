package main

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	"banyan/internal/version"
)

func TestOpsVersion(t *testing.T) {
	info := version.Current()
	plain := opsCLI(t, "", nil, 0, "version")
	want := fmt.Sprintf("banyan %s (commit %s, built %s, %s, %s/%s)\n",
		info.Version, info.Commit, info.BuildDate, runtime.Version(), runtime.GOOS, runtime.GOARCH)
	if string(plain) != want {
		t.Fatalf("version = %q, want %q", plain, want)
	}
	data := opsCLI(t, "", nil, 0, "version", "--json")
	var got version.Info
	if err := json.Unmarshal(data, &got); err != nil || got != info || !bytes.HasPrefix(data, []byte("{\n  \"version\"")) {
		t.Fatalf("version JSON = %s (%v), want %+v", data, err, info)
	}
	help := string(opsCLI(t, "", nil, 0, "--help"))
	for _, command := range []string{"init", "hub", "worker", "status", "mcp", "plugin ego-lite", "version", "doctor", "service", "token", "watchdog", "router"} {
		if !strings.Contains(help, command) {
			t.Errorf("help is missing %q: %s", command, help)
		}
	}
}

func TestOpsDoctorHTTPAndTLS(t *testing.T) {
	const token = "ops-override-token-secret"
	const onDisk = "ops-config-token-secret"
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/status" || r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"nodes":[{"online":true},{"online":false},{"online":true}]}`)
	})
	plain := httptest.NewServer(handler)
	t.Cleanup(plain.Close)
	secure := httptest.NewTLSServer(handler)
	t.Cleanup(secure.Close)
	caPath := filepath.Join(t.TempDir(), "doctor-ca.pem")
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: secure.Certificate().Raw})
	if err := os.WriteFile(caPath, certificate, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Defaults()
	cfg.Role = protocol.Runner
	cfg.HubURL, cfg.Token, cfg.TLSCA = plain.URL, onDisk, caPath+".missing"
	cfg.CodexBin = "banyan-test-unavailable-codex-8b17"
	cfg.Agents = map[string]config.AgentConfig{
		"ready-fixture":    {Adapter: "custom", Bin: "git"},
		"disabled-fixture": {Adapter: "custom", Bin: "git", Enabled: new(false)},
	}
	cfg.Plugins = []config.PluginConfig{
		{Name: "built-in", Enabled: true, Command: "@self", GUIExclusive: true},
		{Name: "external", Enabled: true, Command: "git"},
		{Name: "disabled", Command: cfg.CodexBin},
	}
	configPath := opsConfig(t, cfg)
	for _, test := range []struct {
		name, hubURL, ca string
	}{
		{"http", "ws" + strings.TrimPrefix(plain.URL, "http") + "/ws/worker", caPath},
		{"tls", secure.URL + "/", caPath},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := opsCLI(t, "", nil, 0, "doctor", "--json", "--config", configPath,
				"--hub-url", test.hubURL, "--token", token, "--tls-ca", test.ca)
			checks := opsChecks(t, data, token, onDisk)
			for name, status := range map[string]string{
				"runtime": "pass", "config": "pass", "git": "pass", "codex": "warn", "agents": "pass", "plugins": "pass", "hub": "pass",
			} {
				if checks[name].Status != status {
					t.Errorf("%s = %+v, want %s", name, checks[name], status)
				}
			}
			desktop := checks["desktop"]
			if desktop.Status != "pass" && (desktop.Status != "warn" || !strings.Contains(desktop.Detail, "require an unlocked desktop")) {
				t.Errorf("desktop = %+v", desktop)
			}
			if got := checks["hub"].Detail; !strings.Contains(got, " ms, 2 online nodes") {
				t.Errorf("hub detail = %q", got)
			}
			if got := checks["plugins"].Detail; !strings.Contains(got, "built-in:") || !strings.Contains(got, "external:") || strings.Contains(got, "disabled") {
				t.Errorf("plugin detail = %q", got)
			}
			if got := checks["agents"].Detail; !strings.Contains(got, "ready-fixture (auth unknown)") || strings.Contains(got, "disabled-fixture") {
				t.Errorf("agent detail = %q", got)
			}
		})
	}
	data := opsCLI(t, "", nil, 1, "doctor", "--json", "--config", configPath,
		"--hub-url", secure.URL, "--token", token, "--tls-ca", filepath.Join(t.TempDir(), token+".pem"))
	checks := opsChecks(t, data, token, onDisk)
	if result := checks["hub"]; result.Status != "fail" || !strings.Contains(result.Detail, "read TLS CA") || !strings.Contains(result.Detail, "[redacted]") {
		t.Errorf("invalid CA = %+v", result)
	}
}

func TestDoctorAgentsWarnsWhenOptionalCLIsAreMissing(t *testing.T) {
	cfg := config.Defaults()
	cfg.Agents = cfg.EffectiveAgents()
	for name, settings := range cfg.Agents {
		settings.Bin = filepath.Join(t.TempDir(), name)
		cfg.Agents[name] = settings
	}
	if check := doctorAgents(cfg); check.Name != "agents" || check.Status != "warn" {
		t.Fatalf("missing optional agents = %+v", check)
	}
}

func TestOpsDoctorFailuresAndSkippedChecks(t *testing.T) {
	const token = "ops-unauthorized-token-secret"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, token, http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)
	cfg := config.Defaults()
	cfg.HubURL, cfg.Token = server.URL, token
	cfg.Plugins = []config.PluginConfig{{Name: "missing", Enabled: true, Command: "banyan-test-unavailable-plugin-3395"}}
	data := opsCLI(t, "", nil, 1, "doctor", "--json", "--config", opsConfig(t, cfg))
	checks := opsChecks(t, data, token)
	if got := checks["hub"]; got.Status != "fail" || !strings.Contains(got.Detail, "HTTP 401") {
		t.Errorf("unauthorized hub = %+v", got)
	}
	if got := checks["plugins"]; got.Status != "fail" || !strings.Contains(got.Detail, cfg.Plugins[0].Command) {
		t.Errorf("missing plugin = %+v", got)
	}

	dir := t.TempDir()
	data = opsCLI(t, dir, nil, 0, "doctor", "--json")
	checks = opsChecks(t, data)
	if checks["config"].Status != "warn" || checks["hub"] != (doctorCheck{"hub", "warn", "skipped hub check: no token configured"}) {
		t.Errorf("missing default config and token = %+v, %+v", checks["config"], checks["hub"])
	}
	human := string(opsCLI(t, dir, []string{"PATH=" + dir}, 1, "doctor"))
	for _, row := range []string{"[PASS] runtime", "[WARN] config", "[FAIL] git"} {
		if !strings.Contains(human, row) {
			t.Errorf("missing diagnostic row %q in %q", row, human)
		}
	}

	badPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badPath, []byte(`{"token":`), 0o600); err != nil {
		t.Fatal(err)
	}
	data = opsCLI(t, dir, nil, 1, "doctor", "--json", "--config", badPath)
	if got := opsChecks(t, data)["config"]; got.Status != "fail" || !strings.Contains(got.Detail, "parse") {
		t.Errorf("malformed config = %+v", got)
	}
}

func TestOpsServiceRender(t *testing.T) {
	t.Run("linux", func(t *testing.T) {
		data := opsCLI(t, "", nil, 0, "service", "render", "--role", "worker", "--os", "linux",
			"--binary", `/opt/Banyan & "tools" %n/banyan`, "--config", `/srv/Worker %h/it's config.json`)
		for _, fragment := range []string{
			"[Unit]", "[Service]", "Type=simple", "WorkingDirectory=/srv/Worker %%h\n",
			`ExecStart="/opt/Banyan & \"tools\" %%n/banyan" worker --config "/srv/Worker %%h/it's config.json"`,
			"Restart=on-failure", "RestartSec=3", "[Install]", "WantedBy=default.target",
		} {
			if !bytes.Contains(data, []byte(fragment)) {
				t.Errorf("missing %q in %s", fragment, data)
			}
		}
		data = opsCLI(t, "", nil, 0, "service", "render", "--role", "hub", "--os", "linux",
			"--binary", "/opt/banyan", "--config", `/srv/${USER}/banyan.json`)
		if !bytes.Contains(data, []byte(`ExecStart=":/opt/banyan" hub --config "/srv/${USER}/banyan.json"`)) {
			t.Errorf("systemd environment expansion is not disabled: %s", data)
		}
	})
	t.Run("windows", func(t *testing.T) {
		data := opsCLI(t, "", nil, 0, "service", "render", "--role", "worker", "--os", "windows",
			"--name", "Custom.Worker-1", "--binary", `C:\Banyan's tools\banyan.exe`, "--config", `C:\Banyan's config\banyan.json`)
		for _, fragment := range []string{
			`New-ScheduledTaskAction -Execute 'C:\Banyan''s tools\banyan.exe' -Argument 'worker --config "C:\Banyan''s config\banyan.json"' -WorkingDirectory 'C:\Banyan''s config'`,
			"New-ScheduledTaskTrigger -AtLogOn -User $user", "New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive",
			"Register-ScheduledTask -TaskName 'Custom.Worker-1'",
		} {
			if !bytes.Contains(data, []byte(fragment)) {
				t.Errorf("missing %q in %s", fragment, data)
			}
		}
		if got := windowsArgument(`C:\with "quotes"\`); got != `"C:\with \"quotes\"\\"` {
			t.Errorf("Windows argument = %q", got)
		}
	})
	t.Run("darwin", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "me & co")
		binary := `/opt/Banyan & <tools>/my "banyan"`
		configPath := `/srv/Banyan's <config>/cfg & state.json`
		data := opsCLI(t, "", []string{"HOME=" + home, "USERPROFILE=" + home}, 0,
			"service", "render", "--role", "hub", "--os", "darwin", "--binary", binary, "--config", configPath)
		var plist struct {
			XMLName xml.Name `xml:"plist"`
			Dict    struct {
				Keys    []string   `xml:"key"`
				Strings []string   `xml:"string"`
				Args    []string   `xml:"array>string"`
				True    []struct{} `xml:"true"`
			} `xml:"dict"`
		}
		if err := xml.Unmarshal(data, &plist); err != nil {
			t.Fatalf("invalid plist: %v\n%s", err, data)
		}
		if got, want := plist.Dict.Args, []string{binary, "hub", "--config", configPath}; !reflect.DeepEqual(got, want) {
			t.Errorf("plist arguments = %q, want %q", got, want)
		}
		if got, want := plist.Dict.Strings, []string{"io.banyan.banyan-hub", `/srv/Banyan's <config>`, filepath.ToSlash(filepath.Join(home, "Library", "Logs", "banyan-hub.log"))}; !reflect.DeepEqual(got, want) {
			t.Errorf("plist strings = %q, want %q", got, want)
		}
		if got, want := plist.Dict.Keys, []string{"Label", "ProgramArguments", "WorkingDirectory", "RunAtLoad", "KeepAlive", "StandardErrorPath"}; !reflect.DeepEqual(got, want) || len(plist.Dict.True) != 2 {
			t.Errorf("plist keys = %q, boolean count = %d", got, len(plist.Dict.True))
		}
	})
}

func TestOpsServiceValidationAndDryRun(t *testing.T) {
	for _, args := range [][]string{
		{"render", "--role", "server"}, {"render"}, {"render", "--role", "hub", "--os", "freebsd"},
		{"render", "--role", "hub", "--name", "../escape"}, {"render", "--role", "hub", "--name", strings.Repeat("x", 65)},
		{"install", "--dry-run"}, {"uninstall", "--dry-run"}, {"uninstall", "--dry-run", "--name", "-bad"},
	} {
		opsCLI(t, "", nil, 1, append([]string{"service"}, args...)...)
	}
	home := t.TempDir()
	env := []string{"HOME=" + home, "USERPROFILE=" + home, "PATH=" + home}
	const name = "Ops.Dry-Run"
	install := string(opsCLI(t, home, env, 0, "service", "install", "--dry-run", "--role", "worker", "--name", name))
	uninstall := string(opsCLI(t, home, env, 0, "service", "uninstall", "--dry-run", "--name", name))
	var common, add, remove []string
	switch runtime.GOOS {
	case "linux":
		common = []string{strconv.Quote(filepath.Join(home, ".config", "systemd", "user", name+".service")), `"systemctl" "--user" "daemon-reload"`}
		add = []string{"Write ", "ExecStart=", `"enable" "--now"`}
		remove = []string{"Remove ", `"disable" "--now"`}
	case "windows":
		common = []string{strconv.Quote(`\` + name), `"powershell.exe" "-NoProfile" "-NonInteractive" "-EncodedCommand"`}
		add = []string{"Register-ScheduledTask -TaskName '" + name + "'", "-LogonType Interactive"}
		remove = []string{"Unregister-ScheduledTask -TaskName '" + name + "' -Confirm:$false"}
	case "darwin":
		common = []string{strconv.Quote(filepath.Join(home, "Library", "LaunchAgents", "io.banyan."+name+".plist"))}
		add = []string{"Write ", `<plist version="1.0">`, `"launchctl" "load" "-w"`}
		remove = []string{"Remove ", `"launchctl" "unload" "-w"`}
	}
	for _, part := range append(common, add...) {
		if !strings.Contains(install, part) {
			t.Errorf("install plan is missing %q: %s", part, install)
		}
	}
	for _, part := range append(common, remove...) {
		if !strings.Contains(uninstall, part) {
			t.Errorf("uninstall plan is missing %q: %s", part, uninstall)
		}
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatalf("dry-run changed temporary home: %v (%v)", entries, err)
	}
}

func opsCLI(t *testing.T, dir string, env []string, wantCode int, args ...string) []byte {
	t.Helper()
	cmd := cliProcess(t, args)
	cmd.Dir = dir
	cmd.Env = append(cmd.Env, env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	code := 0
	if err != nil {
		var failure *exec.ExitError
		if !errors.As(err, &failure) {
			t.Fatalf("%s could not run: %v", args[0], err)
		}
		code = failure.ExitCode()
	}
	if code != wantCode {
		t.Fatalf("%s exited %d, want %d\nstdout: %s\nstderr: %s", args[0], code, wantCode, output, &stderr)
	}
	return output
}

func opsConfig(t *testing.T, cfg config.Config) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ops.json")
	if err := cfg.SaveNew(path); err != nil {
		t.Fatal(err)
	}
	return path
}

func opsChecks(t *testing.T, data []byte, tokens ...string) map[string]doctorCheck {
	t.Helper()
	for _, token := range tokens {
		if bytes.Contains(data, []byte(token)) {
			t.Fatal("doctor output leaked a bearer token")
		}
	}
	var checks []doctorCheck
	if err := json.Unmarshal(data, &checks); err != nil {
		t.Fatalf("decode doctor checks: %v", err)
	}
	byName := make(map[string]doctorCheck, len(checks))
	for _, check := range checks {
		if _, exists := byName[check.Name]; exists {
			t.Fatalf("duplicate doctor check %q", check.Name)
		}
		byName[check.Name] = check
	}
	want := []string{"runtime", "config", "desktop", "git", "codex", "agents", "plugins", "hub", "tls", "watchdog", "router"}
	if len(byName) != len(want) {
		t.Fatalf("got %d doctor checks, want %d: %s", len(byName), len(want), data)
	}
	for _, name := range want {
		if _, exists := byName[name]; !exists {
			t.Errorf("missing doctor check %q", name)
		}
	}
	return byName
}

func TestPrintWatchdogAndTokenListColumns(t *testing.T) {
	var wdBuf bytes.Buffer
	resolvedAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	if err := printWatchdogStatus(&wdBuf, protocol.WatchdogStatus{
		Enabled: true,
		Alerts: []protocol.WatchdogAlert{
			{AlertID: "a1", JobID: "j1", Kind: protocol.WatchdogStalled, Detail: "active"},
			{AlertID: "a2", JobID: "j2", Kind: protocol.WatchdogNodeOffline, Detail: "recovered", ResolvedAt: resolvedAt},
		},
	}); err != nil {
		t.Fatal(err)
	}
	wdOut := wdBuf.String()
	if !strings.Contains(wdOut, "Alerts: 2 (1 unacknowledged)") || !strings.Contains(wdOut, "Resolved") {
		t.Fatalf("unexpected watchdog output:\n%s", wdOut)
	}

	var tokBuf bytes.Buffer
	if err := printTokenList(&tokBuf, []hub.TokenInfo{
		{NodeID: "static-1", Source: "config"},
		{NodeID: "op-1", Source: "store", Access: hub.Access{Scope: "operator", Target: "runner-a"}, CreatedAt: resolvedAt},
	}); err != nil {
		t.Fatal(err)
	}
	tokOut := tokBuf.String()
	for _, want := range []string{"Scope", "Target", "operator", "runner-a", "-"} {
		if !strings.Contains(tokOut, want) {
			t.Fatalf("token list missing %q:\n%s", want, tokOut)
		}
	}
}
