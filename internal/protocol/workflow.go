package protocol

import (
	"encoding/json"
	"time"
)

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
	Source         string    `json:"source,omitempty"`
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
