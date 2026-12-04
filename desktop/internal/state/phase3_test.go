package state

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"banyan/desktop/internal/client"
	"banyan/desktop/internal/host"
	"banyan/internal/config"
	"banyan/internal/hub"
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
		len(report.MCP) != 5 || report.MCP[1].Test != host.MCPReady {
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
