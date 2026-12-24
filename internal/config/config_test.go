package config

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"banyan/internal/protocol"
)

func TestNewDeviceIDsAndLegacyDefaults(t *testing.T) {
	first, second := Defaults(), Defaults()
	if !strings.HasPrefix(first.NodeID, "node-") || first.NodeID == second.NodeID {
		t.Fatal("fresh configurations must have independent IDs")
	}
	path := filepath.Join(t.TempDir(), "banyan.json")
	if err := first.SaveNew(path); err != nil {
		t.Fatal(err)
	}
	if saved, err := Load(path); err != nil || saved.NodeID != first.NodeID {
		t.Fatal("ID did not persist")
	}
	if err := os.WriteFile(path, []byte(`{"node_name":"display only"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if legacy, err := Load(path); err != nil || legacy.NodeID != first.NodeName {
		t.Fatal("legacy hostname fallback lost")
	}
}

func TestOffloadEffective(t *testing.T) {
	var cfg OffloadConfig
	if !cfg.ShouldSyncClientRules() {
		t.Fatal("client rule sync should be enabled by default")
	}
	enabled := true
	want := OffloadConfig{
		Mode: OffloadAuto, DefaultStrategy: protocol.Auto, SyncClientRules: &enabled,
		Categories: OffloadCategories{
			HeavyBuildTest: OffloadActionOffload, Docker: OffloadActionOffload, BrowserGUI: OffloadActionOffload,
			ParallelAgent: OffloadActionOffload, LightShell: OffloadActionLocal,
		},
	}
	if got := cfg.Effective(); !reflect.DeepEqual(got, want) || cfg != (OffloadConfig{}) {
		t.Fatalf("effective default = %+v; original = %+v", got, cfg)
	}

	disabled := false
	cfg = OffloadConfig{
		Mode: OffloadManual, DefaultStrategy: protocol.LeastLoaded, SyncClientRules: &disabled,
		Categories:  OffloadCategories{Docker: OffloadActionLocal, LightShell: OffloadActionAuto},
		CustomRules: " \n使用工作站缓存。\n  ",
	}
	want.Mode, want.DefaultStrategy, want.SyncClientRules = OffloadManual, protocol.LeastLoaded, &disabled
	want.Categories.Docker, want.Categories.LightShell = OffloadActionLocal, OffloadActionAuto
	want.CustomRules = "使用工作站缓存。"
	got := cfg.Effective()
	if !reflect.DeepEqual(got, want) || got.ShouldSyncClientRules() || cfg.ShouldSyncClientRules() {
		t.Fatalf("effective overrides = %+v, want %+v", got, want)
	}
	*got.SyncClientRules = true
	if *cfg.SyncClientRules {
		t.Fatal("effective config shares SyncClientRules with its source")
	}
}

func TestOffloadValidate(t *testing.T) {
	for _, cfg := range []OffloadConfig{
		{},
		{Mode: OffloadAuto, DefaultStrategy: protocol.Auto},
		{Mode: OffloadAggressive, DefaultStrategy: protocol.PreferNonWorkstation},
		{Mode: OffloadManual, DefaultStrategy: protocol.LeastLoaded, Categories: OffloadCategories{
			HeavyBuildTest: OffloadActionAuto, Docker: OffloadActionOffload, BrowserGUI: OffloadActionLocal,
			ParallelAgent: OffloadActionLocal, LightShell: OffloadActionOffload,
		}},
	} {
		if err := cfg.Validate(); err != nil {
			t.Errorf("valid config %+v rejected: %v", cfg, err)
		}
	}
	for _, test := range []struct {
		field string
		cfg   OffloadConfig
	}{
		{"mode", OffloadConfig{Mode: "automatic"}},
		{"default_strategy", OffloadConfig{DefaultStrategy: "fastest"}},
		{"categories.heavy_build_test", OffloadConfig{Categories: OffloadCategories{HeavyBuildTest: "remote"}}},
		{"categories.docker", OffloadConfig{Categories: OffloadCategories{Docker: "remote"}}},
		{"categories.browser_gui", OffloadConfig{Categories: OffloadCategories{BrowserGUI: "remote"}}},
		{"categories.parallel_agent", OffloadConfig{Categories: OffloadCategories{ParallelAgent: "remote"}}},
		{"categories.light_shell", OffloadConfig{Categories: OffloadCategories{LightShell: "remote"}}},
	} {
		t.Run(test.field, func(t *testing.T) {
			if err := test.cfg.Validate(); err == nil || !strings.Contains(err.Error(), "offload."+test.field) {
				t.Fatalf("expected validation error for %s, got %v", test.field, err)
			}
		})
	}
}

func TestOffloadRenderPolicySummary(t *testing.T) {
	for _, test := range []struct {
		mode, guidance string
	}{
		{OffloadAuto, "按分类动作、节点能力和负载自动分流"},
		{OffloadAggressive, "优先考虑有余量的副机"},
		{OffloadManual, "仅在用户明确要求时"},
	} {
		t.Run(test.mode, func(t *testing.T) {
			cfg := OffloadConfig{
				Mode: test.mode, DefaultStrategy: protocol.LeastLoaded,
				Categories:  OffloadCategories{Docker: OffloadActionAuto, BrowserGUI: OffloadActionLocal},
				CustomRules: "  构建前检查缓存。\n保留日志。  ",
			}
			got := cfg.RenderPolicySummary()
			for _, want := range []string{
				"`" + test.mode + "`", test.guidance, "`least_loaded`",
				"重型构建与测试 — 优先派发 Banyan 副机（`run_command` / `run_pipeline`）",
				"Docker — 自动判断", "浏览器与 GUI — 留在主控本机（`call_plugin_tool`）",
				"并行 Agent — 优先派发 Banyan 副机（`run_remote_agent` / `run_agent_workflow`）",
				"轻量 Shell — 留在主控本机", "Docker、GUI 或 GPU", "离线或暂停", "回退",
				"### 用户自定义补充规则\n\n构建前检查缓存。\n保留日志。",
			} {
				if !strings.Contains(got, want) {
					t.Errorf("summary missing %q:\n%s", want, got)
				}
			}
			if got != cfg.RenderPolicySummary() {
				t.Fatal("policy summary changed for the same configuration")
			}
		})
	}
	if got := (OffloadConfig{CustomRules: " \n "}).RenderPolicySummary(); strings.Contains(got, "用户自定义补充规则") {
		t.Fatalf("blank rules should be omitted:\n%s", got)
	}
}

func TestOffloadConfigRoundTrip(t *testing.T) {
	file := filepath.Join(t.TempDir(), "banyan.json")
	write := func(raw []byte) {
		t.Helper()
		if err := os.WriteFile(file, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write([]byte(`{"node_id":"legacy"}`))
	legacy, err := Load(file)
	if err != nil || legacy.NodeID != "legacy" || legacy.Offload != (OffloadConfig{}) {
		t.Fatalf("legacy config = %+v (%v)", legacy, err)
	}
	if raw, err := json.Marshal(legacy); err != nil || strings.Contains(string(raw), `"offload"`) {
		t.Fatalf("legacy config should omit offload: %s (%v)", raw, err)
	}
	if raw, err := json.Marshal(OffloadConfig{Mode: OffloadManual}); err != nil || string(raw) != `{"mode":"manual"}` {
		t.Fatalf("partial config should omit unset fields: %s (%v)", raw, err)
	}

	disabled := false
	want := OffloadConfig{
		Mode: OffloadAggressive, DefaultStrategy: protocol.PreferNonWorkstation, SyncClientRules: &disabled,
		Categories: OffloadCategories{HeavyBuildTest: OffloadActionOffload, Docker: OffloadActionLocal,
			BrowserGUI: OffloadActionAuto, ParallelAgent: OffloadActionLocal, LightShell: OffloadActionOffload},
		CustomRules: "  使用 GUI 副机。  ",
	}
	raw, err := json.Marshal(Config{Offload: want})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"offload"`, `"default_strategy"`, `"sync_client_rules":false`, `"categories"`,
		`"heavy_build_test"`, `"docker"`, `"browser_gui"`, `"parallel_agent"`, `"light_shell"`, `"custom_rules"`} {
		if !strings.Contains(string(raw), field) {
			t.Errorf("offload JSON missing %s: %s", field, raw)
		}
	}
	write(raw)
	if got, err := Load(file); err != nil || !reflect.DeepEqual(got.Offload, want) {
		t.Fatalf("offload config = %+v (%v), want %+v", got.Offload, err, want)
	}

	write([]byte(`{"offload":{"categories":{"light_shell":"remote"}}}`))
	if _, err := Load(file); err == nil || !strings.Contains(err.Error(), "offload.categories.light_shell") {
		t.Fatalf("Load accepted invalid offload config: %v", err)
	}
}

func TestWatchdogConfigRoundTrip(t *testing.T) {
	disabled := false
	want := WatchdogConfig{
		Enabled: &disabled, ScanIntervalSec: 7, StallTimeoutSec: 90, DispatchTimeoutSec: 12,
		OfflineGraceSec: 35, RepeatErrorThreshold: 3, Action: protocol.WatchdogActionRetry, MaxRetries: 2,
	}
	file := filepath.Join(t.TempDir(), "banyan.json")
	raw, err := json.Marshal(Config{Watchdog: want})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(file)
	if err != nil || !reflect.DeepEqual(loaded.Watchdog, want) {
		t.Fatalf("watchdog config = %+v (%v)", loaded.Watchdog, err)
	}
	if raw, err := json.Marshal(Defaults()); err != nil || strings.Contains(string(raw), `"watchdog"`) {
		t.Fatalf("default config should omit watchdog: %s (%v)", raw, err)
	}
}

func TestSSHHostConfigFile(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "banyan.json")
	const mirror = "https://mirror.example/banyan/{version}/banyan-{os}-{arch}"
	raw := `{"ssh_binary_mirror_url":"` + mirror + `","ssh_hosts":[{"id":"cloud-1","ssh_config_alias":"cloud","auth_type":"password","password_env":"SSH_PASSWORD","secret_ref":"ssh-ref","mode":"direct","direct_hub_url":"https://hub.example","auto_connect":true,"plugins":["docker"]}]}`
	if err := os.WriteFile(filename, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(filename)
	if err != nil {
		t.Fatal(err)
	}
	want := SSHHostConfig{ID: "cloud-1", SSHConfigAlias: "cloud", AuthType: "password", PasswordEnv: "SSH_PASSWORD", SecretRef: "ssh-ref", Mode: "direct", DirectHubURL: "https://hub.example", AutoConnect: true, Plugins: []string{"docker"}}
	if cfg.SSHBinaryMirrorURL != mirror || !reflect.DeepEqual(cfg.SSHHosts, []SSHHostConfig{want}) {
		t.Fatalf("SSH config did not round-trip: %+v", cfg.SSHHosts)
	}
	for _, field := range []string{"password", "passphrase", "Password", "PASSPHRASE"} {
		t.Run(field, func(t *testing.T) {
			raw := `{"ssh_hosts":[{"id":"cloud-1","` + field + `":null}]}`
			if err := os.WriteFile(filename, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(filename); err == nil || !strings.Contains(err.Error(), "password_env, passphrase_env or secret_ref") {
				t.Fatalf("plaintext credential field was not rejected: %v", err)
			}
		})
	}
}

func TestPresets(t *testing.T) {
	tests := []struct {
		preset, role string
		labels       map[string]string
		selected     []string
		enabled      []string
	}{
		{"workstation", protocol.Workstation, map[string]string{"gui": "protected"}, nil, nil},
		{"win-runner", protocol.Runner, map[string]string{"gui": "dedicated"}, nil, nil},
		{"win-runner", protocol.Runner, map[string]string{"gui": "dedicated"}, []string{"playwright", "mobile-adb", "windows-gui"}, []string{"playwright", "windows-gui", "mobile-adb"}},
		{"win-runner", protocol.Runner, map[string]string{"gui": "dedicated"}, []string{"ego-lite"}, []string{"ego-lite"}},
		{"win-runner", protocol.Runner, map[string]string{"gui": "dedicated"}, []string{"chrome-devtools"}, []string{"chrome-devtools"}},
		{"linux-server", protocol.Server, map[string]string{"headless": "true"}, nil, nil},
		{"linux-server", protocol.Server, map[string]string{"headless": "true"}, []string{"docker"}, []string{"docker"}},
		{"linux-server", protocol.Server, map[string]string{"headless": "true"}, []string{"chrome-devtools"}, []string{"chrome-devtools"}},
	}
	for _, tt := range tests {
		t.Run(tt.preset, func(t *testing.T) {
			cfg, err := GeneratePreset(tt.preset, tt.selected, "http://hub:7788", "secret")
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Role != tt.role || !reflect.DeepEqual(cfg.Labels, tt.labels) ||
				!slices.Equal(cfg.Capabilities, []string{"shell"}) ||
				cfg.HubURL != "http://hub:7788" || cfg.Token != "secret" {
				t.Fatalf("unexpected preset: %+v", cfg)
			}
			var enabled []string
			for _, plugin := range cfg.Plugins {
				if plugin.Enabled {
					enabled = append(enabled, plugin.Name)
				}
				if tt.role == protocol.Runner && !plugin.GUIExclusive {
					t.Errorf("%s must be GUI exclusive", plugin.Name)
				}
				var command string
				var args []string
				switch plugin.Name {
				case "playwright":
					command, args = "npx", []string{"-y", "@playwright/mcp@latest", "--browser", "msedge"}
				case "chrome-devtools":
					command, args = "npx", []string{"-y", "chrome-devtools-mcp@latest"}
					capabilities := []string{"browser", "chrome-devtools"}
					guiExclusive := tt.preset == "win-runner"
					if !guiExclusive {
						args = append(args, "--headless")
						capabilities = []string{"chrome-devtools"}
					}
					if !slices.Equal(plugin.Capabilities, capabilities) || plugin.GUIExclusive != guiExclusive || plugin.TimeoutSec != 120 {
						t.Errorf("unexpected chrome-devtools capabilities, GUI exclusivity or timeout: %+v", plugin)
					}
				case "windows-gui":
					command, args = "uvx", []string{"windows-mcp", "serve", "--transport", "stdio"}
				case "mobile-adb":
					command, args = "npx", []string{"-y", "@mobilenext/mobile-mcp@latest"}
				case "ego-lite":
					command, args = "@self", []string{"plugin", "ego-lite"}
					if !slices.Equal(plugin.Capabilities, []string{"browser", "ego-lite"}) || plugin.TimeoutSec != 120 {
						t.Errorf("unexpected ego-lite capabilities or timeout: %+v", plugin)
					}
				case "docker":
					command, args = "docker", []string{"mcp", "gateway", "run"}
				}
				if command == "" || plugin.Command != command || !slices.Equal(plugin.Args, args) {
					t.Errorf("unexpected plugin command: %+v", plugin)
				}
			}
			if !slices.Equal(enabled, tt.enabled) {
				t.Errorf("enabled plugins = %v, want %v", enabled, tt.enabled)
			}
		})
	}
}

func TestEffectiveAgents(t *testing.T) {
	cfg := Defaults()
	cfg.CodexBin = "legacy-codex"
	cfg.CodexArgs = []string{"--legacy"}
	for _, name := range []string{"codex", "claude", "gemini", "opencode", "aider", "qwen", "kimi"} {
		if got := cfg.EffectiveAgents()[name]; got.Adapter != name || got.Enabled != nil {
			t.Errorf("built-in %q: %+v", name, got)
		}
	}
	cfg.Agents = map[string]AgentConfig{
		"codex":  {Enabled: new(false), Bin: "alternative"},
		"gemini": {Args: []string{"--quiet"}},
		"local":  {Adapter: "custom", Bin: "local-cli"},
	}
	got := cfg.EffectiveAgents()
	if codex := got["codex"]; codex.Bin != "alternative" || !slices.Equal(codex.Args, cfg.CodexArgs) || *codex.Enabled {
		t.Errorf("merged Codex config: %+v", codex)
	}
	if got["gemini"].Adapter != "gemini" || got["local"].Adapter != "custom" || len(got) != 8 {
		t.Errorf("merged adapters: %+v", got)
	}
	cfg.Agents["codex"] = AgentConfig{Args: []string{}}
	if codex := cfg.EffectiveAgents()["codex"]; codex.Bin != "legacy-codex" || codex.Args == nil || len(codex.Args) != 0 {
		t.Errorf("explicit empty args: %+v", codex)
	}
}

func TestRouterConfigRoundTrip(t *testing.T) {
	cfg := Defaults()
	raw, err := json.Marshal(cfg)
	if err != nil || strings.Contains(string(raw), `"router":`) {
		t.Fatalf("zero-value router changed the legacy config JSON: %s (%v)", raw, err)
	}
	cfg.Router = RouterConfig{
		Enabled: new(true), GitHubWebhookSecret: "github-test", IMWebhookSecret: "im-test",
		Repos: map[string]string{"owner/repo": "repo"}, LLMBaseURL: "https://example.test/v1",
		LLMModel: "classifier", LLMAPIKeyEnv: "ROUTER_TEST_KEY", LLMTimeoutSec: 7,
		Rules: []RouterRule{{
			Name: "review", Sources: []string{"github"}, EventTypes: []string{"comment"},
			Repos: []string{"owner/repo"}, IgnoreSenders: []string{"review-bot"},
			IncludePatterns: []string{"review"}, ExcludePatterns: []string{"skip"},
			RequireMention: "@banyan", CooldownSec: 15, SemanticFilter: true, SemanticPolicy: "Review requests only",
			RepoPath: "repo", Agent: "codex", Model: "agent-model", Sandbox: "read-only",
			TimeoutSec: 50, IncludeOverlay: true, WorkflowMode: protocol.WorkflowRelay,
			Stages:         []protocol.WorkflowStageSpec{{Agent: "codex", Prompt: "Review it"}},
			PromptTemplate: "{{.Subject}}", Selector: protocol.ScheduleSelector{TargetNode: "runner-a"},
		}},
		Schedules: []ScheduleTriggerConfig{{
			Name: "daily", Enabled: new(false), IntervalSec: 86400, ThreadRef: "maintenance",
			Repo: "owner/repo", RepoPath: "repo", Subject: "Check build", Body: "Report failing builds.",
		}},
	}
	path := filepath.Join(t.TempDir(), "router.json")
	if err := cfg.SaveNew(path); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil || !reflect.DeepEqual(got, cfg) {
		t.Fatalf("round trip changed router config: %+v (%v)", got.Router, err)
	}
}

func TestAgentsConfigRoundTrip(t *testing.T) {
	cfg := Defaults()
	cfg.CodexArgs = []string{"--legacy"}
	cfg.CapabilityScanIntervalSec, cfg.CapabilityDeepProbeIntervalSec = 15, 40
	cfg.Agents = map[string]AgentConfig{
		"codex": {Args: []string{}},
		"local": {
			Enabled: new(true), Adapter: "custom", Bin: "local-cli", Args: []string{"--quiet"},
			Env: map[string]string{"MODE": "test"}, ModelFlag: "--model", PromptMode: "stdin",
			SandboxArgs: map[string][]string{"read-only": {"--plan"}}, HealthArgs: []string{"version"},
		},
	}
	path := filepath.Join(t.TempDir(), "agents.json")
	if err := cfg.SaveNew(path); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil || !reflect.DeepEqual(got, cfg) {
		t.Fatalf("round trip changed config: %+v, %v", got, err)
	}
}

func TestPresetValidationAndRandomToken(t *testing.T) {
	for _, preset := range []string{"workstation", "unknown"} {
		if _, err := GeneratePreset(preset, []string{"playwright"}, "", ""); err == nil {
			t.Fatalf("expected validation error for %q", preset)
		}
	}
	cfg, err := GeneratePreset("workstation", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := hex.DecodeString(cfg.Token)
	if err != nil || len(decoded) != 32 || cfg.Token == GenerateToken() {
		t.Fatal("expected an independently generated 32-byte token")
	}
}

func TestConfigDefaultsAndRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "banyan.json")
	if err := os.WriteFile(path, []byte(`{"role":"runner","labels":{"group":"lab"},"token":"secret","allowed_transfer_roots":["deliveries","other"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != "0.0.0.0:7788" || cfg.DataDir != ".banyan" ||
		cfg.WorkstationMaxCPU != 55 || cfg.WorkstationMinFreeMemMB != 4096 ||
		cfg.HeartbeatIntervalMS != 2000 || cfg.Labels["gui"] != "" ||
		cfg.MaxOutputBytes != 4096 || cfg.MaxImageBytes != 153600 || cfg.UseRTK || cfg.CodexBin != "codex" {
		t.Fatalf("incorrect defaults: %+v", cfg)
	}
	if !slices.Equal(cfg.AllowedTransferRoots, []string{"deliveries", "other"}) {
		t.Fatalf("allowed_transfer_roots = %v", cfg.AllowedTransferRoots)
	}
	newPath := filepath.Join(filepath.Dir(path), "generated.json")
	if err := cfg.SaveNew(newPath); err != nil {
		t.Fatal(err)
	}
	if err := cfg.SaveNew(newPath); !errors.Is(err, os.ErrExist) {
		t.Fatalf("config overwrite = %v", err)
	}
	got, err := Load(newPath)
	if err != nil || !reflect.DeepEqual(got, cfg) {
		t.Fatalf("config round trip changed values: %+v, %v", got, err)
	}
}

func TestPresetPluginsOSOrdering(t *testing.T) {
	find := func(goos, name string) PluginConfig {
		for _, p := range PresetPlugins(goos) {
			if p.Name == name {
				return p
			}
		}
		t.Fatalf("preset %q missing for %s", name, goos)
		return PluginConfig{}
	}
	linux := find("linux", "chrome-devtools")
	if linux.GUIExclusive || !slices.Contains(linux.Args, "--headless") {
		t.Fatalf("linux chrome-devtools preset = %+v, want headless non-GUI", linux)
	}
	win := find("windows", "chrome-devtools")
	if !win.GUIExclusive || slices.Contains(win.Args, "--headless") {
		t.Fatalf("windows chrome-devtools preset = %+v, want GUI", win)
	}
}
