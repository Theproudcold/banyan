package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"banyan/internal/config"
	"banyan/internal/protocol"
)

type managementTool struct {
	name, description, fields string
	reads, writes             []string
}

const nodeField = `"node_id":{"type":"string"}`
const settingsField = `"settings":{"type":"object"}`

var managementTools = []managementTool{
	{"host_manage", "Manage Hub SSH hosts. Use host_id and partial settings (host/user/port or ssh_config_alias, auth_type, key_path, password_env, mode, auto_connect). Never send plaintext secrets. Verify fingerprint independently before trust.",
		`"host_id":{"type":"string"},"fingerprint":{"type":"string"},"connect_now":{"type":"boolean"},"cleanup_remote":{"type":"boolean"},"clear_secret":{"type":"boolean"},"default_binary_mirror_url":{"type":"string"},` + settingsField,
		[]string{"list", "get", "ssh_config", "settings"}, []string{"test", "add", "update", "connect", "disconnect", "redeploy", "remove", "set_mirror"}},
	{"node_manage", "Manage worker pairing and admission. Specify node_id or explicitly global=true. Remove revokes issued worker access. Pair returns a sensitive temporary worker code.",
		nodeField + `,"global":{"type":"boolean"},"ttl_sec":{"type":"integer","minimum":30,"maximum":600}`,
		[]string{"list", "tokens"}, []string{"pair", "refresh", "pause", "resume", "drain", "undrain", "stop", "remove"}},
	{"plugin_manage", "Manage Worker registrations by node_id and plugin. Install a preset or pass settings (command, args, capabilities, gui_exclusive, timeout_sec, description). Update patches a registration. Uninstall leaves dependencies intact.",
		nodeField + `,"plugin":{"type":"string"},` + settingsField,
		[]string{"list"}, []string{"install", "update", "enable", "disable", "uninstall"}},
	{"config_manage", "Read or patch Hub settings (job_retention_days, max_stored_jobs, watchdog) or specify node_id for Worker settings (node_name, workspace_root, max_concurrent_jobs, workstation_max_cpu, workstation_min_free_mem_mb, agents).",
		nodeField + `,` + settingsField, []string{"get"}, []string{"update"}},
	{"policy_manage", "Hub offload policy. Patch mode, default_strategy, categories, custom_rules or sync_client_rules. Also applies to this MCP session.",
		settingsField, []string{"get"}, []string{"update", "reset"}},
	{"system_manage", "Hub build and supported actions. Desktop updates are asynchronous. Check status, then upgrade with the verified version. CLI service actions target the Hub.",
		`"version":{"type":"string"}`, []string{"status", "service_render"}, []string{"check_update", "upgrade", "restart", "start_worker", "stop_worker", "service_install", "service_uninstall"}},
}

func isManagement(name string) bool {
	return slices.ContainsFunc(managementTools, func(t managementTool) bool { return t.name == name })
}

func (s *Server) catalog() []protocol.MCPTool {
	list := slices.Clone(tools)
	if s.access == "read" {
		list = list[:1]
	}
	for _, spec := range managementTools {
		actions := spec.reads
		fields := spec.fields
		if s.access != "read" && s.access != "execute" {
			actions = slices.Concat(actions, spec.writes)
			fields += `,"confirm":{"type":"boolean","description":"Required for changes after user authorization"}`
		}
		enum, _ := json.Marshal(actions)
		list = append(list, tool(spec.name, spec.description, `"action":{"type":"string","enum":`+string(enum)+`},`+fields, `"action"`))
	}
	return list
}

type managementArgs struct {
	SessionID    string          `json:"session_id"`
	SessionTitle string          `json:"session_title"`
	Action       string          `json:"action"`
	Confirm      bool            `json:"confirm"`
	Node         string          `json:"node_id"`
	Global       bool            `json:"global"`
	TTL          int             `json:"ttl_sec"`
	Host         string          `json:"host_id"`
	Fingerprint  string          `json:"fingerprint"`
	Connect      bool            `json:"connect_now"`
	Cleanup      bool            `json:"cleanup_remote"`
	Clear        bool            `json:"clear_secret"`
	Mirror       *string         `json:"default_binary_mirror_url"`
	Plugin       string          `json:"plugin"`
	Version      string          `json:"version"`
	Settings     json.RawMessage `json:"settings"`
}

func strict(raw json.RawMessage, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func (s *Server) manage(ctx context.Context, in toolInvocation) (json.RawMessage, error) {
	var a managementArgs
	if err := strict(in.Arguments, &a); err != nil {
		return nil, err
	}
	if a.SessionID != "" && !protocol.ValidSessionID(a.SessionID) {
		return nil, errors.New("invalid session_id")
	}
	ctx = context.WithValue(ctx, jobSessionContextKey{}, jobSessionMeta{id: a.SessionID, title: protocol.CleanSessionText(a.SessionTitle, 120)})
	var supplied map[string]json.RawMessage
	if err := json.Unmarshal(in.Arguments, &supplied); err != nil {
		return nil, err
	}
	for _, spec := range managementTools {
		if spec.name != in.Name {
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte("{"+spec.fields+"}"), &fields); err != nil {
			return nil, err
		}
		for k, v := range supplied {
			switch k {
			case "action", "confirm", "session_id", "session_title":
			default:
				if _, ok := fields[k]; !ok {
					return nil, fmt.Errorf("unexpected field %q for %s", k, in.Name)
				}
			}
			if string(v) == "null" {
				return nil, fmt.Errorf("unexpected null %q", k)
			}
		}
		if !slices.Contains(spec.reads, a.Action) {
			if !slices.Contains(spec.writes, a.Action) {
				return nil, errors.New("unsupported management action")
			}
			if s.access == "read" || s.access == "execute" {
				return nil, errors.New("admin MCP access required")
			}
			if !a.Confirm {
				return nil, errors.New("requires explicit authorization and confirm=true")
			}
		}
	}
	if a.Settings != nil {
		if a.Action != "add" && a.Action != "install" && a.Action != "test" && a.Action != "update" {
			return nil, errors.New("settings do not apply to this action")
		}
		var keys map[string]json.RawMessage
		if json.Unmarshal(a.Settings, &keys) != nil || len(keys) == 0 {
			return nil, errors.New("settings must be a non-empty object")
		}
		for k, v := range keys {
			if string(v) == "null" || strings.ToLower(k) != k {
				return nil, errors.New("settings require lowercase keys and non-null values")
			}
		}
	}
	if a.Node == "" && supplied["node_id"] != nil {
		return nil, errors.New("node_id cannot be empty")
	}
	if a.Action == "pair" && (a.Global || a.Node != "") {
		return nil, errors.New("pair creates a new worker code and does not target an existing node")
	}
	if a.Action == "test" && a.Host != "" && a.Settings != nil {
		return nil, errors.New("test requires either saved host_id or new settings")
	}
	if a.Action == "update" && a.Settings == nil && !(in.Name == "host_manage" && (a.Clear || a.Fingerprint != "" || a.Connect)) {
		return nil, errors.New("update requires settings")
	}
	if a.Cleanup && a.Action != "remove" || (a.Fingerprint != "" || a.Connect || a.Clear) && a.Action != "add" && a.Action != "update" {
		return nil, errors.New("unexpected host options for this action")
	}
	switch in.Name {
	case "host_manage":
		return s.host(ctx, a)
	case "node_manage":
		return s.node(ctx, a)
	case "plugin_manage":
		return s.plugin(ctx, a)
	case "config_manage", "policy_manage":
		return s.settings(ctx, a, in.Name == "policy_manage")
	case "system_manage":
		if a.Action == "status" {
			return s.admin(ctx, "GET", "api/management/system", nil)
		}
		if a.Action == "upgrade" && a.Version == "" {
			return nil, errors.New("version required")
		}
		return s.admin(ctx, "POST", "api/management/system", map[string]string{"action": a.Action, "version": a.Version})
	}
	return nil, errors.New("unknown management tool")
}

func validTarget(id string) bool {
	return id != "" && id == strings.TrimSpace(id) && id != "." && id != ".." && !strings.ContainsAny(id, "/\\\x00\r\n")
}

func (s *Server) admin(ctx context.Context, method, path string, input any) (json.RawMessage, error) {
	var query url.Values
	if p, q, ok := strings.Cut(path, "?"); ok {
		path = p
		query, _ = url.ParseQuery(q)
	}
	resp, err := s.request(ctx, method, path, query, input)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var data json.RawMessage
	err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&data)
	if err == io.EOF && (resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusAccepted) {
		return json.Marshal(map[string]any{"ok": true, "accepted": resp.StatusCode == http.StatusAccepted})
	}
	return data, err
}

func (s *Server) node(ctx context.Context, a managementArgs) (json.RawMessage, error) {
	switch a.Action {
	case "list":
		return s.admin(ctx, "GET", "api/status", nil)
	case "tokens":
		return s.admin(ctx, "GET", "api/tokens", nil)
	case "pair":
		return s.admin(ctx, "POST", "api/pair/create", map[string]any{"scope": "worker", "ttl_sec": a.TTL})
	}
	if a.Global && a.Node != "" || !a.Global && !validTarget(a.Node) {
		return nil, errors.New("specify a valid node_id or global=true")
	}
	switch a.Action {
	case "refresh", "remove":
		if a.Global {
			return nil, errors.New("node_id required")
		}
		if a.Action == "remove" {
			return s.admin(ctx, "DELETE", "api/nodes/"+url.PathEscape(a.Node), nil)
		}
		return s.admin(ctx, "POST", "api/nodes/"+url.PathEscape(a.Node)+"/refresh", nil)
	case "pause", "resume":
		return s.admin(ctx, "POST", "api/kill-switch", map[string]any{"node_id": a.Node, "paused": a.Action == "pause"})
	case "undrain":
		a.Action = "resume"
	}
	return s.admin(ctx, "POST", "api/maintenance", map[string]string{"node_id": a.Node, "action": a.Action})
}

func (s *Server) plugin(ctx context.Context, a managementArgs) (json.RawMessage, error) {
	if !validTarget(a.Node) {
		return nil, errors.New("node_id required")
	}
	path := "api/nodes/" + url.PathEscape(a.Node) + "/config"
	raw, err := s.admin(ctx, "GET", path+"?tools=0", nil)
	if err != nil {
		return nil, err
	}
	var snapshot protocol.NodeConfigSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return nil, err
	}
	if a.Action == "list" {
		return json.Marshal(map[string]any{"plugins": snapshot.Plugins, "persistent": snapshot.Writable, "plugin_management": snapshot.PluginManagement})
	}
	if strings.TrimSpace(a.Plugin) == "" {
		return nil, errors.New("plugin required")
	}
	var req protocol.UpdateNodeConfigRequest
	if a.Action == "enable" || a.Action == "disable" {
		req.Plugins = map[string]bool{a.Plugin: a.Action == "enable"}
	} else {
		if !snapshot.PluginManagement {
			return nil, errors.New("upgrade Worker for plugin registration changes")
		}
		change := &protocol.PluginChange{}
		if a.Action == "update" && a.Settings == nil {
			return nil, errors.New("plugin settings required")
		}
		if a.Settings != nil {
			if err := strict(a.Settings, change); err != nil {
				return nil, err
			}
		}
		change.Name, change.Action = a.Plugin, a.Action
		req.PluginChange = change
	}
	return s.patchNode(ctx, path, req)
}

func (s *Server) patchNode(ctx context.Context, path string, req protocol.UpdateNodeConfigRequest) (json.RawMessage, error) {
	raw, err := s.admin(ctx, "PUT", path, req)
	if err != nil {
		return nil, err
	}
	var result protocol.UpdateNodeConfigResponse
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"node_id": result.NodeID, "changed": result.Changed, "reloaded": result.Reloaded, "persistent": result.Config != nil && result.Config.Writable})
}

func (s *Server) settings(ctx context.Context, a managementArgs, policy bool) (json.RawMessage, error) {
	if policy {
		s.policyMu.Lock()
		defer s.policyMu.Unlock()
	}
	if a.Node != "" {
		if policy || !validTarget(a.Node) {
			return nil, errors.New("invalid node_id")
		}
		path := "api/nodes/" + url.PathEscape(a.Node) + "/config"
		if a.Action == "get" {
			raw, err := s.admin(ctx, "GET", path+"?tools=0", nil)
			if err != nil {
				return nil, err
			}
			var snapshot protocol.NodeConfigSnapshot
			if err := json.Unmarshal(raw, &snapshot); err != nil {
				return nil, err
			}
			snapshot.CodexArgs = nil
			for name, agent := range snapshot.Agents {
				agent.Args = nil
				snapshot.Agents[name] = agent
			}
			return json.Marshal(snapshot)
		}
		var req protocol.UpdateNodeConfigRequest
		if err := strict(a.Settings, &req); err != nil {
			return nil, err
		}
		if req.PluginChange != nil || req.Plugins != nil {
			return nil, errors.New("use plugin_manage")
		}
		return s.patchNode(ctx, path, req)
	}
	method := "GET"
	var input any
	if a.Action != "get" {
		method = "PATCH"
		if policy {
			if a.Action == "reset" {
				input = map[string]any{"offload": struct {
					config.OffloadConfig
					CustomRules string `json:"custom_rules"`
				}{OffloadConfig: config.OffloadConfig{}.Effective()}}
			} else {
				var patch config.OffloadConfig
				if err := strict(a.Settings, &patch); err != nil {
					return nil, err
				}
				if err := patch.Validate(); err != nil {
					return nil, err
				}
				input = map[string]any{"offload": a.Settings}
			}
		} else {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(a.Settings, &fields); err != nil {
				return nil, err
			}
			for k := range fields {
				if k != "job_retention_days" && k != "max_stored_jobs" && k != "watchdog" {
					return nil, fmt.Errorf("unsupported Hub setting %q", k)
				}
			}
			input = fields
		}
	}
	raw, err := s.admin(ctx, method, "api/management/config", input)
	if err != nil {
		return nil, err
	}
	var result struct {
		Settings map[string]json.RawMessage `json:"settings"`
		Writable bool                       `json:"writable"`
		Restart  bool                       `json:"restart_required"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	if policy {
		var next config.OffloadConfig
		if err := json.Unmarshal(result.Settings["offload"], &next); err != nil {
			return nil, err
		}
		if method == "PATCH" {
			s.SetOffload(next)
		}
		s.mu.Lock()
		active := s.offload.Effective()
		s.mu.Unlock()
		return json.Marshal(map[string]any{"policy": next, "active": active, "writable": result.Writable})
	}
	delete(result.Settings, "offload")
	return json.Marshal(result)
}
