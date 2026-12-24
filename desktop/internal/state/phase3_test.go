package state

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"banyan/desktop/internal/client"
	"banyan/desktop/internal/host"
	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/mcp"
	"banyan/internal/protocol"
)

func TestWindowVisibilityPollSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := &AppStore{ctx: ctx, windowVisible: true, wake: make(chan struct{}, 1), visibilityChanged: make(chan struct{}, 1)}
		polled := make(chan time.Time, 8)
		base := time.Now()
		go s.pollLoop(func() { polled <- time.Now() })
		expect := func(elapsed time.Duration) {
			t.Helper()
			synctest.Wait()
			select {
			case at := <-polled:
				if got := at.Sub(base); got != elapsed {
					t.Fatalf("poll at %v, want %v", got, elapsed)
				}
			default:
				t.Fatalf("no poll at %v", elapsed)
			}
		}
		expectIdle := func() {
			t.Helper()
			synctest.Wait()
			select {
			case at := <-polled:
				t.Fatalf("unexpected poll at %v", at.Sub(base))
			default:
			}
		}
		expectIdle()
		time.Sleep(2 * time.Second)
		expect(2 * time.Second)
		s.SetWindowVisible(false)
		expectIdle()
		time.Sleep(9 * time.Second)
		expectIdle()
		time.Sleep(time.Second)
		expect(12 * time.Second)
		time.Sleep(time.Second)
		s.SetWindowVisible(true)
		expect(13 * time.Second)
		s.SetWindowVisible(true)
		expectIdle()
		time.Sleep(2 * time.Second)
		expect(15 * time.Second)
	})
}

func TestPollReportsExpiredCredentialUntilConnected(t *testing.T) {
	s := &AppStore{snap: AppSnapshot{HubURL: "http://127.0.0.1:7788", NodeName: "设备"}}
	apply := func(err error) AppSnapshot {
		s.applyPoll(0, hub.Status{}, err, client.JobPage{}, nil, host.LocalRuntimeStatus{})
		return s.Snapshot()
	}
	initial := apply(&client.HTTPError{Status: http.StatusServiceUnavailable, Message: "设备离线"})
	if initial.AuthFailed {
		t.Fatal("service outage was treated as an expired credential")
	}
	failed := apply(&client.HTTPError{Status: http.StatusUnauthorized, Message: "凭据失效"})
	if !failed.AuthFailed || failed.Connection != Disconnected || failed.NodeName != "设备" || failed.HubURL != initial.HubURL {
		t.Fatalf("reconnect details missing: %+v", failed)
	}
	if !apply(&client.HTTPError{Status: http.StatusTooManyRequests, Message: "请稍后重试"}).AuthFailed {
		t.Fatal("rate limiting hid the reconnect action")
	}
	if connected := apply(nil); connected.AuthFailed || connected.Connection != Connected {
		t.Fatalf("authentication failure survived a successful poll: %+v", connected)
	}
}

func TestWindowSaveAfterRunningConfigAction(t *testing.T) {
	paths := testConfigPaths(t)
	core := config.Defaults()
	original := writeCoreFixture(t, paths.Core, core)
	s := New(paths, nil)
	t.Cleanup(s.Close)
	waitSnapshot(t, s, func(s AppSnapshot) bool { return s.Ready && !s.Busy })
	started, release := make(chan struct{}), make(chan struct{})
	s.run(func() error {
		prefs := s.Snapshot().Prefs
		close(started)
		<-release
		prefs.CloseToTray = false
		if err := paths.SaveDesktop(prefs); err != nil {
			return err
		}
		s.mu.Lock()
		s.snap.Prefs = prefs
		s.mu.Unlock()
		return nil
	})
	<-started
	s.SetWindowBounds(host.WindowBounds{Width: 900, Height: 620})
	latest := host.WindowBounds{X: -40, Y: 90, Width: 1200, Height: 800, Maximized: true}
	s.SetWindowBounds(latest)
	close(release)
	s.Close()
	got, err := paths.LoadDesktop()
	if err != nil || got.Window != latest || got.CloseToTray || got.SchemaVersion != 1 {
		t.Fatalf("latest settings and window did not survive shutdown: %+v, %v", got, err)
	}
	assertFileBytes(t, paths.Core, original)
}

func TestThemeSaveWhileDesktopPreferencesAreBusy(t *testing.T) {
	paths := testConfigPaths(t)
	original := writeCoreFixture(t, paths.Core, config.Defaults())
	s := New(paths, nil)
	t.Cleanup(s.Close)
	waitSnapshot(t, s, func(s AppSnapshot) bool { return s.Ready && !s.Busy })
	started, release := make(chan struct{}), make(chan struct{})
	s.SaveDesktopPrefs(true, true, false, func(bool) error {
		close(started)
		<-release
		return nil
	})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	<-started
	s.mu.RLock()
	response := s.responseRevision
	s.mu.RUnlock()
	s.SetTheme(host.ThemeLight)
	s.SetTheme(host.ThemeDark)
	s.mu.RLock()
	unchangedResponse := s.responseRevision == response
	s.mu.RUnlock()
	if snap := s.Snapshot(); snap.Prefs.Theme != host.ThemeDark || !snap.Busy || !unchangedResponse {
		t.Fatalf("theme should apply immediately without affecting the running operation: theme=%q, busy=%v, poll revision unchanged=%v",
			snap.Prefs.Theme, snap.Busy, unchangedResponse)
	}
	revision := s.Snapshot().Revision
	s.SetTheme(host.ThemeDark)
	if s.Snapshot().Revision != revision {
		t.Fatal("setting the current theme published a change")
	}
	bounds := host.WindowBounds{Width: 1160, Height: 820}
	s.SetWindowBounds(bounds)
	close(release)
	released = true
	s.Close()
	if snap := s.Snapshot(); snap.Prefs.Theme != host.ThemeDark {
		t.Fatalf("running operation replaced the chosen theme with %q", snap.Prefs.Theme)
	}
	if prefs, err := paths.LoadDesktop(); err != nil || prefs.Theme != host.ThemeDark || prefs.CloseToTray ||
		!prefs.StartOnLogin || !prefs.StartMinimized || prefs.Window != bounds {
		t.Fatalf("desktop settings did not survive shutdown: %+v, %v", prefs, err)
	}
	assertFileBytes(t, paths.Core, original)
}

func TestWindowSavePreservesBrokenPreferences(t *testing.T) {
	paths := testConfigPaths(t)
	raw := []byte(`{"window":{"width":1160}, invalid`)
	if err := os.WriteFile(paths.Desktop, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(paths, log.New(io.Discard, "", 0))
	t.Cleanup(s.Close)
	waitSnapshot(t, s, func(s AppSnapshot) bool { return s.LoadFailed && !s.Busy })
	s.SetWindowBounds(host.WindowBounds{Width: 900, Height: 620})
	s.Close()
	assertFileBytes(t, paths.Desktop, raw)
}

func TestExportDiagnosticsRedactsLogsAndSnapshot(t *testing.T) {
	const token = `当前<令牌> "quoted" \#%`
	const workerToken = "custom-worker-credential"
	const oldToken = "previous-credential"
	const pairCode = "019374"
	generated := strings.Repeat("a0", 32)
	var original bytes.Buffer
	s := &AppStore{ctx: t.Context(), paths: host.Paths{Core: filepath.Join(t.TempDir(), "banyan.json"), Desktop: "desktop.json"}}
	s.logs.rememberConfig(config.Config{Token: token, WorkerTokens: map[string]string{"worker": workerToken}})
	s.logs.remember(oldToken, pairCode)
	s.logger = log.New(diagnosticWriter{&s.logs, log.New(&original, "", 0)}, "", 0)
	claudeConfig := filepath.Join(filepath.Dir(s.paths.Core), ".claude.json")
	if err := os.WriteFile(claudeConfig, []byte(`{"mcpServers":{"banyan":{"command":"tool","args":[]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s.snap = AppSnapshot{
		Prefs: host.DesktopConfig{Mode: host.Worker}, Connection: Connected,
		Nodes:   []Node{{Online: true, Metrics: protocol.NodeMetrics{ActiveJobs: 2}}},
		Runtime: host.LocalRuntimeStatus{WorkerRunning: true, DesktopWarning: "提示 " + token},
		Doctor: host.DoctorReport{
			Tools: []host.ToolState{{Name: "codex", Status: host.ToolReady, Detail: "third-party-output"}},
			Agents: []protocol.AgentStatus{{Name: "claude", Status: protocol.AgentReady, AuthStatus: protocol.AuthAuthenticated,
				BinPath: "private-agent-path", Version: "private-agent-version-output", Detail: "private-agent-detail"}},
		},
		MCP: map[host.MCPClient]MCPState{
			host.Codex: {Test: host.MCPTestResult{Stage: host.MCPReady, OnlineNodes: 1},
				Snippet: "third-party-output", TestError: "third-party-output"},
			host.ClaudeCode: {MCPClientStatus: host.MCPClientStatus{Path: claudeConfig}},
		},
		MCPChannel: MCPChannelState{Test: host.MCPTestResult{Stage: host.MCPReady, OnlineNodes: 3}},
	}
	for i := range diagnosticLogLimit + 7 {
		s.logger.Printf("记录 %03d 结束", i)
	}
	s.logger.Printf("原文 %s；转义 %q；URL %s；旧值 %s；副机 %s；配对 %s；生成 %s",
		token, token, url.QueryEscape(token), oldToken, workerToken, pairCode, generated)
	s.logger.Print(`Authorization: Bearer "unregistered header" token='unregistered key' --token "unregistered CLI"`)
	raw, err := s.ExportDiagnostics()
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{token, fmt.Sprintf("%q", token), url.QueryEscape(token), oldToken, workerToken, pairCode, generated,
		"unregistered header", "unregistered key", "unregistered CLI", "third-party-output",
		"private-agent-path", "private-agent-version-output", "private-agent-detail"} {
		if bytes.Contains(raw, []byte(value)) || strings.Contains(original.String(), value) {
			t.Fatalf("export or upstream contains a secret: %q", value)
		}
	}
	var report struct {
		Logs   []diagnosticEntry   `json:"运行日志"`
		Mode   string              `json:"模式"`
		MCP    []diagnosticMCP     `json:"MCP 检测"`
		Agents []map[string]string `json:"Agent 检测"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Logs) != diagnosticLogLimit || report.Logs[0].Text != "记录 009 结束" ||
		!strings.Contains(report.Logs[diagnosticLogLimit-1].Text, redacted) || report.Mode != "作为副机" ||
		len(report.MCP) != 5 || report.MCP[1].Test != host.MCPReady || report.MCP[1].Online != 1 ||
		report.MCP[2].Test != host.MCPReady || report.MCP[2].Online != 3 {
		t.Fatalf("diagnostic summary or log order is incorrect: %s", raw)
	}
	for i, client := range host.AllMCPClients() {
		if report.MCP[i].Client != string(client) {
			t.Errorf("unexpected MCP diagnostic at %d: %+v", i, report.MCP[i])
		}
	}
	if !report.MCP[2].Configured || len(report.Agents) != 1 || report.Agents[0]["工具"] != "claude" ||
		report.Agents[0]["状态"] != "可用" || report.Agents[0]["认证"] != "检测到凭据" {
		t.Fatalf("missing Claude Code diagnostics: %+v, %+v", report.MCP[2], report.Agents)
	}
	for _, field := range []string{"版本", "配置路径", "节点摘要", "本机健康", "环境体检"} {
		if !bytes.Contains(raw, []byte(field)) {
			t.Fatalf("missing diagnostic field %s", field)
		}
	}
}

func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "--mcp" && os.Args[2] == "--config" {
		cfg, err := config.Load(os.Args[3])
		if err != nil {
			os.Exit(1)
		}
		server, err := mcp.NewWithTLS(cfg.HubURL, cfg.Token, cfg.TLSCA, nil)
		if err != nil || server.Serve(context.Background(), os.Stdin, os.Stdout) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestMCPChannelAndLegacyClientTest(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/status" || r.Header.Get("Authorization") != "Bearer channel-test" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		requests.Add(1)
		_, _ = io.WriteString(w, `{"nodes":[{"online":true},{"online":false},{"online":true}]}`)
	}))
	defer server.Close()
	paths := testConfigPaths(t)
	cfg := config.Defaults()
	cfg.HubURL, cfg.Token = server.URL, "channel-test"
	writeCoreFixture(t, paths.Core, cfg)
	s := &AppStore{paths: paths, ctx: t.Context(), changes: make(chan struct{}, 1)}
	defer s.wg.Wait()
	s.TestMCPChannel()
	snap := waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.MCPChannel.Busy && s.MCPChannel.Test.Stage != "" })
	want := host.MCPTestResult{Stage: host.MCPReady, OnlineNodes: 2}
	// Initialization probes the Hub for its instructions, then cluster_status checks the connection.
	const requestsPerTest = 2
	if snap.MCPChannel.Test != want || snap.MCPChannel.Error != "" || requests.Load() != requestsPerTest {
		t.Fatalf("unexpected global test: %+v (%d requests)", snap.MCPChannel, requests.Load())
	}
	if snap.MCPChannel.Command == "" || snap.MCPChannel.Snippet == "" ||
		!slices.Equal(snap.MCPChannel.Args, []string{"--mcp", "--config", paths.Core}) {
		t.Fatalf("missing channel config: %+v", snap.MCPChannel)
	}
	snap.MCPChannel.Args[0] = "mutated"
	if got := s.Snapshot().MCPChannel.Args[0]; got != "--mcp" {
		t.Fatalf("channel args shared by snapshots: %q", got)
	}
	s.TestMCP(host.Codex, filepath.Join(filepath.Dir(paths.Core), "other.toml"))
	snap = waitSnapshot(t, s, func(s AppSnapshot) bool { return s.MCP[host.Codex].Test.Stage != "" })
	if client := snap.MCP[host.Codex]; client.Test != want || client.TestError != "" || client.CLI == "" ||
		snap.MCPChannel.Test != client.Test || snap.MCPChannel.Error != client.TestError || requests.Load() != 2*requestsPerTest {
		t.Fatalf("client and channel test diverged: %+v / %+v", client, snap.MCPChannel)
	}
	cfg.Token = "wrong-token"
	writeCoreFixture(t, paths.Core, cfg)
	s.TestMCPChannel()
	snap = waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.MCPChannel.Busy && s.MCPChannel.Error != "" })
	if snap.MCPChannel.Test.Stage != host.MCPConnect || snap.MCPChannel.Test.OnlineNodes != 0 {
		t.Fatalf("failed test retained stale result: %+v", snap.MCPChannel)
	}
}

func TestMCPRefreshBatchUpdateAndUninstall(t *testing.T) {
	paths := testConfigPaths(t)
	s := &AppStore{paths: paths, ctx: t.Context(), changes: make(chan struct{}, 1)}
	defer s.wg.Wait()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	custom := map[host.MCPClient]string{
		host.Codex:      filepath.Join(filepath.Dir(paths.Core), "custom.toml"),
		host.ClaudeCode: filepath.Join(filepath.Dir(paths.Core), "custom.json"),
	}
	for client, path := range custom {
		if _, err := host.InstallMCP(client, path, paths.Core+"-old", exe); err != nil {
			t.Fatal(err)
		}
		s.ChooseMCPPath(client, path)
	}
	clients := host.AllMCPClients()
	for _, client := range clients {
		if _, ok := custom[client]; !ok {
			s.ChooseMCPPath(client, filepath.Join(filepath.Dir(paths.Core), string(client)+"-empty.json"))
		}
	}
	waitSnapshot(t, s, func(s AppSnapshot) bool {
		if len(s.MCP) != len(clients) {
			return false
		}
		for _, entry := range s.MCP {
			if entry.Busy {
				return false
			}
		}
		return true
	})
	s.RefreshMCP()
	snap := waitSnapshot(t, s, func(s AppSnapshot) bool {
		for _, client := range host.AllMCPClients() {
			if entry, ok := s.MCP[client]; !ok || entry.Busy {
				return false
			}
		}
		return true
	})
	for client, path := range custom {
		if entry := snap.MCP[client]; entry.Path != path || !entry.Configured || entry.Matches || entry.CLI == "" {
			t.Fatalf("refresh lost custom path or outdated status: %+v", entry)
		}
	}
	if snap.MCPChannel.Command != exe || snap.MCPChannel.Snippet == "" {
		t.Fatalf("refresh did not fill generic config: %+v", snap.MCPChannel)
	}
	s.InstallAllOutdatedMCP()
	snap = waitSnapshot(t, s, func(s AppSnapshot) bool {
		return s.MCP[host.Codex].Matches && s.MCP[host.ClaudeCode].Matches
	})
	for client, entry := range snap.MCP {
		if _, ok := custom[client]; !ok && entry.Install.Path != "" {
			t.Fatalf("batch updated unaffected client: %+v", entry)
		}
	}
	path := custom[host.Codex]
	installed, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s.UninstallMCP(host.Codex, path)
	snap = waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.MCP[host.Codex].Busy })
	removed := snap.MCP[host.Codex]
	if !removed.Removed || removed.InstallError != "" || removed.Configured || !removed.Exists ||
		removed.Path != path || removed.Install.BackupPath != path+".banyan.bak" {
		t.Fatalf("unexpected removal state: %+v", removed)
	}
	assertFileBytes(t, removed.Install.BackupPath, installed)
	s.UninstallMCP(host.Codex, paths.Core)
	snap = waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.MCP[host.Codex].Busy })
	if entry := snap.MCP[host.Codex]; entry.Removed || entry.InstallError == "" || entry.Path != path || entry.Install.BackupPath != "" {
		t.Fatalf("protected path changed client state: %+v", entry)
	}
}

func TestDiagnosticLogBoundsAndFiltersSecrets(t *testing.T) {
	var logs diagnosticLog
	tooShort := "12345"
	tooLong := strings.Repeat("L", maxDiagnosticSecretLen+10)
	logs.remember(tooShort, "  abc  ", tooLong)
	if len(logs.rawOrder) != 0 || len(logs.secrets) != 0 {
		t.Fatalf("short or oversized values were stored: order=%d secrets=%d", len(logs.rawOrder), len(logs.secrets))
	}
	if got := logs.redact("keep " + tooShort + " and " + tooLong[:10]); !strings.Contains(got, tooShort) {
		t.Fatalf("short value should not be redacted: %q", got)
	}
	first := "secret-value-000"
	logs.remember(first)
	for i := 1; i <= maxDiagnosticSecrets; i++ {
		logs.remember(fmt.Sprintf("secret-value-%03d", i))
	}
	if len(logs.rawOrder) != maxDiagnosticSecrets {
		t.Fatalf("rawOrder length = %d, want %d", len(logs.rawOrder), maxDiagnosticSecrets)
	}
	newest := fmt.Sprintf("secret-value-%03d", maxDiagnosticSecrets)
	if got := logs.redact(first + " " + newest); !strings.Contains(got, first) || strings.Contains(got, newest) {
		t.Fatalf("expected FIFO eviction of oldest secret: %q", got)
	}
}
