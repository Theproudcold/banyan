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
	PathFailure            MessageType = "path_failure"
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
	case "", "auto", "pwsh", "powershell", "cmd", "sh", "bash", "zsh":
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
	CreatedAt      time.Time   `json:"created_at"`
	StartedAt      time.Time   `json:"started_at,omitzero"`
	UpdatedAt      time.Time   `json:"updated_at"`
	Session        *JobSession `json:"session,omitempty"`
	LastOutputAt   time.Time   `json:"last_output_at,omitzero"`
	OutputBytes    uint64      `json:"output_bytes,omitempty"`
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
	SessionID           string    `json:"session_id,omitempty"`
	Explicit            bool      `json:"explicit,omitempty"`
	Origin              string    `json:"origin,omitempty"`
	ClientName          string    `json:"client_name,omitempty"`
	Title               string    `json:"title,omitempty"`
	Workspace           string    `json:"workspace,omitempty"`
	ThreadRef           string    `json:"thread_ref,omitempty"`
	Status              string    `json:"status,omitempty"`
	NodeIDs             []string  `json:"node_ids,omitempty"`
	ActiveCount         int       `json:"active_count,omitempty"`
	JobCount            int       `json:"job_count,omitempty"`
	FailedCount         int       `json:"failed_count,omitempty"`
	DeliveryFailedCount int       `json:"delivery_failed_count,omitempty"`
	NonZeroCount        int       `json:"non_zero_count,omitempty"`
	RemoteErrorCount    int       `json:"remote_error_count,omitempty"`
	LatestExitCode      int       `json:"latest_exit_code,omitempty"`
	LatestFailureKind   string    `json:"latest_failure_kind,omitempty"`
	DiffCount           int       `json:"diff_count,omitempty"`
	ImageCount          int       `json:"image_count,omitempty"`
	ChangedFileCount    int       `json:"changed_file_count,omitempty"`
	LatestJobID         string    `json:"latest_job_id,omitempty"`
	LatestKind          string    `json:"latest_kind,omitempty"`
	LatestCommand       string    `json:"latest_command,omitempty"`
	LatestStatus        string    `json:"latest_status,omitempty"`
	ErrorSummary        string    `json:"error_summary,omitempty"`
	TotalRawBytes       uint64    `json:"total_raw_bytes,omitempty"`
	TotalSavedBytes     uint64    `json:"total_saved_bytes,omitempty"`
	CreatedAt           time.Time `json:"created_at,omitempty,omitzero"`
	UpdatedAt           time.Time `json:"updated_at,omitempty,omitzero"`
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

// PathOffer is only sent in the authenticated registration acknowledgement.
type PathOffer struct {
	Session   string   `json:"session"`
	Addresses []string `json:"addresses,omitempty"`
	TLS       bool     `json:"tls,omitempty"`
	Punch     bool     `json:"punch,omitempty"`
}

type PauseState struct {
	Negotiation
	Paths        *PathOffer `json:"paths,omitempty"`
	GlobalPaused bool       `json:"global_paused"`
	NodePaused   bool       `json:"node_paused"`
	CancelJobs   []string   `json:"cancel_jobs,omitempty"`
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
