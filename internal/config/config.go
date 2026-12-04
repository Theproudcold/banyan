// Package config loads Banyan settings and builds opt-in plugin presets.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"banyan/internal/protocol"
)

type Config struct {
	ListenAddr   string         `json:"listen_addr"`
	Token        string         `json:"token"`
	DataDir      string         `json:"data_dir"`
	GlobalPaused bool           `json:"global_paused"`
	Watchdog     WatchdogConfig `json:"watchdog,omitempty,omitzero"`
	Router       RouterConfig   `json:"router,omitempty,omitzero"`

	WorkerTokens       map[string]string `json:"worker_tokens,omitempty"`
	SSHBinaryMirrorURL string            `json:"ssh_binary_mirror_url,omitempty"`
	SSHHosts           []SSHHostConfig   `json:"ssh_hosts,omitempty"`
	TLSCert            string            `json:"tls_cert,omitempty"`
	TLSKey             string            `json:"tls_key,omitempty"`
	TLSCA              string            `json:"tls_ca,omitempty"`

	JobRetentionDays      int   `json:"job_retention_days,omitempty"`
	MaxStoredJobs         int   `json:"max_stored_jobs,omitempty"`
	ArtifactRetentionDays int   `json:"artifact_retention_days,omitempty"`
	ArtifactMaxBytes      int64 `json:"artifact_max_bytes,omitempty"`
	BranchRetentionDays   int   `json:"branch_retention_days,omitempty"`
	MaxBranchesPerRepo    int   `json:"max_branches_per_repo,omitempty"`

	HubURL                         string                 `json:"hub_url"`
	NodeID                         string                 `json:"node_id"`
	NodeName                       string                 `json:"node_name"`
	Role                           string                 `json:"role"`
	Labels                         map[string]string      `json:"labels"`
	Capabilities                   []string               `json:"capabilities"`
	WorkstationMaxCPU              float64                `json:"workstation_max_cpu"`
	WorkstationMinFreeMemMB        uint64                 `json:"workstation_min_free_mem_mb"`
	HeartbeatIntervalMS            int                    `json:"heartbeat_interval_ms"`
	MaxConcurrentJobs              int                    `json:"max_concurrent_jobs,omitempty"`
	MaxWorktreesPerRepo            int                    `json:"max_worktrees_per_repo,omitempty"`
	WorkspaceRoot                  string                 `json:"workspace_root"`
	AllowedTransferRoots           []string               `json:"allowed_transfer_roots,omitempty"`
	Plugins                        []PluginConfig         `json:"plugins"`
	MaxOutputBytes                 int                    `json:"max_output_bytes"`
	MaxImageBytes                  int                    `json:"max_image_bytes"`
	UseRTK                         bool                   `json:"use_rtk"`
	CodexBin                       string                 `json:"codex_bin"`
	CodexArgs                      []string               `json:"codex_args,omitempty"`
	Agents                         map[string]AgentConfig `json:"agents,omitempty"`
	CapabilityScanIntervalSec      int                    `json:"capability_scan_interval_sec,omitempty"`
	CapabilityDeepProbeIntervalSec int                    `json:"capability_deep_probe_interval_sec,omitempty"`
}

type RouterConfig struct {
	Enabled             *bool                   `json:"enabled,omitempty"` // nil enables the router
	GitHubWebhookSecret string                  `json:"github_webhook_secret,omitempty"`
	IMWebhookSecret     string                  `json:"im_webhook_secret,omitempty"`
	Repos               map[string]string       `json:"repos,omitempty"`
	LLMBaseURL          string                  `json:"llm_base_url,omitempty"`
	LLMModel            string                  `json:"llm_model,omitempty"`
	LLMAPIKeyEnv        string                  `json:"llm_api_key_env,omitempty"`
	LLMTimeoutSec       int                     `json:"llm_timeout_sec,omitempty"`
	Rules               []RouterRule            `json:"rules,omitempty"`
	Schedules           []ScheduleTriggerConfig `json:"schedules,omitempty"`
}

type RouterRule struct {
	Name            string                       `json:"name"`
	Enabled         *bool                        `json:"enabled,omitempty"` // nil enables the rule
	Sources         []string                     `json:"sources,omitempty"`
	EventTypes      []string                     `json:"event_types,omitempty"`
	Repos           []string                     `json:"repos,omitempty"`
	IgnoreSenders   []string                     `json:"ignore_senders,omitempty"`
	IncludePatterns []string                     `json:"include_patterns,omitempty"`
	ExcludePatterns []string                     `json:"exclude_patterns,omitempty"`
	RequireMention  string                       `json:"require_mention,omitempty"`
	CooldownSec     int                          `json:"cooldown_sec,omitempty"`
	SemanticFilter  bool                         `json:"semantic_filter,omitempty"`
	SemanticPolicy  string                       `json:"semantic_policy,omitempty"`
	RepoPath        string                       `json:"repo_path,omitempty"`
	Agent           string                       `json:"agent,omitempty"`
	Model           string                       `json:"model,omitempty"`
	Sandbox         string                       `json:"sandbox,omitempty"`
	TimeoutSec      int                          `json:"timeout_sec,omitempty"`
	IncludeOverlay  bool                         `json:"include_overlay,omitempty"`
	WorkflowMode    string                       `json:"workflow_mode,omitempty"` // "", "relay", or "fanout"
	Stages          []protocol.WorkflowStageSpec `json:"stages,omitempty"`
	PromptTemplate  string                       `json:"prompt_template,omitempty"`
	Selector        protocol.ScheduleSelector    `json:"selector,omitempty"`
}

type ScheduleTriggerConfig struct {
	Name        string `json:"name"`
	Enabled     *bool  `json:"enabled,omitempty"`
	IntervalSec int    `json:"interval_sec"`
	ThreadRef   string `json:"thread_ref,omitempty"`
	Repo        string `json:"repo,omitempty"`
	RepoPath    string `json:"repo_path,omitempty"`
	Subject     string `json:"subject,omitempty"`
	Body        string `json:"body,omitempty"`
}

type WatchdogConfig struct {
	Enabled              *bool  `json:"enabled,omitempty"`
	ScanIntervalSec      int    `json:"scan_interval_sec,omitempty"`
	StallTimeoutSec      int    `json:"stall_timeout_sec,omitempty"`
	DispatchTimeoutSec   int    `json:"dispatch_timeout_sec,omitempty"`
	OfflineGraceSec      int    `json:"offline_grace_sec,omitempty"`
	RepeatErrorThreshold int    `json:"repeat_error_threshold,omitempty"`
	Action               string `json:"action,omitempty"`
	MaxRetries           int    `json:"max_retries,omitempty"`
}

type SSHHostConfig struct {
	ID                   string            `json:"id"`
	Name                 string            `json:"name,omitempty"`
	SSHConfigAlias       string            `json:"ssh_config_alias,omitempty"`
	Host                 string            `json:"host,omitempty"`
	Port                 int               `json:"port,omitempty"`
	User                 string            `json:"user,omitempty"`
	AuthType             string            `json:"auth_type,omitempty"`
	KeyPath              string            `json:"key_path,omitempty"`
	SecretRef            string            `json:"secret_ref,omitempty"`
	PasswordEnv          string            `json:"password_env,omitempty"`
	PassphraseEnv        string            `json:"passphrase_env,omitempty"`
	ProxyJump            string            `json:"proxy_jump,omitempty"`
	HostKeyFingerprint   string            `json:"host_key_fingerprint,omitempty"`
	Mode                 string            `json:"mode,omitempty"`
	DirectHubURL         string            `json:"direct_hub_url,omitempty"`
	DirectTLSCA          string            `json:"direct_tls_ca,omitempty"`
	AutoConnect          bool              `json:"auto_connect,omitempty"`
	WorkspaceRoot        string            `json:"workspace_root,omitempty"`
	AllowedTransferRoots []string          `json:"allowed_transfer_roots,omitempty"`
	RemoteBinaryPath     string            `json:"remote_binary_path,omitempty"`
	BinaryMirrorURL      string            `json:"binary_mirror_url,omitempty"`
	LocalBinaryPath      string            `json:"local_binary_path,omitempty"`
	CodexBin             string            `json:"codex_bin,omitempty"`
	Capabilities         []string          `json:"capabilities,omitempty"`
	Labels               map[string]string `json:"labels,omitempty"`
	Plugins              []string          `json:"plugins,omitempty"`
}

func (cfg *SSHHostConfig) UnmarshalJSON(data []byte) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	for key := range keys {
		if strings.EqualFold(key, "password") || strings.EqualFold(key, "passphrase") {
			return fmt.Errorf("plaintext SSH credentials are forbidden; use password_env, passphrase_env or secret_ref")
		}
	}
	type fields SSHHostConfig
	if err := json.Unmarshal(data, (*fields)(cfg)); err != nil {
		return err
	}
	if cfg.Mode == "" {
		cfg.Mode = "stdio"
	}
	return nil
}

type AgentConfig struct {
	Enabled     *bool               `json:"enabled,omitempty"`
	Adapter     string              `json:"adapter,omitempty"`
	Bin         string              `json:"bin,omitempty"`
	Args        []string            `json:"args,omitempty"`
	Env         map[string]string   `json:"env,omitempty"`
	ModelFlag   string              `json:"model_flag,omitempty"`
	PromptMode  string              `json:"prompt_mode,omitempty"`
	SandboxArgs map[string][]string `json:"sandbox_args,omitempty"`
	HealthArgs  []string            `json:"health_args,omitempty"`
}

func (cfg AgentConfig) MarshalJSON() ([]byte, error) {
	type fields AgentConfig
	// An empty array explicitly clears inherited Codex arguments.
	var args *[]string
	if cfg.Args != nil {
		args = &cfg.Args
	}
	return json.Marshal(struct {
		fields
		Args *[]string `json:"args,omitempty"`
	}{fields(cfg), args})
}

// EffectiveAgents fills in built-in adapters and inherits unset legacy Codex settings.
func (cfg Config) EffectiveAgents() map[string]AgentConfig {
	agents := make(map[string]AgentConfig, len(cfg.Agents)+7)
	for _, name := range []string{"codex", "claude", "gemini", "opencode", "aider", "qwen", "kimi"} {
		agents[name] = AgentConfig{Adapter: name}
	}
	for name, settings := range cfg.Agents {
		if settings.Adapter == "" {
			settings.Adapter = name
		}
		agents[name] = settings
	}
	codex := agents["codex"]
	if codex.Bin == "" {
		codex.Bin = cfg.CodexBin
	}
	if codex.Args == nil {
		codex.Args = cfg.CodexArgs
	}
	agents["codex"] = codex
	return agents
}

// RetentionAge converts a validated day count to a duration without overflow.
func RetentionAge(days int) time.Duration {
	const day = 24 * time.Hour
	if int64(days) > math.MaxInt64/int64(day) {
		return math.MaxInt64
	}
	return time.Duration(days) * day
}

type PluginConfig struct {
	Name           string            `json:"name"`
	Enabled        bool              `json:"enabled"`
	Command        string            `json:"command"`
	Args           []string          `json:"args,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Capabilities   []string          `json:"capabilities,omitempty"`
	GUIExclusive   bool              `json:"gui_exclusive"`
	TimeoutSec     int               `json:"timeout_sec"`
	IdleTimeoutSec int               `json:"idle_timeout_sec,omitempty"`
	Description    string            `json:"description"`
}

func Defaults() Config {
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "banyan-worker"
	}
	return Config{
		ListenAddr: "0.0.0.0:7788", DataDir: ".banyan",
		HubURL: "http://127.0.0.1:7788", NodeID: hostname, NodeName: hostname,
		Role: protocol.Workstation, Labels: map[string]string{"gui": "protected"},
		Capabilities: []string{"shell"}, WorkstationMaxCPU: 55,
		WorkstationMinFreeMemMB: 4096, HeartbeatIntervalMS: 2000,
		WorkspaceRoot: ".", Plugins: []PluginConfig{},
		MaxOutputBytes: 4096, MaxImageBytes: 153600, CodexBin: "codex",
	}
}

func Load(path string) (Config, error) {
	cfg := Defaults()
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	// Decode an explicitly supplied labels map independently of the defaults.
	cfg.Labels = nil
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}
	if cfg.Labels == nil {
		cfg.Labels = map[string]string{}
		if cfg.Role == protocol.Workstation {
			cfg.Labels["gui"] = "protected"
		}
	}
	return cfg, nil
}

// SaveNew creates a configuration without replacing a file that may hold credentials.
func (cfg Config) SaveNew(path string) error {
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Clean(path), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(append(raw, '\n'))
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(path)
		if writeErr != nil {
			return writeErr
		}
	}
	return closeErr
}

func GenerateToken() string {
	var secret [32]byte
	rand.Read(secret[:])
	return hex.EncodeToString(secret[:])
}

func GeneratePreset(preset string, plugins []string, hubURL, token string) (Config, error) {
	cfg := Defaults()
	var available []PluginConfig
	switch preset {
	case "workstation":
	case "win-runner":
		cfg.Role = protocol.Runner
		cfg.Labels = map[string]string{"gui": "dedicated"}
		available = []PluginConfig{
			{Name: "playwright", Command: "npx", Args: []string{"-y", "@playwright/mcp@latest", "--browser", "msedge"}, Capabilities: []string{"browser"}, GUIExclusive: true, TimeoutSec: 120, Description: "Playwright browser automation"},
			{Name: "windows-gui", Command: "uvx", Args: []string{"windows-mcp", "serve", "--transport", "stdio"}, Capabilities: []string{"desktop"}, GUIExclusive: true, TimeoutSec: 120, Description: "Windows desktop automation"},
			{Name: "mobile-adb", Command: "npx", Args: []string{"-y", "@mobilenext/mobile-mcp@latest"}, Capabilities: []string{"mobile"}, GUIExclusive: true, TimeoutSec: 120, Description: "Mobile device automation"},
			{Name: "ego-lite", Command: "@self", Args: []string{"plugin", "ego-lite"}, Capabilities: []string{"browser", "ego-lite"}, GUIExclusive: true, TimeoutSec: 120, Description: "Ego Lite browser automation via ego-browser"},
		}
	case "linux-server":
		cfg.Role = protocol.Server
		cfg.Labels = map[string]string{"headless": "true"}
		available = []PluginConfig{
			{Name: "docker", Command: "docker", Args: []string{"mcp", "gateway", "run"}, Capabilities: []string{"docker"}, TimeoutSec: 120, Description: "Docker MCP gateway"},
		}
	default:
		return cfg, fmt.Errorf("unknown preset %q", preset)
	}
	for _, name := range plugins {
		if !slices.ContainsFunc(available, func(plugin PluginConfig) bool { return plugin.Name == name }) {
			return cfg, fmt.Errorf("plugin %q is unavailable for preset %q", name, preset)
		}
	}
	for _, plugin := range available {
		plugin.Enabled = slices.Contains(plugins, plugin.Name)
		cfg.Plugins = append(cfg.Plugins, plugin)
	}
	if hubURL != "" {
		cfg.HubURL = hubURL
	}
	if token == "" {
		token = GenerateToken()
	}
	cfg.Token = token
	return cfg, nil
}
