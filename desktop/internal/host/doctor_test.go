package host

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
)

func TestDoctorHealthAndCancellation(t *testing.T) {
	probes := agentProbes{
		resolve: func(name string) (string, bool) { return name, name != "kimi" },
		auth: func(name string, _ map[string]string) (string, string) {
			if name == "claude" {
				return protocol.AuthAuthenticated, "credential details"
			}
			return protocol.AuthUnknown, ""
		},
		version: func(_ context.Context, path string, _ []string) (string, error) {
			switch path {
			case "aider":
				return "", context.DeadlineExceeded
			case "qwen":
				return "", exec.ErrNotFound
			default:
				return "1.2.3", nil
			}
		},
	}
	run := func(ctx context.Context, name string, args ...string) (string, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 5*time.Second {
			t.Errorf("%s has no per-command deadline", name)
		}
		switch name + " " + strings.Join(args, " ") {
		case "uvx --version":
			return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
		case "docker info":
			return "daemon offline", errors.New("exit status 1")
		case "adb devices":
			return "* daemon started\nList of devices attached\r\nabc\tdevice\r\ndef\tunauthorized\r\noff\toffline\r\n", nil
		case "codex --version":
			return "", errors.New("launcher failed")
		default:
			return "ok", nil
		}
	}
	report := checkEnvironment(t.Context(), run, probes)
	if got := report.Tools; len(got) != 5 ||
		got[0].Status != ToolReady || got[1].Status != ToolMissing ||
		got[2].Status != ToolReady || got[2].Authorized != 1 || got[2].Unauthorized != 1 ||
		got[3].Status != ToolError || !strings.Contains(got[3].Detail, "守护进程") ||
		got[4].Status != ToolError {
		t.Fatalf("unexpected health: %+v", got)
	}
	var names []string
	for _, status := range report.Agents {
		names = append(names, status.Name)
		if status.Adapter != status.Name || status.CheckedAt.IsZero() {
			t.Errorf("agent metadata missing: %+v", status)
		}
	}
	if !slices.Equal(names, []string{"codex", "claude", "gemini", "opencode", "aider", "qwen", "kimi"}) {
		t.Fatalf("unexpected agents: %v", names)
	}
	claude, aider, qwen, kimi := report.Agents[1], report.Agents[4], report.Agents[5], report.Agents[6]
	if !claude.Enabled || claude.Status != protocol.AgentReady || claude.AuthStatus != protocol.AuthAuthenticated ||
		claude.Version != "1.2.3" || claude.BinPath != "claude" || claude.Detail != "已检测到凭据" ||
		aider.Status != protocol.AgentDegraded || qwen.Status != protocol.AgentUnavailable ||
		kimi.Status != protocol.AgentUnavailable || kimi.BinPath != "" {
		t.Fatalf("unexpected agent health: %+v", report.Agents)
	}
	ready := func(_ context.Context, name string, args ...string) (string, error) {
		if name == "adb" && args[0] == "devices" {
			return "List of devices attached\n", nil
		}
		return "", nil
	}
	if result := checkTool(t.Context(), ready, "adb"); result.Status != ToolError || !strings.Contains(result.Detail, "没有") {
		t.Errorf("no ADB device: %+v", result)
	}
	unauthorized := func(context.Context, string, ...string) (string, error) { return "x\tunauthorized\n", nil }
	if result := checkTool(t.Context(), unauthorized, "adb"); result.Status != ToolError || !strings.Contains(result.Detail, "待授权") {
		t.Errorf("unauthorized ADB device: %+v", result)
	}
	if result := checkTool(t.Context(), ready, "docker"); result.Status != ToolReady {
		t.Errorf("ready Docker: %+v", result)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	report = checkEnvironment(ctx, func(ctx context.Context, _ string, _ ...string) (string, error) { return "", ctx.Err() }, probes)
	for _, tool := range report.Tools {
		if tool.Status != ToolError || !strings.Contains(tool.Detail, "取消") {
			t.Errorf("cancelled probe: %+v", tool)
		}
	}
	for _, status := range report.Agents {
		if status.Status != protocol.AgentUnavailable || !strings.Contains(status.Detail, "取消") {
			t.Errorf("cancelled agent probe: %+v", status)
		}
	}
}

func TestLocalPluginPresetsAndSave(t *testing.T) {
	cfg := testCore(t)
	cfg.Plugins = []config.PluginConfig{
		{Name: "custom", Command: "custom-executable", Enabled: true, Description: "自定义工具", Env: map[string]string{"KEEP": "unchanged"}},
		{Name: "playwright", Command: "my-browser", Enabled: true},
	}
	plugins := ListLocalPlugins(cfg)
	for _, name := range []string{"playwright", "mobile-adb", "docker", "custom"} {
		if !slices.ContainsFunc(plugins, func(plugin PluginState) bool { return plugin.Name == name && plugin.Label != "" }) {
			t.Errorf("missing plugin %s: %+v", name, plugins)
		}
	}
	if got := slices.ContainsFunc(plugins, func(plugin PluginState) bool { return plugin.Name == "windows-gui" }); got != (runtime.GOOS == "windows") {
		t.Errorf("Windows desktop preset availability = %t", got)
	}
	var chromeCount int
	for _, plugin := range plugins {
		if plugin.Name == "chrome-devtools" {
			chromeCount++
			if plugin.Label != "Chrome DevTools" || !slices.Equal(plugin.Tools, []string{"npx"}) {
				t.Errorf("unexpected Chrome DevTools preset: %+v", plugin)
			}
		}
	}
	if chromeCount != 1 {
		t.Errorf("listed %d Chrome DevTools presets, want 1", chromeCount)
	}
	rt := NewRuntime(cfg, nil)
	t.Cleanup(rt.StopLocalServices)
	if err := rt.StartAsHub(t.Context(), "插件测试", "127.0.0.1:0", true); err != nil {
		t.Fatal(err)
	}
	paths, _ := ConfigPaths(filepath.Join(t.TempDir(), "banyan.json"))
	oldDone := rt.workerDone
	if err := rt.ApplyPlugins(t.Context(), map[string]bool{"docker": true, "chrome-devtools": true, "playwright": false, "custom": false}, paths.SaveCore); err != nil {
		t.Fatal(err)
	}
	if oldDone == rt.workerDone || !rt.LocalHealth().WorkerRunning {
		t.Fatal("worker did not reload")
	}
	next, err := config.Load(paths.Core)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Plugins) != 4 || next.Plugins[0].Enabled || next.Plugins[0].Env["KEEP"] != "unchanged" ||
		next.Plugins[1].Enabled || next.Plugins[1].Command != "my-browser" {
		t.Fatalf("unexpected persisted plugins: %+v", next.Plugins)
	}
	dockerIndex := slices.IndexFunc(next.Plugins[2:], func(plugin config.PluginConfig) bool {
		return plugin.Name == "docker" && plugin.Enabled && plugin.Command == "docker"
	})
	if dockerIndex < 0 {
		t.Fatalf("missing enabled Docker preset: %+v", next.Plugins)
	}
	if !slices.ContainsFunc(next.Plugins[2:], func(plugin config.PluginConfig) bool {
		return plugin.Name == "chrome-devtools" && plugin.Enabled && plugin.GUIExclusive &&
			plugin.Command == "npx" && slices.Equal(plugin.Args, []string{"-y", "chrome-devtools-mcp@latest"})
	}) {
		t.Fatalf("missing enabled interactive Chrome DevTools preset: %+v", next.Plugins)
	}
	done := rt.workerDone
	fail := errors.New("save failed")
	err = rt.ApplyPlugins(t.Context(), map[string]bool{"docker": false}, func(config.Config) error { return fail })
	if !errors.Is(err, fail) || rt.workerDone != done || !rt.Config().Plugins[2+dockerIndex].Enabled {
		t.Fatalf("failed save changed the running worker: %v", err)
	}
}
