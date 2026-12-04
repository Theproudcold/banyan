// Package protocol defines the JSON exchanged by the hub and workers.
package protocol

import (
	"encoding/json"
	"errors"
	"regexp"
	"time"
)

type MessageType string

const (
	Register         MessageType = "register"
	RegisterAck      MessageType = "register_ack"
	Heartbeat        MessageType = "heartbeat"
	DispatchJob      MessageType = "dispatch_job"
	JobAckMessage    MessageType = "job_ack"
	JobResultMessage MessageType = "job_result"
	CancelJob        MessageType = "cancel_job"
	KillSwitch       MessageType = "kill_switch"
	PluginDiscover   MessageType = "plugin_discover"
	PluginCall       MessageType = "plugin_call"
	PluginResult     MessageType = "plugin_result"
	ReadArtifact     MessageType = "read_artifact"
	ArtifactResult   MessageType = "artifact_result"
	SyncRepo         MessageType = "sync_repo"
	SyncResult       MessageType = "sync_result"
	Error            MessageType = "error"
)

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
	NodeID                  string            `json:"node_id"`
	Name                    string            `json:"name"`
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
}

type PluginSummary struct {
	Name         string   `json:"name"`
	Capabilities []string `json:"capabilities,omitempty"`
	GUIExclusive bool     `json:"gui_exclusive"`
	Description  string   `json:"description,omitempty"`
}

type NodeMetrics struct {
	CPUPercent           float64 `json:"cpu_percent"`
	MemTotalMB           uint64  `json:"mem_total_mb"`
	MemUsedMB            uint64  `json:"mem_used_mb"`
	MemFreeMB            uint64  `json:"mem_free_mb"`
	ActiveJobs           int     `json:"active_jobs"`
	GUIBusy              bool    `json:"gui_busy"`
	InteractiveDesktopOK bool    `json:"interactive_desktop_ok"`
	DesktopWarning       string  `json:"desktop_warning,omitempty"`
}

const (
	Auto                 = "auto"
	LeastLoaded          = "least_loaded"
	PreferNonWorkstation = "prefer_non_workstation"
)

type ScheduleSelector struct {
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
	Command     = "command"
	Pipeline    = "pipeline"
	RemoteCodex = "remote_codex"
	PluginJob   = "plugin_call"
	SyncRepoJob = "sync_repo"

	Dispatched = "dispatched"
	Running    = "running"
	Cancelling = "cancelling"
	Succeeded  = "succeeded"
	Failed     = "failed"
	Cancelled  = "cancelled"
)

type JobRequest struct {
	JobID        string            `json:"job_id,omitempty"`
	Kind         string            `json:"kind"`
	Command      string            `json:"command,omitempty"`
	Args         []string          `json:"args,omitempty"`
	Dir          string            `json:"dir,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	Selector     ScheduleSelector  `json:"selector,omitempty"`
	GUIExclusive bool              `json:"gui_exclusive,omitempty"`
	Payload      json.RawMessage   `json:"payload,omitempty"`
}

type JobResult struct {
	JobID             string               `json:"job_id"`
	Status            string               `json:"status"`
	RawBytes          uint64               `json:"raw_bytes"`
	ReturnedBytes     uint64               `json:"returned_bytes"`
	SavedBytes        uint64               `json:"saved_bytes"`
	ArtifactID        string               `json:"artifact_id,omitempty"`
	ExitCode          int                  `json:"exit_code"`
	DurationMS        int64                `json:"duration_ms"`
	Summary           string               `json:"summary,omitempty"`
	ErrorHighlights   []string             `json:"error_highlights,omitempty"`
	DiffPatch         string               `json:"diff_patch,omitempty"`
	DiffPatchEncoding string               `json:"diff_patch_encoding,omitempty"`
	DiffArtifactID    string               `json:"diff_artifact_id,omitempty"`
	ChangedFiles      []string             `json:"changed_files,omitempty"`
	Steps             []PipelineStepResult `json:"steps,omitempty"`
	Plugin            *PluginOutput        `json:"plugin,omitempty"`
	Sync              *SyncResponse        `json:"sync,omitempty"`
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
	Unchanged    bool     `json:"unchanged,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
	Error        string   `json:"error,omitempty"`
}

type PipelineRequest struct {
	RepoPath       string           `json:"repo_path,omitempty"`
	IncludeOverlay bool             `json:"include_overlay,omitempty"`
	Selector       ScheduleSelector `json:"selector,omitempty"`
	GUIExclusive   bool             `json:"gui_exclusive,omitempty"`
	Steps          []PipelineStep   `json:"steps"`
	Snapshot       *SyncPayload     `json:"snapshot,omitempty"`
}

type PipelineStep struct {
	Name    string            `json:"name,omitempty"`
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Dir     string            `json:"dir,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

type PipelineStepResult struct {
	Name     string `json:"name"`
	Status   string `json:"status"`
	ExitCode int    `json:"exit_code"`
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
	switch request.Sandbox {
	case "":
		return "workspace-write", nil
	case "workspace-write", "read-only", "danger-full-access":
		return request.Sandbox, nil
	default:
		return "", errors.New("sandbox must be workspace-write, read-only or danger-full-access")
	}
}

type ReadArtifactRequest struct {
	ArtifactID string `json:"artifact_id"`
	OffsetLine int    `json:"offset_line"`
	LimitLines int    `json:"limit_lines"`
	Grep       string `json:"grep,omitempty"`
}

type ReadArtifactResponse struct {
	ArtifactID string   `json:"artifact_id"`
	Lines      []string `json:"lines"`
	TotalLines int      `json:"total_lines"`
	Truncated  bool     `json:"truncated"`
	Error      string   `json:"error,omitempty"`
	NotFound   bool     `json:"not_found,omitempty"`
}

func (result JobResult) Terminal() bool {
	return result.Status == Succeeded || result.Status == Failed || result.Status == Cancelled
}

type JobRecord struct {
	JobResult
	NodeID    string     `json:"node_id"`
	Request   JobRequest `json:"request"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

type JobAck struct {
	JobID string `json:"job_id"`
}

type PauseState struct {
	GlobalPaused bool     `json:"global_paused"`
	NodePaused   bool     `json:"node_paused"`
	CancelJobs   []string `json:"cancel_jobs,omitempty"`
}

var jobIDPattern = regexp.MustCompile(`^[a-f0-9]{32}$`)

func ValidJobID(id string) bool {
	return jobIDPattern.MatchString(id)
}
