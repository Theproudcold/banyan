package protocol

import (
	"encoding/json"
	"slices"
)

const MCPVersion = "2024-11-05"

// NegotiateMCPVersion accepts the stdio protocol versions supported by Banyan.
func NegotiateMCPVersion(requested string) string {
	if slices.Contains([]string{MCPVersion, "2025-03-26", "2025-06-18", "2025-11-25"}, requested) {
		return requested
	}
	return MCPVersion
}

type RPCMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type MCPContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
}

type MCPTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type PluginDiscoverRequest struct {
	Plugin     string `json:"plugin"`
	TargetNode string `json:"target_node,omitempty"`
	Refresh    bool   `json:"refresh,omitempty"`
}

type PluginDiscoverResponse struct {
	Plugin    string    `json:"plugin"`
	NodeID    string    `json:"node_id,omitempty"`
	Tools     []MCPTool `json:"tools"`
	Truncated bool      `json:"truncated,omitempty"`
	Error     string    `json:"error,omitempty"`
}

type PluginCallRequest struct {
	Plugin     string           `json:"plugin"`
	Tool       string           `json:"tool"`
	Arguments  json.RawMessage  `json:"arguments,omitempty"`
	Selector   ScheduleSelector `json:"selector,omitempty"`
	TimeoutSec int              `json:"timeout_sec,omitempty"`
}

type PluginOutput struct {
	Plugin         string       `json:"plugin"`
	Tool           string       `json:"tool"`
	IsError        bool         `json:"is_error,omitempty"`
	Images         []MCPContent `json:"images,omitempty"`
	ImageArtifacts []string     `json:"image_artifacts,omitempty"`
}
