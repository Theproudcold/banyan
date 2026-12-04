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
		{"linux-server", protocol.Server, map[string]string{"headless": "true"}, nil, nil},
		{"linux-server", protocol.Server, map[string]string{"headless": "true"}, []string{"docker"}, []string{"docker"}},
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
