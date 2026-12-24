// Package config loads Banyan settings and builds opt-in plugin presets.
package config

import (
	"cmp"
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
	Offload      OffloadConfig  `json:"offload,omitempty,omitzero"`

	WorkerTokens       map[string]string `json:"worker_tokens,omitempty"`
	SSHBinaryMirrorURL string            `json:"ssh_binary_mirror_url,omitempty"`
	SSHHosts           []SSHHostConfig   `json:"ssh_hosts,omitempty"`
	TLSCert            string            `json:"tls_cert,omitempty"`
	TLSKey             string            `json:"tls_key,omitempty"`
	TLSCA              string            `json:"tls_ca,omitempty"`
	BridgeAddr         string            `json:"bridge_addr,omitempty"`
	DisablePunch       bool              `json:"disable_punch,omitempty"`
	BridgeRegions      []BridgeRegion    `json:"bridge_regions,omitempty"`
	BridgeCA           string            `json:"bridge_ca,omitempty"`
	HubPin             string            `json:"hub_pin,omitempty"`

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

const (
	OffloadAuto       = "auto"
	OffloadAggressive = "aggressive"
	OffloadManual     = "manual"

	OffloadActionAuto    = "auto"
	OffloadActionOffload = "offload"
	OffloadActionLocal   = "local"
)

type OffloadConfig struct {
	Mode            string            `json:"mode,omitempty"`
	DefaultStrategy string            `json:"default_strategy,omitempty"`
	SyncClientRules *bool             `json:"sync_client_rules,omitempty"`
	Categories      OffloadCategories `json:"categories,omitempty,omitzero"`
	CustomRules     string            `json:"custom_rules,omitempty"`
}

type OffloadCategories struct {
	HeavyBuildTest string `json:"heavy_build_test,omitempty"`
	Docker         string `json:"docker,omitempty"`
	BrowserGUI     string `json:"browser_gui,omitempty"`
	ParallelAgent  string `json:"parallel_agent,omitempty"`
	LightShell     string `json:"light_shell,omitempty"`
}

// Effective resolves defaults without modifying the stored configuration.
func (o OffloadConfig) Effective() OffloadConfig {
	o.Mode = cmp.Or(o.Mode, OffloadAuto)
	o.DefaultStrategy = cmp.Or(o.DefaultStrategy, protocol.Auto)
	syncClientRules := o.ShouldSyncClientRules()
	o.SyncClientRules = &syncClientRules
	o.Categories.HeavyBuildTest = cmp.Or(o.Categories.HeavyBuildTest, OffloadActionOffload)
	o.Categories.Docker = cmp.Or(o.Categories.Docker, OffloadActionOffload)
	o.Categories.BrowserGUI = cmp.Or(o.Categories.BrowserGUI, OffloadActionOffload)
	o.Categories.ParallelAgent = cmp.Or(o.Categories.ParallelAgent, OffloadActionOffload)
	o.Categories.LightShell = cmp.Or(o.Categories.LightShell, OffloadActionLocal)
	o.CustomRules = strings.TrimSpace(o.CustomRules)
	return o
}

func (o OffloadConfig) ShouldSyncClientRules() bool {
	return o.SyncClientRules == nil || *o.SyncClientRules
}

func (o OffloadConfig) Validate() error {
	switch o.Mode {
	case "", OffloadAuto, OffloadAggressive, OffloadManual:
	default:
		return fmt.Errorf("offload.mode: invalid mode %q", o.Mode)
	}
	switch o.DefaultStrategy {
	case "", protocol.Auto, protocol.PreferNonWorkstation, protocol.LeastLoaded:
	default:
		return fmt.Errorf("offload.default_strategy: invalid strategy %q", o.DefaultStrategy)
	}
	for _, category := range []struct{ name, action string }{
		{"heavy_build_test", o.Categories.HeavyBuildTest},
		{"docker", o.Categories.Docker},
		{"browser_gui", o.Categories.BrowserGUI},
		{"parallel_agent", o.Categories.ParallelAgent},
		{"light_shell", o.Categories.LightShell},
	} {
		switch category.action {
		case "", OffloadActionAuto, OffloadActionOffload, OffloadActionLocal:
		default:
			return fmt.Errorf("offload.categories.%s: invalid action %q", category.name, category.action)
		}
	}
	return nil
}

// RenderPolicySummary describes the effective policy for MCP and managed client rules.
func (o OffloadConfig) RenderPolicySummary() string {
	o = o.Effective()
	modeGuidance := "按分类动作、节点能力和负载自动分流。"
	switch o.Mode {
	case OffloadAggressive:
		modeGuidance = "分类为自动判断时，优先考虑有余量的副机。"
	case OffloadManual:
		modeGuidance = "任务默认在本机执行。仅在用户明确要求时，参考下列分类派发副机。"
	}
	var summary strings.Builder
	fmt.Fprintf(&summary, "## 分流策略\n\n当前模式 `%s`。%s 默认调度策略 `%s`。\n\n", o.Mode, modeGuidance, o.DefaultStrategy)
	for _, category := range []struct{ name, action, tools string }{
		{"重型构建与测试", o.Categories.HeavyBuildTest, "`run_command` / `run_pipeline`"},
		{"Docker", o.Categories.Docker, "`run_command` / `run_pipeline`"},
		{"浏览器与 GUI", o.Categories.BrowserGUI, "`call_plugin_tool`"},
		{"并行 Agent", o.Categories.ParallelAgent, "`run_remote_agent` / `run_agent_workflow`"},
		{"轻量 Shell", o.Categories.LightShell, "`run_command`"},
	} {
		action := "自动判断"
		switch category.action {
		case OffloadActionOffload:
			action = "优先派发 Banyan 副机"
		case OffloadActionLocal:
			action = "留在主控本机"
		}
		fmt.Fprintf(&summary, "- %s — %s（%s）\n", category.name, action, category.tools)
	}
	summary.WriteString("\n允许分流时，优先利用副机独有的 Docker、GUI 或 GPU 能力。用 `require_caps` 声明所需能力，浏览器和 GUI 优先使用专用节点。可用副机离线或暂停时，自动回退到具备所需能力的本机。本机也缺少能力时，说明缺失的条件。")
	if o.CustomRules != "" {
		summary.WriteString("\n\n### 用户自定义补充规则\n\n")
		summary.WriteString(o.CustomRules)
	}
	return summary.String()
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
	cfg := legacyDefaults()
	var id [16]byte
	rand.Read(id[:])
	cfg.NodeID = "node-" + hex.EncodeToString(id[:])
	return cfg
}

// Files without node_id and config-less legacy launches must keep their old ID.
func legacyDefaults() Config {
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
	cfg := legacyDefaults()
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	// Decode an explicitly supplied labels map independently of the defaults.
	cfg.Labels = nil
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := cfg.Offload.Validate(); err != nil {
		return cfg, fmt.Errorf("validate %s: %w", path, err)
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
		available = windowsRunnerPlugins()
	case "linux-server":
		cfg.Role = protocol.Server
		cfg.Labels = map[string]string{"headless": "true"}
		available = linuxServerPlugins()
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
