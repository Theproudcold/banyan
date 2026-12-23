// Package protocol defines the JSON exchanged by the hub and workers.
package protocol

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"
)

type MessageType string

const (
	Register               MessageType = "register"
	RegisterAck            MessageType = "register_ack"
	Heartbeat              MessageType = "heartbeat"
	NodeUpdate             MessageType = "node_update"
	RefreshNode            MessageType = "refresh_node"
	RefreshNodeResult      MessageType = "refresh_node_result"
	GetNodeConfig          MessageType = "get_node_config"
	NodeConfigResult       MessageType = "node_config_result"
	UpdateNodeConfig       MessageType = "update_node_config"
	UpdateNodeConfigResult MessageType = "update_node_config_result"
	DispatchJob            MessageType = "dispatch_job"
	JobAckMessage          MessageType = "job_ack"
	JobLogChunk            MessageType = "job_log"
	JobResultMessage       MessageType = "job_result"
	CancelJob              MessageType = "cancel_job"
	KillSwitch             MessageType = "kill_switch"
	PluginDiscover         MessageType = "plugin_discover"
	PluginCall             MessageType = "plugin_call"
	PluginResult           MessageType = "plugin_result"
	ReadArtifact           MessageType = "read_artifact"
	ArtifactResult         MessageType = "artifact_result"
	FetchFiles             MessageType = "fetch_files"
	FetchFilesResult       MessageType = "fetch_files_result"
	ProbeReady             MessageType = "probe_ready"
	ProbeReadyResult       MessageType = "probe_ready_result"
	SyncRepo               MessageType = "sync_repo"
	SyncResult             MessageType = "sync_result"
	Error                  MessageType = "error"
)

const MaxJobLogChunkBytes = 16 << 10

type ProbeReadyRequest struct {
	JobID      string `json:"job_id"`
	Port       int    `json:"port"`
	TimeoutSec int    `json:"timeout_sec"`
}

type ProbeReadyResponse struct {
	JobID        string `json:"job_id"`
	Ready        bool   `json:"ready"`
	ReadyAddress string `json:"ready_address,omitempty"`
	JobEnded     bool   `json:"job_ended,omitempty"`
	Error        string `json:"error,omitempty"`
}

type JobLogPayload struct {
	JobID  string `json:"job_id"`
	Stream string `json:"stream,omitempty"`
	Chunk  string `json:"chunk"`
	Seq    uint64 `json:"seq"`
}

type Envelope struct {
	Type      MessageType     `json:"type"`
	RequestID string          `json:"request_id,omitempty"`
	NodeID    string          `json:"node_id,omitempty"`
	Timestamp time.Time       `json:"timestamp"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

func NewEnvelope(kind MessageType, requestID, nodeID string, payload any) (Envelope, error) {
	raw, err := json.Marshal(payload)
	return Envelope{kind, requestID, nodeID, time.Now().UTC(), raw}, err
}

const (
	Workstation = "workstation"
	Runner      = "runner"
	Server      = "server"
)

type NodeInfo struct {
	PeerGUIBusy bool           `json:"-"`
	Network     NetworkMetrics `json:"network,omitempty,omitzero"`
	Draining    bool           `json:"draining,omitempty"`
	Drained     bool           `json:"drained,omitempty"`
	NodeDrain   bool           `json:"node_drain,omitempty"`
	Negotiation
	TransportStats          *TransportStats   `json:"transport_stats,omitempty"`
	NodeID                  string            `json:"node_id"`
	DeviceFingerprint       string            `json:"device_fingerprint,omitempty"`
	HardwareFingerprint     string            `json:"hardware_fingerprint,omitempty"`
	HardwareChanged         bool              `json:"hardware_changed,omitempty"`
	Name                    string            `json:"name"`
	RemoteAddr              string            `json:"remote_addr,omitempty"`
	OS                      string            `json:"os"`
	Arch                    string            `json:"arch"`
	Role                    string            `json:"role"`
	Labels                  map[string]string `json:"labels"`
	Capabilities            []string          `json:"capabilities"`
	Plugins                 []PluginSummary   `json:"plugins"`
	Metrics                 NodeMetrics       `json:"metrics"`
	Online                  bool              `json:"online"`
	Paused                  bool              `json:"paused"`
	LastSeen                time.Time         `json:"last_seen"`
	WorkstationMaxCPU       float64           `json:"workstation_max_cpu"`
	WorkstationMinFreeMemMB uint64            `json:"workstation_min_free_mem_mb"`
	MaxConcurrentJobs       int               `json:"max_concurrent_jobs,omitempty"`
	KnownJobs               *[]string         `json:"known_jobs,omitempty"`
	Env                     *NodeEnvironment  `json:"env,omitempty"`
	Agents                  []AgentStatus     `json:"agents,omitempty"`
	CapabilityRev           uint64            `json:"capability_rev,omitempty"`
}

type NodeEnvironment struct {
	ToolVersions         map[string]string   `json:"tool_versions,omitempty"`
	WorkspaceRoot        string              `json:"workspace_root,omitempty"`
	AllowedTransferRoots []string            `json:"allowed_transfer_roots,omitempty"`
	DefaultShell         string              `json:"default_shell,omitempty"`
	Shells               []string            `json:"shells,omitempty"`
	Tools                []string            `json:"tools,omitempty"`
	Hostname             string              `json:"hostname,omitempty"`
	Devices              *DeviceCapabilities `json:"devices,omitempty"`
}

const (
	AgentReady       = "ready"
	AgentDegraded    = "degraded"
	AgentUnavailable = "unavailable"

	AuthAuthenticated   = "authenticated"
	AuthUnauthenticated = "unauthenticated"
	AuthUnknown         = "unknown"
)

type AgentStatus struct {
	Name       string    `json:"name"`
	Adapter    string    `json:"adapter"`
	Enabled    bool      `json:"enabled"`
	Status     string    `json:"status"`
	AuthStatus string    `json:"auth_status"`
	Version    string    `json:"version,omitempty"`
	BinPath    string    `json:"bin_path,omitempty"`
	Models     []string  `json:"models,omitempty"`
	Detail     string    `json:"detail,omitempty"`
	CheckedAt  time.Time `json:"checked_at,omitzero"`
}

type DeviceCapabilities struct {
	DockerReady     bool     `json:"docker_ready"`
	DockerDetail    string   `json:"docker_detail,omitempty"`
	ADBAuthorized   int      `json:"adb_authorized"`
	ADBUnauthorized int      `json:"adb_unauthorized"`
	GPUAvailable    bool     `json:"gpu_available"`
	GPUs            []string `json:"gpus,omitempty"`
}

type NodeUpdatePayload struct {
	Capabilities  []string         `json:"capabilities"`
	Agents        []AgentStatus    `json:"agents,omitempty"`
	Env           *NodeEnvironment `json:"env,omitempty"`
	CapabilityRev uint64           `json:"capability_rev"`
}

type RefreshNodeRequest struct {
	Deep bool `json:"deep,omitempty"`
}

type RefreshNodeResponse struct {
	NodeID        string           `json:"node_id"`
	Capabilities  []string         `json:"capabilities"`
	Agents        []AgentStatus    `json:"agents,omitempty"`
	Env           *NodeEnvironment `json:"env,omitempty"`
	CapabilityRev uint64           `json:"capability_rev"`
	Error         string           `json:"error,omitempty"`
}

type NodePluginSetting struct {
	Installed    bool     `json:"installed"`
	Name         string   `json:"name"`
	Label        string   `json:"label"`
	Description  string   `json:"description"`
	Capabilities []string `json:"capabilities,omitempty"`
	Tools        []string `json:"tools,omitempty"`
	Enabled      bool     `json:"enabled"`
	GUIExclusive bool     `json:"gui_exclusive"`
}

type NodeToolStatus struct {
	Name         string `json:"name"`
	Status       string `json:"status"`
	Detail       string `json:"detail,omitempty"`
	Authorized   int    `json:"authorized,omitempty"`
	Unauthorized int    `json:"unauthorized,omitempty"`
}

type NodeAgentSetting struct {
	Enabled *bool    `json:"enabled,omitempty"`
	Bin     string   `json:"bin,omitempty"`
	Args    []string `json:"args,omitempty"`
}

func (setting NodeAgentSetting) MarshalJSON() ([]byte, error) {
	type fields NodeAgentSetting
	var args *[]string
	if setting.Args != nil {
		args = &setting.Args
	}
	return json.Marshal(struct {
		fields
		Args *[]string `json:"args,omitempty"`
	}{fields(setting), args})
}

type GetNodeConfigRequest struct {
	IncludeTools bool `json:"include_tools"`
}

type NodeConfigSnapshot struct {
	PluginManagement        bool                        `json:"plugin_management,omitempty"`
	NodeID                  string                      `json:"node_id"`
	NodeName                string                      `json:"node_name"`
	OS                      string                      `json:"os"`
	Arch                    string                      `json:"arch"`
	Role                    string                      `json:"role"`
	WorkspaceRoot           string                      `json:"workspace_root"`
	MaxConcurrentJobs       int                         `json:"max_concurrent_jobs"`
	WorkstationMaxCPU       float64                     `json:"workstation_max_cpu"`
	WorkstationMinFreeMemMB uint64                      `json:"workstation_min_free_mem_mb"`
	CodexBin                string                      `json:"codex_bin"`
	CodexArgs               []string                    `json:"codex_args"`
	Agents                  map[string]NodeAgentSetting `json:"agents"`
	Plugins                 []NodePluginSetting         `json:"plugins"`
	Tools                   []NodeToolStatus            `json:"tools,omitempty"`
	AgentStatuses           []AgentStatus               `json:"agent_statuses"`
	Writable                bool                        `json:"writable"`
	ConfigRevision          uint64                      `json:"config_revision"`
	Error                   string                      `json:"error,omitempty"`
}

type UpdateNodeConfigRequest struct {
	PluginChange            *PluginChange `json:"plugin_change,omitempty"`
	NodeName                *string       `json:"node_name,omitempty"`
	WorkspaceRoot           *string       `json:"workspace_root,omitempty"`
	MaxConcurrentJobs       *int          `json:"max_concurrent_jobs,omitempty"`
	WorkstationMaxCPU       *float64      `json:"workstation_max_cpu,omitempty"`
	WorkstationMinFreeMemMB *uint64       `json:"workstation_min_free_mem_mb,omitempty"`
	CodexBin                *string       `json:"codex_bin,omitempty"`
	CodexArgs               *[]string     `json:"codex_args,omitempty"`
	// Agent patches inherit omitted fields. ReplaceAgents resets omitted editable
	// fields and removes overrides for agents missing from Agents.
	Agents        map[string]NodeAgentSetting `json:"agents,omitempty"`
	ReplaceAgents bool                        `json:"replace_agents,omitempty"`
	Plugins       map[string]bool             `json:"plugins,omitempty"`
}

// PluginChange edits one registration without transferring its private environment.
type PluginChange struct {
	Action       string    `json:"action"`
	Name         string    `json:"name"`
	Command      *string   `json:"command,omitempty"`
	Args         *[]string `json:"args,omitempty"`
	Capabilities *[]string `json:"capabilities,omitempty"`
	GUIExclusive *bool     `json:"gui_exclusive,omitempty"`
	TimeoutSec   *int      `json:"timeout_sec,omitempty"`
	Description  *string   `json:"description,omitempty"`
}

type UpdateNodeConfigResponse struct {
	NodeID   string              `json:"node_id"`
	Changed  bool                `json:"changed"`
	Reloaded bool                `json:"reloaded"`
	Config   *NodeConfigSnapshot `json:"config,omitempty"`
	Node     *NodeInfo           `json:"node,omitempty"`
	Error    string              `json:"error,omitempty"`
}

type ClusterEvent struct {
	Type          string          `json:"type"`
	Timestamp     time.Time       `json:"timestamp"`
	NodeID        string          `json:"node_id,omitempty"`
	JobID         string          `json:"job_id,omitempty"`
	WorkflowID    string          `json:"workflow_id,omitempty"`
	AlertID       string          `json:"alert_id,omitempty"`
	SessionID     string          `json:"session_id,omitempty"`
	ThreadRef     string          `json:"thread_ref,omitempty"`
	TriggerID     string          `json:"trigger_id,omitempty"`
	CapabilityRev uint64          `json:"capability_rev,omitempty"`
	Status        string          `json:"status,omitempty"`
	Summary       string          `json:"summary,omitempty"`
	Payload       json.RawMessage `json:"payload,omitempty"`
}

const (
	TriggerGitHub   = "github"
	TriggerCI       = "ci"
	TriggerIM       = "im"
	TriggerSchedule = "schedule"
	TriggerWebhook  = "webhook"
	TriggerCustom   = "custom"

	DecisionDispatched      = "dispatched"
	DecisionDirectRouted    = "direct_routed"
	DecisionWorkflowStarted = "workflow_started"
	DecisionDroppedFast     = "dropped_fast"
	DecisionDroppedSlow     = "dropped_slow"
	DecisionDeduped         = "deduped"
	DecisionPaused          = "paused"
	DecisionError           = "error"

	ThreadActive = "active"
	ThreadPaused = "paused"
	ThreadClosed = "closed"
)

type TriggerEvent struct {
	Source       string            `json:"source"`
	EventType    string            `json:"event_type"`
	ThreadRef    string            `json:"thread_ref,omitempty"`
	Repo         string            `json:"repo,omitempty"`
	RepoPath     string            `json:"repo_path,omitempty"`
	Sender       string            `json:"sender,omitempty"`
	Subject      string            `json:"subject,omitempty"`
	Body         string            `json:"body,omitempty"`
	URL          string            `json:"url,omitempty"`
	Labels       []string          `json:"labels,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
	DedupeKey    string            `json:"dedupe_key,omitempty"`
	Agent        string            `json:"agent,omitempty"`
	Model        string            `json:"model,omitempty"`
	Sandbox      string            `json:"sandbox,omitempty"`
	BypassFilter bool              `json:"bypass_filter,omitempty"`
}

type TriggerRecord struct {
	TriggerID   string       `json:"trigger_id"`
	Event       TriggerEvent `json:"event"`
	Decision    string       `json:"decision"`
	Rule        string       `json:"rule,omitempty"`
	Reason      string       `json:"reason,omitempty"`
	Path        string       `json:"path"`
	SessionID   string       `json:"session_id,omitempty"`
	JobID       string       `json:"job_id,omitempty"`
	WorkflowID  string       `json:"workflow_id,omitempty"`
	Agent       string       `json:"agent,omitempty"`
	NodeID      string       `json:"node_id,omitempty"`
	ReceivedAt  time.Time    `json:"received_at"`
	ProcessedAt time.Time    `json:"processed_at"`
}

type ThreadSubscription struct {
	ThreadRef      string    `json:"thread_ref"`
	Status         string    `json:"status"`
	SessionID      string    `json:"session_id"`
	Rule           string    `json:"rule,omitempty"`
	Repo           string    `json:"repo,omitempty"`
	RepoPath       string    `json:"repo_path,omitempty"`
	Agent          string    `json:"agent,omitempty"`
	Model          string    `json:"model,omitempty"`
	Sandbox        string    `json:"sandbox,omitempty"`
	NodeID         string    `json:"node_id,omitempty"`
	LastJobID      string    `json:"last_job_id,omitempty"`
	LastWorkflowID string    `json:"last_workflow_id,omitempty"`
	LastBranch     string    `json:"last_branch,omitempty"`
	TriggerCount   int       `json:"trigger_count"`
	Summary        string    `json:"summary,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	LastTriggerAt  time.Time `json:"last_trigger_at,omitzero"`
}

type ThreadDetail struct {
	ThreadSubscription
	Triggers []TriggerRecord `json:"triggers"`
	Session  *SessionDetail  `json:"session,omitempty"`
}

type RouterStats struct {
	TotalTriggers   int `json:"total_triggers"`
	Dispatched      int `json:"dispatched"`
	DirectRouted    int `json:"direct_routed"`
	WorkflowStarted int `json:"workflow_started"`
	DroppedFast     int `json:"dropped_fast"`
	DroppedSlow     int `json:"dropped_slow"`
	Deduped         int `json:"deduped"`
	Errors          int `json:"errors"`
}

type RouterStatus struct {
	Enabled       bool        `json:"enabled"`
	RuleCount     int         `json:"rule_count"`
	ScheduleCount int         `json:"schedule_count"`
	ActiveThreads int         `json:"active_threads"`
	TotalThreads  int         `json:"total_threads"`
	LLMConfigured bool        `json:"llm_configured"`
	Stats         RouterStats `json:"stats"`
}

type PluginSummary struct {
	Name         string   `json:"name"`
	Capabilities []string `json:"capabilities,omitempty"`
	GUIExclusive bool     `json:"gui_exclusive"`
	Description  string   `json:"description,omitempty"`
}

type NodeMetrics struct {
	Activity             *JobActivity    `json:"job_activity,omitempty"`
	RTTMillis            float64         `json:"rtt_ms,omitempty"`
	TransportStats       *TransportStats `json:"transport_stats,omitempty"`
	CPUPercent           float64         `json:"cpu_percent"`
	MemTotalMB           uint64          `json:"mem_total_mb"`
	MemUsedMB            uint64          `json:"mem_used_mb"`
	MemFreeMB            uint64          `json:"mem_free_mb"`
	ActiveJobs           int             `json:"active_jobs"`
	GUIBusy              bool            `json:"gui_busy"`
	InteractiveDesktopOK bool            `json:"interactive_desktop_ok"`
	DesktopWarning       string          `json:"desktop_warning,omitempty"`
}

const (
	Auto                 = "auto"
	LeastLoaded          = "least_loaded"
	PreferNonWorkstation = "prefer_non_workstation"
)

type ScheduleSelector struct {
	RequireTools  []string `json:"require_tools,omitempty"`
	InputBytes    uint64   `json:"estimated_input_bytes,omitempty"`
	OutputBytes   uint64   `json:"estimated_output_bytes,omitempty"`
	TargetNode    string   `json:"target_node,omitempty"`
	OS            string   `json:"os,omitempty"`
	RequireCaps   []string `json:"require_caps,omitempty"`
	RequirePlugin string   `json:"require_plugin,omitempty"`
	Strategy      string   `json:"strategy,omitempty"`
}

func RequiresGUI(capabilities []string) bool {
	for _, capability := range capabilities {
		switch capability {
		case "gui", "desktop", "browser", "mobile":
			return true
		}
	}
	return false
}

const (
	Command          = "command"
	Pipeline         = "pipeline"
	RemoteCodex      = "remote_codex"
	RemoteAgent      = "remote_agent"
	PluginJob        = "plugin_call"
	SyncRepoJob      = "sync_repo"
	TransferFilesJob = "transfer_files"

	Dispatched = "dispatched"
	Running    = "running"
	Cancelling = "cancelling"
	Succeeded  = "succeeded"
	Failed     = "failed"
	Cancelled  = "cancelled"
	Skipped    = "skipped"

	FailureTransport = "transport"  // Hub lost link / worker restarted / no result received
	FailureExecError = "exec_error" // Delivered & returned, but remote setup/launch failed
	FailureTimeout   = "timeout"    // Delivered & returned, but remote command/agent timed out
	FailureExitCode  = "exit_code"  // Delivered & returned, remote process/plugin returned non-zero exit code
)

// HasJobLog reports whether the worker writes a text artifact named by job ID.
func HasJobLog(kind string) bool {
	return kind == Command || kind == Pipeline || kind == RemoteCodex || kind == RemoteAgent
}

const MaxStdinBytes = 1 << 20

func ValidShell(shell string) bool {
	switch shell {
	case "", "auto", "pwsh", "powershell", "cmd", "sh", "bash":
		return true
	default:
		return false
	}
}

func ValidateCommandOptions(shell string, args []string, stdin string) error {
	switch {
	case !ValidShell(shell):
		return errors.New("invalid shell")
	case shell != "" && len(args) > 0:
		return errors.New("args cannot be combined with shell mode")
	case len(stdin) > MaxStdinBytes:
		return errors.New("stdin exceeds the 1 MiB limit")
	default:
		return nil
	}
}

const (
	OriginMCP     = "mcp"
	OriginDesktop = "desktop"
	OriginWeb     = "web"
	OriginCLI     = "cli"
	OriginAPI     = "api"
)

type JobRequest struct {
	WatchOptions
	JobID        string            `json:"job_id,omitempty"`
	Kind         string            `json:"kind"`
	Command      string            `json:"command,omitempty"`
	Args         []string          `json:"args,omitempty"`
	Shell        string            `json:"shell,omitempty"`
	Stdin        string            `json:"stdin,omitempty"`
	Dir          string            `json:"dir,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	TimeoutSec   int               `json:"timeout_sec,omitempty"`
	Selector     ScheduleSelector  `json:"selector,omitempty"`
	GUIExclusive bool              `json:"gui_exclusive,omitempty"`
	Payload      json.RawMessage   `json:"payload,omitempty"`
	SessionID    string            `json:"session_id,omitempty"`
	SessionTitle string            `json:"session_title,omitempty"`
	ParentJobID  string            `json:"parent_job_id,omitempty"`
	ThreadRef    string            `json:"thread_ref,omitempty"`
}

type JobResult struct {
	JobID             string               `json:"job_id"`
	Status            string               `json:"status"`
	RawBytes          uint64               `json:"raw_bytes"`
	ReturnedBytes     uint64               `json:"returned_bytes"`
	SavedBytes        uint64               `json:"saved_bytes"`
	ArtifactID        string               `json:"artifact_id,omitempty"`
	ExitCode          int                  `json:"exit_code"`
	RawExitCode       *int                 `json:"raw_exit_code,omitempty"`
	FailureReason     string               `json:"failure_reason,omitempty"`
	RecoveryHint      string               `json:"recovery_hint,omitempty"`
	FailureKind       string               `json:"failure_kind,omitempty"`
	DurationMS        int64                `json:"duration_ms"`
	Summary           string               `json:"summary,omitempty"`
	ErrorHighlights   []string             `json:"error_highlights,omitempty"`
	DiffPatch         string               `json:"diff_patch,omitempty"`
	DiffBytes         int                  `json:"diff_bytes,omitempty"`
	DiffPatchEncoding string               `json:"diff_patch_encoding,omitempty"`
	DiffArtifactID    string               `json:"diff_artifact_id,omitempty"`
	ChangedFiles      []string             `json:"changed_files,omitempty"`
	Steps             []PipelineStepResult `json:"steps,omitempty"`
	Plugin            *PluginOutput        `json:"plugin,omitempty"`
	Sync              *SyncResponse        `json:"sync,omitempty"`
	Transfer          *TransferResult      `json:"transfer,omitempty"`
	Agent             string               `json:"agent,omitempty"`
	Model             string               `json:"model,omitempty"`
	// These fields are populated only on Hub wait responses.
	Ready       *bool  `json:"ready,omitempty"`
	ReadyPort   int    `json:"ready_port,omitempty"`
	MatchedLine string `json:"matched_line,omitempty"`
	LiveTail    string `json:"live_tail,omitempty"`
}

type TransferFile struct {
	Path       string `json:"path"`
	Data       string `json:"data,omitempty"`
	Encoding   string `json:"encoding,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	Executable bool   `json:"executable,omitempty"`
	Delete     bool   `json:"delete,omitempty"`
}

type TransferRequest struct {
	TargetDir     string           `json:"target_dir"`
	SourceDir     string           `json:"source_dir,omitempty"`
	Paths         []string         `json:"paths,omitempty"`
	GitDirty      bool             `json:"git_dirty,omitempty"`
	Files         []TransferFile   `json:"files,omitempty"`
	Patch         string           `json:"patch,omitempty"`
	PatchEncoding string           `json:"patch_encoding,omitempty"`
	PatchSHA256   string           `json:"patch_sha256,omitempty"`
	DryRun        bool             `json:"dry_run,omitempty"`
	Selector      ScheduleSelector `json:"selector,omitempty"`
}

type TransferPayload struct {
	TransferRequest
	Warnings []string `json:"warnings,omitempty"`
}

type TransferFileResult struct {
	Path      string `json:"path"`
	Action    string `json:"action"`
	SizeBytes int    `json:"size_bytes,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
}

type TransferResult struct {
	TargetDir    string               `json:"target_dir"`
	DryRun       bool                 `json:"dry_run,omitempty"`
	PatchApplied bool                 `json:"patch_applied,omitempty"`
	PatchSHA256  string               `json:"patch_sha256,omitempty"`
	Files        []TransferFileResult `json:"files,omitempty"`
	TotalBytes   uint64               `json:"total_bytes"`
	Warnings     []string             `json:"warnings,omitempty"`
}

type FetchFilesRequest struct {
	Mode      string           `json:"mode"`
	SourceDir string           `json:"source_dir"`
	Path      string           `json:"path,omitempty"`
	Paths     []string         `json:"paths,omitempty"`
	DestDir   string           `json:"dest_dir,omitempty"`
	MaxDepth  int              `json:"max_depth,omitempty"`
	Glob      string           `json:"glob,omitempty"`
	Offset    int              `json:"offset,omitempty"`
	Limit     int              `json:"limit,omitempty"`
	Tail      bool             `json:"tail,omitempty"`
	Grep      string           `json:"grep,omitempty"`
	Raw       bool             `json:"raw,omitempty"`
	DryRun    bool             `json:"dry_run,omitempty"`
	Selector  ScheduleSelector `json:"selector,omitempty"`
}

type FetchEntry struct {
	Path      string    `json:"path"`
	Type      string    `json:"type"`
	SizeBytes int64     `json:"size_bytes,omitempty"`
	ModTime   time.Time `json:"mod_time,omitempty,omitzero"`
}

type FetchedFile struct {
	Path       string `json:"path"`
	Action     string `json:"action,omitempty"`
	SizeBytes  int    `json:"size_bytes,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	Executable bool   `json:"executable,omitempty"`
	MIMEType   string `json:"mime_type,omitempty"`
	Data       string `json:"data,omitempty"`
	Encoding   string `json:"encoding,omitempty"`
}

type FetchFilesResponse struct {
	NodeID       string        `json:"node_id,omitempty"`
	Mode         string        `json:"mode,omitempty"`
	SourceDir    string        `json:"source_dir,omitempty"`
	DestDir      string        `json:"dest_dir,omitempty"`
	DryRun       bool          `json:"dry_run,omitempty"`
	Entries      []FetchEntry  `json:"entries,omitempty"`
	Path         string        `json:"path,omitempty"`
	Lines        []string      `json:"lines,omitempty"`
	TotalLines   int           `json:"total_lines,omitempty"`
	StartOffset  int           `json:"start_offset,omitempty"`
	NextOffset   int           `json:"next_offset,omitempty"`
	LinesClipped bool          `json:"lines_clipped,omitempty"`
	Truncated    bool          `json:"truncated,omitempty"`
	SizeBytes    int64         `json:"size_bytes,omitempty"`
	SHA256       string        `json:"sha256,omitempty"`
	MIMEType     string        `json:"mime_type,omitempty"`
	Encoding     string        `json:"encoding,omitempty"`
	Data         string        `json:"data,omitempty"`
	Files        []FetchedFile `json:"files,omitempty"`
	TotalBytes   uint64        `json:"total_bytes,omitempty"`
	Error        string        `json:"error,omitempty"`
	NotFound     bool          `json:"not_found,omitempty"`
}

type SyncPayload struct {
	RepoID       string        `json:"repo_id"`
	HEAD         string        `json:"head"`
	Branch       string        `json:"branch,omitempty"`
	DiffPatch    []byte        `json:"diff_patch,omitempty"`
	Untracked    []OverlayFile `json:"untracked,omitempty"`
	SnapshotHash string        `json:"snapshot_hash"`
	Warnings     []string      `json:"warnings,omitempty"`
	Bundle       string        `json:"bundle,omitempty"`
}

type OverlayFile struct {
	Path       string `json:"path"`
	Data       []byte `json:"data"`
	Executable bool   `json:"executable,omitempty"`
}

type SyncRequest struct {
	RepoPath       string           `json:"repo_path,omitempty"`
	IncludeOverlay bool             `json:"include_overlay,omitempty"`
	Selector       ScheduleSelector `json:"selector,omitempty"`
	Snapshot       *SyncPayload     `json:"snapshot,omitempty"`
}

type SyncProbe struct {
	RepoID string `json:"repo_id"`
	HEAD   string `json:"head"`
}

type SyncResponse struct {
	RepoID       string   `json:"repo_id,omitempty"`
	HEAD         string   `json:"head,omitempty"`
	Branch       string   `json:"branch,omitempty"`
	SourceBranch string   `json:"source_branch,omitempty"`
	SnapshotHash string   `json:"snapshot_hash,omitempty"`
	HasHEAD      bool     `json:"has_head"`
	KnownCommits []string `json:"known_commits,omitempty"`
	Unchanged    bool     `json:"unchanged,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
	Error        string   `json:"error,omitempty"`
}

type PipelineRequest struct {
	WatchOptions
	RepoPath       string           `json:"repo_path,omitempty"`
	IncludeOverlay bool             `json:"include_overlay,omitempty"`
	Selector       ScheduleSelector `json:"selector,omitempty"`
	GUIExclusive   bool             `json:"gui_exclusive,omitempty"`
	TimeoutSec     int              `json:"timeout_sec,omitempty"`
	Steps          []PipelineStep   `json:"steps"`
	Snapshot       *SyncPayload     `json:"snapshot,omitempty"`
}

type PipelineStep struct {
	Name       string            `json:"name,omitempty"`
	Command    string            `json:"command"`
	Args       []string          `json:"args,omitempty"`
	Shell      string            `json:"shell,omitempty"`
	Stdin      string            `json:"stdin,omitempty"`
	Dir        string            `json:"dir,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	TimeoutSec int               `json:"timeout_sec,omitempty"`
}

type PipelineStepResult struct {
	RawExitCode   *int   `json:"raw_exit_code,omitempty"`
	FailureReason string `json:"failure_reason,omitempty"`
	Name          string `json:"name"`
	Status        string `json:"status"`
	ExitCode      int    `json:"exit_code"`
}

type RemoteCodexRequest struct {
	RepoPath   string           `json:"repo_path,omitempty"`
	Prompt     string           `json:"prompt"`
	TimeoutSec int              `json:"timeout_sec,omitempty"`
	Sandbox    string           `json:"sandbox,omitempty"`
	ExtraArgs  []string         `json:"extra_args,omitempty"`
	Selector   ScheduleSelector `json:"selector,omitempty"`
	Snapshot   *SyncPayload     `json:"snapshot,omitempty"`
}

func (request RemoteCodexRequest) SandboxMode() (string, error) {
	return sandboxMode(request.Sandbox)
}

type RemoteAgentRequest struct {
	Agent          string           `json:"agent"`
	RepoPath       string           `json:"repo_path,omitempty"`
	IncludeOverlay bool             `json:"include_overlay,omitempty"`
	Prompt         string           `json:"prompt"`
	Model          string           `json:"model,omitempty"`
	TimeoutSec     int              `json:"timeout_sec,omitempty"`
	Sandbox        string           `json:"sandbox,omitempty"`
	ExtraArgs      []string         `json:"extra_args,omitempty"`
	Selector       ScheduleSelector `json:"selector,omitempty"`
	Snapshot       *SyncPayload     `json:"snapshot,omitempty"`
	ContinueJobID  string           `json:"continue_job_id,omitempty"`
	BaseBranch     string           `json:"base_branch,omitempty"`
}

func (request RemoteAgentRequest) SandboxMode() (string, error) {
	return sandboxMode(request.Sandbox)
}

const (
	WorkflowRelay  = "relay"
	WorkflowFanout = "fanout"
)

type WorkflowStageSpec struct {
	Name       string           `json:"name,omitempty"`
	Agent      string           `json:"agent"`
	Prompt     string           `json:"prompt,omitempty"`
	Model      string           `json:"model,omitempty"`
	Sandbox    string           `json:"sandbox,omitempty"`
	TimeoutSec int              `json:"timeout_sec,omitempty"`
	ExtraArgs  []string         `json:"extra_args,omitempty"`
	Selector   ScheduleSelector `json:"selector,omitempty"`
}

type WorkflowRequest struct {
	Mode           string              `json:"mode"`
	RepoPath       string              `json:"repo_path"`
	Prompt         string              `json:"prompt,omitempty"`
	IncludeOverlay bool                `json:"include_overlay,omitempty"`
	StopOnFailure  *bool               `json:"stop_on_failure,omitempty"`
	PassSummary    *bool               `json:"pass_summary,omitempty"`
	MaxParallel    int                 `json:"max_parallel,omitempty"`
	Stages         []WorkflowStageSpec `json:"stages"`
	SessionID      string              `json:"session_id,omitempty"`
	SessionTitle   string              `json:"session_title,omitempty"`
	ThreadRef      string              `json:"thread_ref,omitempty"`
}

type WorkflowStageResult struct {
	Index             int      `json:"index"`
	Name              string   `json:"name"`
	Agent             string   `json:"agent"`
	Model             string   `json:"model,omitempty"`
	NodeID            string   `json:"node_id,omitempty"`
	JobID             string   `json:"job_id,omitempty"`
	Status            string   `json:"status"`
	Branch            string   `json:"branch,omitempty"`
	DurationMS        int64    `json:"duration_ms,omitempty"`
	ChangedFiles      []string `json:"changed_files,omitempty"`
	DiffBytes         int      `json:"diff_bytes,omitempty"`
	DiffPatch         string   `json:"diff_patch,omitempty"`
	DiffPatchEncoding string   `json:"diff_patch_encoding,omitempty"`
	DiffArtifactID    string   `json:"diff_artifact_id,omitempty"`
	Summary           string   `json:"summary,omitempty"`
	ErrorHighlights   []string `json:"error_highlights,omitempty"`
	Error             string   `json:"error,omitempty"`
}

const (
	WatchdogStalled         = "stalled"
	WatchdogDispatchTimeout = "dispatch_timeout"
	WatchdogErrorLoop       = "error_loop"
	WatchdogNodeOffline     = "node_offline"

	WatchdogActionAlert  = "alert"
	WatchdogActionCancel = "cancel"
	WatchdogActionRetry  = "retry"
)

type WatchdogAlert struct {
	ResolvedAt       time.Time `json:"resolved_at,omitzero"`
	AlertID          string    `json:"alert_id"`
	Kind             string    `json:"kind"`
	JobID            string    `json:"job_id"`
	NodeID           string    `json:"node_id"`
	SessionID        string    `json:"session_id,omitempty"`
	Agent            string    `json:"agent,omitempty"`
	Severity         string    `json:"severity"`
	Detail           string    `json:"detail"`
	SampleLine       string    `json:"sample_line,omitempty"`
	ActionTaken      string    `json:"action_taken"`
	ReplacementJobID string    `json:"replacement_job_id,omitempty"`
	Acknowledged     bool      `json:"acknowledged"`
	DetectedAt       time.Time `json:"detected_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

type WatchdogJobHealth struct {
	ProcessRunning  bool     `json:"process_running,omitempty"`
	PortReady       bool     `json:"port_ready,omitempty"`
	StallTimeoutSec int      `json:"stall_timeout_sec,omitempty"`
	JobID           string   `json:"job_id"`
	Title           string   `json:"title,omitempty"`
	CancelOnPause   bool     `json:"cancel_on_pause,omitempty"`
	NodeID          string   `json:"node_id"`
	Kind            string   `json:"kind"`
	Agent           string   `json:"agent,omitempty"`
	Status          string   `json:"status"`
	IdleSec         int64    `json:"idle_sec"`
	OutputBytes     uint64   `json:"output_bytes"`
	NodeOnline      bool     `json:"node_online"`
	Anomalies       []string `json:"anomalies,omitempty"`
}

type WatchdogStatus struct {
	Health               []HealthRow         `json:"health,omitempty"`
	Enabled              bool                `json:"enabled"`
	Action               string              `json:"action"`
	ScanIntervalSec      int                 `json:"scan_interval_sec"`
	StallTimeoutSec      int                 `json:"stall_timeout_sec"`
	DispatchTimeoutSec   int                 `json:"dispatch_timeout_sec"`
	OfflineGraceSec      int                 `json:"offline_grace_sec"`
	RepeatErrorThreshold int                 `json:"repeat_error_threshold"`
	MaxRetries           int                 `json:"max_retries"`
	ScanCount            uint64              `json:"scan_count"`
	LastScanAt           time.Time           `json:"last_scan_at,omitzero"`
	ActiveJobs           []WatchdogJobHealth `json:"active_jobs"`
	Alerts               []WatchdogAlert     `json:"alerts"`
}

type FileOverlap struct {
	Path   string   `json:"path"`
	Stages []string `json:"stages"`
}

type WorkflowRecord struct {
	WorkflowID   string                `json:"workflow_id"`
	Mode         string                `json:"mode"`
	Status       string                `json:"status"`
	SessionID    string                `json:"session_id,omitempty"`
	ThreadRef    string                `json:"thread_ref,omitempty"`
	RepoPath     string                `json:"repo_path,omitempty"`
	Stages       []WorkflowStageResult `json:"stages"`
	FileOverlaps []FileOverlap         `json:"file_overlaps,omitempty"`
	Error        string                `json:"error,omitempty"`
	CreatedAt    time.Time             `json:"created_at"`
	UpdatedAt    time.Time             `json:"updated_at"`
}

func (w WorkflowRecord) Terminal() bool {
	return w.Status == Succeeded || w.Status == Failed || w.Status == Cancelled
}

func sandboxMode(sandbox string) (string, error) {
	switch sandbox {
	case "":
		return "workspace-write", nil
	case "workspace-write", "read-only", "danger-full-access":
		return sandbox, nil
	default:
		return "", errors.New("sandbox must be workspace-write, read-only or danger-full-access")
	}
}

type ReadArtifactRequest struct {
	ArtifactID string `json:"artifact_id"`
	Kind       string `json:"kind,omitempty"`
	OffsetLine int    `json:"offset_line"`
	LimitLines int    `json:"limit_lines"`
	Grep       string `json:"grep,omitempty"`
	Tail       bool   `json:"tail,omitempty"`
}

type ReadArtifactResponse struct {
	ArtifactID   string   `json:"artifact_id"`
	Lines        []string `json:"lines"`
	TotalLines   int      `json:"total_lines"`
	StartOffset  int      `json:"start_offset,omitempty"`
	NextOffset   int      `json:"next_offset,omitempty"`
	LinesClipped bool     `json:"lines_clipped,omitempty"`
	Truncated    bool     `json:"truncated"`
	MIMEType     string   `json:"mime_type,omitempty"`
	Data         string   `json:"data,omitempty"`
	SizeBytes    int      `json:"size_bytes,omitempty"`
	Error        string   `json:"error,omitempty"`
	NotFound     bool     `json:"not_found,omitempty"`
}

func (result JobResult) Terminal() bool {
	return result.Status == Succeeded || result.Status == Failed || result.Status == Cancelled
}

func (result JobResult) NormalizedFailureKind() string {
	if result.Status != Failed {
		return ""
	}
	if result.FailureKind != "" {
		return result.FailureKind
	}
	if result.ExitCode > 0 {
		return FailureExitCode
	}
	return FailureTransport
}

func (result JobResult) ExitedNonZero() bool {
	return result.NormalizedFailureKind() == FailureExitCode
}

func (result JobResult) TransportFailed() bool {
	return result.NormalizedFailureKind() == FailureTransport
}

func (result JobResult) DeliveryFailed() bool {
	return result.TransportFailed()
}

type JobRecord struct {
	JobResult
	NodeID         string      `json:"node_id"`
	DeliveryPath   string      `json:"delivery_path,omitempty"`
	DeliveryRegion string      `json:"delivery_region,omitempty"`
	Request        JobRequest  `json:"request"`
	CreatedAt    time.Time   `json:"created_at"`
	StartedAt    time.Time   `json:"started_at,omitzero"`
	UpdatedAt    time.Time   `json:"updated_at"`
	Session      *JobSession `json:"session,omitempty"`
	LastOutputAt time.Time   `json:"last_output_at,omitzero"`
	OutputBytes  uint64      `json:"output_bytes,omitempty"`
}

type JobSession struct {
	ID         string `json:"id,omitempty"`
	Explicit   bool   `json:"explicit,omitempty"`
	Origin     string `json:"origin,omitempty"`
	ClientName string `json:"client_name,omitempty"`
	Title      string `json:"title,omitempty"`
	Workspace  string `json:"workspace,omitempty"`
	ThreadRef  string `json:"thread_ref,omitempty"`
}

type SessionSummary struct {
	SessionID        string    `json:"session_id,omitempty"`
	Explicit         bool      `json:"explicit,omitempty"`
	Origin           string    `json:"origin,omitempty"`
	ClientName       string    `json:"client_name,omitempty"`
	Title            string    `json:"title,omitempty"`
	Workspace        string    `json:"workspace,omitempty"`
	ThreadRef        string    `json:"thread_ref,omitempty"`
	Status           string    `json:"status,omitempty"`
	NodeIDs          []string  `json:"node_ids,omitempty"`
	ActiveCount      int       `json:"active_count,omitempty"`
	JobCount            int       `json:"job_count,omitempty"`
	FailedCount         int       `json:"failed_count,omitempty"`
	DeliveryFailedCount int       `json:"delivery_failed_count,omitempty"`
	NonZeroCount        int       `json:"non_zero_count,omitempty"`
	RemoteErrorCount    int       `json:"remote_error_count,omitempty"`
	LatestExitCode      int       `json:"latest_exit_code,omitempty"`
	LatestFailureKind   string    `json:"latest_failure_kind,omitempty"`
	DiffCount           int       `json:"diff_count,omitempty"`
	ImageCount       int       `json:"image_count,omitempty"`
	ChangedFileCount int       `json:"changed_file_count,omitempty"`
	LatestJobID      string    `json:"latest_job_id,omitempty"`
	LatestKind       string    `json:"latest_kind,omitempty"`
	LatestCommand    string    `json:"latest_command,omitempty"`
	LatestStatus     string    `json:"latest_status,omitempty"`
	ErrorSummary     string    `json:"error_summary,omitempty"`
	TotalRawBytes    uint64    `json:"total_raw_bytes,omitempty"`
	TotalSavedBytes  uint64    `json:"total_saved_bytes,omitempty"`
	CreatedAt        time.Time `json:"created_at,omitempty,omitzero"`
	UpdatedAt        time.Time `json:"updated_at,omitempty,omitzero"`
}

type SessionDetail struct {
	SessionSummary
	Jobs []JobRecord `json:"jobs"`
}

type CancelSessionResponse struct {
	SessionID string      `json:"session_id,omitempty"`
	Cancelled []JobRecord `json:"cancelled,omitempty"`
}

type JobAck struct {
	JobID string `json:"job_id"`
}

type PauseState struct {
	Negotiation
	GlobalPaused bool     `json:"global_paused"`
	NodePaused   bool     `json:"node_paused"`
	CancelJobs   []string `json:"cancel_jobs,omitempty"`
}

var (
	jobIDPattern     = regexp.MustCompile(`^[a-f0-9]{32}$`)
	sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
)

func ValidJobID(id string) bool {
	return jobIDPattern.MatchString(id)
}

func ValidSessionID(id string) bool {
	return len(id) >= 1 && len(id) <= 128 && !strings.Contains(id, "..") && sessionIDPattern.MatchString(id)
}

// CleanSessionText removes control characters and caps the number of runes.
func CleanSessionText(value string, limit int) string {
	value = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, value))
	count := 0
	for i := range value {
		if count == limit {
			return strings.TrimSpace(value[:i])
		}
		count++
	}
	return value
}
