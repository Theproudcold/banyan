package protocol

import (
	"encoding/json"
	"time"
)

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
