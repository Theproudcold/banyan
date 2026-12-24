// Package mcp serves Banyan's fixed tool catalog over MCP stdio.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
	"banyan/internal/tlsutil"
	"banyan/internal/transfer"
	"banyan/internal/version"
)

type Server struct {
	access   string
	policyMu sync.Mutex
	hub      *url.URL
	token    string
	client   *http.Client
	diag     io.Writer
	connID   string

	mu         sync.Mutex
	clientName string
	offload    config.OffloadConfig
}

func New(hubURL, token string, diagnostics io.Writer) (*Server, error) {
	return NewWithTLS(hubURL, token, "", diagnostics)
}

func NewWithTLS(hubURL, token, tlsCA string, diagnostics io.Writer) (*Server, error) {
	base, err := url.Parse(hubURL)
	if err != nil || base.Hostname() == "" || base.User != nil || base.Fragment != "" {
		return nil, errors.New("invalid hub URL")
	}
	switch base.Scheme {
	case "http", "https":
	case "ws":
		base.Scheme = "http"
	case "wss":
		base.Scheme = "https"
	default:
		return nil, errors.New("hub URL must use http or https")
	}
	if root, ok := strings.CutSuffix(base.Path, "/ws/worker"); ok {
		base.Path, base.RawPath = root, ""
	}
	base.RawQuery, base.ForceQuery = "", false
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("mcp requires a hub bearer token")
	}
	if diagnostics == nil {
		diagnostics = io.Discard
	}
	client, err := tlsutil.HTTPClient(140*time.Second, tlsCA, true)
	if err != nil {
		return nil, err
	}
	var nonce [8]byte
	rand.Read(nonce[:])
	access := os.Getenv("BANYAN_MCP_ACCESS")
	switch access {
	case "", "admin", "execute", "read":
	default:
		return nil, errors.New("BANYAN_MCP_ACCESS must be read, execute or admin")
	}
	return &Server{
		access: access,
		hub:    base, token: token, diag: diagnostics, client: client,
		connID: "mcp-" + hex.EncodeToString(nonce[:]),
	}, nil
}

func NewWithConfig(cfg config.Config, diagnostics io.Writer) (*Server, error) {
	server, err := NewWithTLS(cfg.HubURL, cfg.Token, cfg.TLSCA, diagnostics)
	if err != nil {
		return nil, err
	}
	return server, bridge.Configure(server.client, cfg)
}

// SetOffload updates the policy for new calls and MCP handshakes.
func (server *Server) SetOffload(cfg config.OffloadConfig) {
	server.mu.Lock()
	defer server.mu.Unlock()
	server.offload = cfg.Effective()
}

func tool(name, description, fields, required string) protocol.MCPTool {
	schema := `{"type":"object","properties":{` + fields + `}`
	if required != "" {
		schema += `,"required":[` + required + `]`
	}
	return protocol.MCPTool{Name: name, Description: description, InputSchema: json.RawMessage(schema + "}")}
}

var tools = []protocol.MCPTool{
	tool("cluster_status", "Read cluster health or refresh workers.",
		`"refresh":{"type":"boolean"},"node_id":{"type":"string"}`, ""),
	tool("discover_plugins", "List a plugin's tools and schemas.",
		`"plugin":{"type":"string"},"target_node":{"type":"string"},"refresh":{"type":"boolean"}`, `"plugin"`),
	tool("call_plugin_tool", "Run a plugin tool on an eligible worker.",
		`"plugin":{"type":"string"},"tool":{"type":"string"},"arguments":{"type":"object"},"timeout_sec":{"type":"integer"},`+jobRoutingFields, `"plugin","tool"`),
	tool("run_command", "Offload a command. For long jobs use async and job_inspect.",
		watchFields+`"command":{"type":"string"},"args":{"type":"array","items":{"type":"string"}},"dir":{"type":"string"},"env":{"type":"object"},"timeout_sec":{"type":"integer"},"gui_exclusive":{"type":"boolean"},`+shellCommandFields+`,`+jobRoutingFields+estimateFields, `"command"`),
	tool("run_pipeline", "Sync an optional repo and run steps until failure.",
		watchFields+`"repo_path":{"type":"string"},"include_overlay":{"type":"boolean"},"timeout_sec":{"type":"integer"},"gui_exclusive":{"type":"boolean"},`+jobRoutingFields+
			`,"steps":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string"},"command":{"type":"string"},"args":{"type":"array","items":{"type":"string"}},"dir":{"type":"string"},"timeout_sec":{"type":"integer"},`+shellCommandFields+`},"required":["command"]}}`, `"steps"`),
	tool("run_remote_codex", "Run Codex on an isolated branch and return its diff.",
		`"repo_path":{"type":"string"},"prompt":{"type":"string"},"target_node":{"type":"string"},"timeout_sec":{"type":"integer"},"sandbox":{"enum":["workspace-write","read-only","danger-full-access"],"default":"workspace-write"},"extra_args":{"type":"array","items":{"type":"string"}},`+jobModeFields, `"repo_path","prompt"`),
	tool("job_inspect", "Inspect, wait or cancel. Read logs and artifacts.",
		`"job_id":{"type":"string"},"session_id":{"type":"string"},"workflow_id":{"type":"string"},"list":{"enum":["jobs","sessions","workflows"]},"status":{"type":"string"},"cancel":{"type":"boolean"},"wait_sec":{"type":"integer"},"wait_for_log":{"type":"string"},"wait_for_port":{"type":"integer"},"artifact_id":{"type":"string"},"node_id":{"type":"string"},"offset":{"type":"integer"},"limit":{"type":"integer"},"grep":{"type":"string"},"tail":{"type":"boolean"},"raw":{"type":"boolean"}`, ""),
	tool("transfer_files", "Send files or a patch. Preview with dry_run.",
		`"target_dir":{"type":"string"},"source_dir":{"type":"string"},"paths":{"type":"array","items":{"type":"string"}},"git_dirty":{"type":"boolean"},`+
			`"files":{"type":"array","items":{"type":"object","properties":{"path":{"type":"string"},"data":{"type":"string"},"encoding":{"enum":["","utf8","base64"]},"sha256":{"type":"string"},"executable":{"type":"boolean"},"delete":{"type":"boolean"}},"required":["path"]}},`+
			`"patch":{"type":"string"},"patch_encoding":{"enum":["","utf8","base64"]},"patch_sha256":{"type":"string"},"dry_run":{"type":"boolean"},`+jobRoutingFields, `"target_dir"`),
	tool("fetch_files", "List or read Worker files, or pull paths into a Hub directory.",
		`"mode":{"enum":["list","read","pull"]},"source_dir":{"type":"string"},"path":{"type":"string"},"paths":{"type":"array","items":{"type":"string"}},"dest_dir":{"type":"string"},`+
			`"max_depth":{"type":"integer"},"glob":{"type":"string"},"offset":{"type":"integer"},"limit":{"type":"integer"},"tail":{"type":"boolean"},"grep":{"type":"string"},"raw":{"type":"boolean"},"dry_run":{"type":"boolean"},`+
			nodeRoutingFields+`,"strategy":{"type":"string"}`, `"mode","source_dir"`),
	tool("run_remote_agent", "Run an agent on an isolated branch and return its diff.",
		`"agent":{"type":"string"},"repo_path":{"type":"string"},"prompt":{"type":"string"},"model":{"type":"string"},`+
			`"sandbox":{"enum":["workspace-write","read-only","danger-full-access"],"default":"workspace-write"},"include_overlay":{"type":"boolean"},`+
			`"continue_job_id":{"type":"string"},"base_branch":{"type":"string"},"timeout_sec":{"type":"integer"},"extra_args":{"type":"array","items":{"type":"string"}},`+
			`"parent_job_id":{"type":"string"},"thread_ref":{"type":"string"},`+jobRoutingFields, `"agent","repo_path","prompt"`),
	tool("run_agent_workflow", "Run sequential agent handoffs or compare parallel branches from the same snapshot.",
		`"mode":{"enum":["relay","fanout"]},"repo_path":{"type":"string"},"prompt":{"type":"string"},"include_overlay":{"type":"boolean"},`+
			`"stop_on_failure":{"type":"boolean"},"pass_summary":{"type":"boolean"},"max_parallel":{"type":"integer"},`+
			`"stages":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string"},"agent":{"type":"string"},"prompt":{"type":"string"},"model":{"type":"string"},`+
			`"sandbox":{"enum":["workspace-write","read-only","danger-full-access"]},"timeout_sec":{"type":"integer"},"extra_args":{"type":"array","items":{"type":"string"}},`+
			nodeRoutingFields+`,"strategy":{"type":"string"}},"required":["agent"]}},`+
			`"async":{"type":"boolean"},"session_id":{"type":"string"},"session_title":{"type":"string"},"thread_ref":{"type":"string"}`, `"mode","repo_path","stages"`),
	tool("watchdog_inspect", "Inspect task health, scan or act on alerts.",
		`"scan":{"type":"boolean"},"ack_alert_id":{"type":"string"},"action":{"enum":["ack","cancel","retry"]}`, ""),
	tool("router_control", "Manage router threads and triggers.",
		`"action":{"enum":["status","threads","thread","triggers","emit","set_thread_state"]},"thread_ref":{"type":"string"},"status":{"type":"string"},`+
			`"source":{"type":"string"},"decision":{"type":"string"},"limit":{"type":"integer"},"event":{"type":"object"}`, `"action"`),
}

const instructions = `# Banyan

Find workers and agents with cluster_status(refresh: true). Add node_id to refresh one. Use discover_plugins for schemas and call_plugin_tool with timeout_sec for deadlines.
For commands and pipelines, declare require_tools (e.g. ["go>=1.25","node>=22","pnpm","jdk>=17"]). Use workload=build for quiet builds or workload=service with health_port for background servers.

Commands and pipeline steps accept shell for scripts and stdin up to 1 MiB.

Use run_remote_agent for isolated edits. For long jobs, use async: true and timeout_sec (1..86400), then job_inspect with job_id and wait_sec (1..120).

On the first Banyan call in a conversation or task, pass a stable session_id (prefer the current conversation ID when known) and a short session_title summarizing the user's goal in their language. Reuse that session_id on later calls to keep concurrent conversations sharing one MCP process separate in Banyan. Later calls with the same ID can omit session_title and inherit it. Without session_id, the Hub groups calls by MCP connection, workspace, and idle window.

Use run_agent_workflow for relay handoffs or fanout comparisons. Use job_inspect to list, inspect or cancel jobs, sessions and workflows. Use watchdog_inspect to scan, review or act on alerts.

Use router_control to recall thread history, inspect or emit triggers, and pause or resume delivery.

Use *_manage only with user authorization. Verify SSH fingerprints independently. Never send passwords or private keys.

For background services, use async: true, then job_inspect with wait_for_log or wait_for_port (Worker loopback TCP).

Read logs with job_id and tail, offset, limit or grep. Read a saved diff or image with artifact_id, job_id or node_id, and raw: true.

Use transfer_files to send files or a patch, and fetch_files to list, read or pull Worker files to a Hub dest_dir. Use dry_run to preflight.`

const statusProbeTimeout = 1200 * time.Millisecond

func (server *Server) buildInstructions(ctx context.Context) string {
	server.mu.Lock()
	offload := server.offload
	server.mu.Unlock()

	var guidance strings.Builder
	if server.access == "read" {
		guidance.WriteString("Read-only Banyan session. Use cluster_status without refresh and the advertised management queries.")
	} else {
		guidance.WriteString(instructions)
	}
	summary := server.nodeSummary(ctx)
	if summary == "" {
		summary = "初始化时未获取 Hub 状态，节点是否在线未知。派发前用 cluster_status 重新检查。"
	}
	guidance.WriteString("\n\n")
	guidance.WriteString(summary)
	guidance.WriteString("\n\n")
	guidance.WriteString(offload.RenderPolicySummary())
	return guidance.String()
}

func (server *Server) nodeSummary(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, statusProbeTimeout)
	defer cancel()
	response, err := server.request(ctx, http.MethodGet, "api/status", nil, nil)
	if err != nil {
		return ""
	}
	defer response.Body.Close()
	var status struct {
		Version      string              `json:"version"`
		GlobalPaused bool                `json:"global_paused"`
		Nodes        []protocol.NodeInfo `json:"nodes"`
		DeviceGroups map[string]struct {
			Aliases []protocol.NodeInfo `json:"aliases"`
		} `json:"device_groups"`
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&status) != nil {
		return ""
	}

	var workers, workstations []string
	if status.Version != "" && status.Version != version.Version {
		fmt.Fprintf(server.diag, "Banyan MCP %s 与 Hub %s 版本不一致，请检查客户端配置的可执行文件路径\n", version.Version, protocol.CleanSessionText(status.Version, 32))
	}
	seen := make(map[string]struct{}, len(status.Nodes))
	appendNode := func(node protocol.NodeInfo) {
		if !node.Online || node.NodeID == "" {
			return
		}
		if _, dup := seen[node.NodeID]; dup {
			return
		}
		seen[node.NodeID] = struct{}{}
		switch node.Role {
		case protocol.Runner, protocol.Server:
			workers = append(workers, "- 副机 "+nodeSummaryLine(node, status.GlobalPaused))
		case protocol.Workstation:
			workstations = append(workstations, "- 工作站 "+nodeSummaryLine(node, status.GlobalPaused))
		}
	}
	for _, node := range status.Nodes {
		appendNode(node)
	}
	for _, group := range status.DeviceGroups {
		for _, alias := range group.Aliases {
			appendNode(alias)
		}
	}
	if len(workers) == 0 {
		workers = append(workers, "- 当前没有在线副机。")
	}
	return "## 节点能力（握手快照）\n\n" + strings.Join(append(workers, workstations...), "\n")
}

func nodeSummaryLine(node protocol.NodeInfo, globalPaused bool) string {
	state := "空闲"
	switch {
	case node.Paused || globalPaused:
		state = "已暂停"
	case node.Metrics.ActiveJobs > 0 || node.Metrics.GUIBusy:
		state = "忙碌"
	}
	var line strings.Builder
	if node.Name != "" && node.Name != node.NodeID {
		fmt.Fprintf(&line, "%q · ", node.Name)
	}
	fmt.Fprintf(&line, "%q (%s, %s, %d 个运行任务)", node.NodeID, node.Role, state, node.Metrics.ActiveJobs)
	var capabilities []string
	for _, capability := range node.Capabilities {
		if capability == "docker" || capability == "gpu" ||
			strings.HasPrefix(capability, "agent:") || protocol.RequiresGUI([]string{capability}) {
			capabilities = append(capabilities, strconv.Quote(capability))
		}
	}
	if node.Labels["gui"] == "dedicated" || slices.Contains(node.Capabilities, "gui:dedicated") {
		capabilities = append(capabilities, `"gui:dedicated"`)
		if node.Metrics.InteractiveDesktopOK {
			line.WriteString(" · 交互桌面可用")
		} else {
			line.WriteString(" · 交互桌面不可用")
		}
	}
	if len(capabilities) != 0 {
		slices.Sort(capabilities)
		fmt.Fprintf(&line, " · 能力 %s", strings.Join(slices.Compact(capabilities), ", "))
	}
	var plugins []string
	for _, plugin := range node.Plugins {
		if plugin.Name != "" {
			plugins = append(plugins, strconv.Quote(plugin.Name))
		}
	}
	if len(plugins) != 0 {
		slices.Sort(plugins)
		fmt.Fprintf(&line, " · 插件 %s", strings.Join(slices.Compact(plugins), ", "))
	}
	if node.Draining {
		line.WriteString(" · 维护中，停止接单")
	}
	if node.Network.Path != "" {
		fmt.Fprintf(&line, " · %s RTT %.1fms", node.Network.Path, node.Network.RTTMillis)
		if node.Network.Region != "" {
			fmt.Fprintf(&line, " · 区域 %s", node.Network.Region)
		}
	}
	return line.String()
}

const (
	jobModeFields = `"strategy":{"type":"string"},"async":{"type":"boolean"},` +
		`"session_id":{"type":"string","description":"Stable conversation or task ID. Reuse it. Default by MCP connection, workspace, and idle window."},` +
		`"session_title":{"type":"string","description":"Show user's goal in desktop Tasks view. Calls with same session_id inherit the title."}`
	nodeRoutingFields  = `"target_node":{"type":"string"},"os":{"type":"string"},"require_caps":{"type":"array","items":{"type":"string"}}`
	estimateFields     = `,"estimated_input_bytes":{"type":"integer","minimum":0},"estimated_output_bytes":{"type":"integer","minimum":0}`
	watchFields        = `"require_tools":{"type":"array","items":{"type":"string"}},"workload":{"enum":["command","build","service"]},"stall_timeout_sec":{"type":"integer","minimum":0,"maximum":86400},"health_port":{"type":"integer","minimum":1,"maximum":65535},`
	jobRoutingFields   = nodeRoutingFields + "," + jobModeFields
	shellCommandFields = `"shell":{"enum":["auto","pwsh","powershell","cmd","sh","bash"]},"stdin":{"type":"string"}`
)

type toolResult struct {
	Content []protocol.MCPContent `json:"content"`
	IsError bool                  `json:"isError,omitempty"`
}

type toolInvocation struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// Serve reads and writes one JSON-RPC frame per line. Tool calls are concurrent
// so the session can respond to ping and cancellation while a job is running.
func (server *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type input struct {
		line []byte
		err  error
	}
	lines := make(chan input)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(in)
		scanner.Buffer(make([]byte, 64<<10), transfer.MaxRequestBytes+(16<<10))
		for scanner.Scan() {
			select {
			case lines <- input{line: bytes.Clone(scanner.Bytes())}:
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil {
			select {
			case lines <- input{err: err}:
			case <-ctx.Done():
			}
		}
	}()
	var writeMu sync.Mutex
	var writeErr error
	send := func(message protocol.RPCMessage) {
		message.JSONRPC = "2.0"
		writeMu.Lock()
		defer writeMu.Unlock()
		if writeErr == nil {
			writeErr = json.NewEncoder(out).Encode(message)
			if writeErr != nil {
				fmt.Fprintln(server.diag, "MCP output:", writeErr)
				cancel()
			}
		}
	}
	respond := func(id json.RawMessage, value any) {
		raw, err := json.Marshal(value)
		if err != nil {
			send(rpcError(id, -32603, "Internal error"))
			return
		}
		send(protocol.RPCMessage{ID: id, Result: raw})
	}
	var calls sync.WaitGroup
	var pendingMu sync.Mutex
	pending := make(map[string]context.CancelFunc)
	initialized := false
	// Only opt in for clients which can reconnect a closed stdio server.
	idle, _ := time.ParseDuration(os.Getenv("BANYAN_MCP_IDLE_TIMEOUT"))
	var expiry <-chan time.Time
	var timer *time.Timer
	if idle > 0 {
		timer = time.NewTimer(idle)
		defer timer.Stop()
		expiry = timer.C
	}
	loopErr := func() error {
		for {
			var frame input
			select {
			case <-expiry:
				pendingMu.Lock()
				busy := len(pending) > 0
				pendingMu.Unlock()
				if !busy {
					return nil
				}
				timer.Reset(idle)
				continue
			case <-ctx.Done():
				return ctx.Err()
			case read, ok := <-lines:
				if !ok {
					return nil
				}
				frame = read
				if timer != nil {
					timer.Reset(idle)
				}
			}
			if frame.err != nil {
				return frame.err
			}
			if len(bytes.TrimSpace(frame.line)) == 0 {
				continue
			}
			var request protocol.RPCMessage
			if !json.Valid(frame.line) {
				send(rpcError(nil, -32700, "Parse error"))
				continue
			}
			if json.Unmarshal(frame.line, &request) != nil || request.JSONRPC != "2.0" || request.Method == "" || !validID(request.ID) {
				send(rpcError(nil, -32600, "Invalid request"))
				continue
			}
			if len(request.ID) == 0 {
				if request.Method == "notifications/cancelled" {
					var notice struct {
						ID json.RawMessage `json:"requestId"`
					}
					if json.Unmarshal(request.Params, &notice) == nil {
						pendingMu.Lock()
						stop := pending[string(notice.ID)]
						pendingMu.Unlock()
						if stop != nil {
							stop()
						}
					}
				}
				continue
			}
			switch request.Method {
			case "initialize":
				var params struct {
					Version    string `json:"protocolVersion"`
					ClientInfo struct {
						Name string `json:"name"`
					} `json:"clientInfo"`
				}
				if json.Unmarshal(request.Params, &params) != nil || params.Version == "" || initialized {
					send(rpcError(request.ID, -32602, "Invalid initialization"))
					continue
				}
				initialized = true
				server.mu.Lock()
				server.clientName = protocol.CleanSessionText(params.ClientInfo.Name, 64)
				server.mu.Unlock()
				respond(request.ID, map[string]any{
					"protocolVersion": protocol.NegotiateMCPVersion(params.Version),
					"capabilities":    map[string]any{"tools": struct{}{}},
					"serverInfo":      map[string]string{"name": "banyan", "version": version.Version},
					"instructions":    server.buildInstructions(ctx),
				})
			case "ping":
				respond(request.ID, struct{}{})
			case "tools/list", "tools/call":
				if !initialized {
					send(rpcError(request.ID, -32002, "Initialize the MCP session first"))
					continue
				}
				if request.Method == "tools/list" {
					respond(request.ID, map[string]any{"tools": server.catalog()})
					continue
				}
				var args toolInvocation
				if json.Unmarshal(request.Params, &args) != nil || args.Name == "" || !objectOrEmpty(args.Arguments) {
					send(rpcError(request.ID, -32602, "Invalid tool parameters"))
					continue
				}
				id := string(request.ID)
				pendingMu.Lock()
				if pending[id] != nil || len(pending) >= 32 {
					pendingMu.Unlock()
					send(rpcError(request.ID, -32000, "Duplicate request ID or too many pending calls"))
					continue
				}
				callCtx, stop := context.WithCancel(ctx)
				pending[id] = stop
				pendingMu.Unlock()
				calls.Go(func() {
					defer stop()
					result := server.call(callCtx, args)
					pendingMu.Lock()
					delete(pending, id)
					pendingMu.Unlock()
					if callCtx.Err() == nil {
						respond(request.ID, result)
					}
				})
			default:
				send(rpcError(request.ID, -32601, "Method not found"))
			}
		}
	}()
	if loopErr != nil {
		cancel()
	}
	calls.Wait()
	if writeErr != nil {
		return writeErr
	}
	return loopErr
}

func validID(id json.RawMessage) bool {
	if len(id) == 0 || bytes.Equal(id, []byte("null")) || id[0] == '"' {
		return true
	}
	return id[0] == '-' || id[0] >= '0' && id[0] <= '9'
}

func rpcError(id json.RawMessage, code int, message string) protocol.RPCMessage {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return protocol.RPCMessage{ID: id, Error: &protocol.RPCError{Code: code, Message: message}}
}

func objectOrEmpty(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || raw[0] == '{'
}

func decodeArgs(raw json.RawMessage, destination any) error {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	return json.Unmarshal(raw, destination)
}

type routedArgs struct {
	InputBytes   uint64   `json:"estimated_input_bytes"`
	OutputBytes  uint64   `json:"estimated_output_bytes"`
	TargetNode   string   `json:"target_node"`
	OS           string   `json:"os"`
	Caps         []string `json:"require_caps"`
	Tools        []string `json:"require_tools"`
	Strategy     *string  `json:"strategy"`
	Async        bool     `json:"async"`
	SessionID    string   `json:"session_id,omitempty"`
	SessionTitle string   `json:"session_title,omitempty"`
}

type jobSessionContextKey struct{}

type jobSessionMeta struct {
	id    string
	title string
}

func (args routedArgs) selector(defaultStrategy string) protocol.ScheduleSelector {
	strategy := defaultStrategy
	if args.Strategy != nil {
		strategy = *args.Strategy
	} else if strategy == protocol.Auto {
		strategy = ""
	}
	return protocol.ScheduleSelector{TargetNode: args.TargetNode, OS: args.OS, RequireCaps: args.Caps, RequireTools: args.Tools, Strategy: strategy, InputBytes: args.InputBytes, OutputBytes: args.OutputBytes}
}

func (server *Server) call(ctx context.Context, in toolInvocation) toolResult {
	server.mu.Lock()
	defaultStrategy := server.offload.DefaultStrategy
	server.mu.Unlock()
	fail := func(err error) toolResult {
		return toolResult{IsError: true, Content: []protocol.MCPContent{{Type: "text", Text: err.Error()}}}
	}
	handleQuery := func(method, path string, query url.Values, params any) toolResult {
		var result json.RawMessage
		if err := server.do(ctx, method, path, query, params, &result); err != nil {
			return fail(err)
		}
		return toolResult{Content: []protocol.MCPContent{{Type: "text", Text: string(result)}}}
	}
	handle := func(method, path string, params any) toolResult {
		return handleQuery(method, path, nil, params)
	}
	run := func(path string, params any, args routedArgs) toolResult {
		if args.SessionID != "" && !protocol.ValidSessionID(args.SessionID) {
			return fail(errors.New("invalid session_id"))
		}
		callCtx := context.WithValue(ctx, jobSessionContextKey{}, jobSessionMeta{
			id: args.SessionID, title: protocol.CleanSessionText(args.SessionTitle, 120),
		})
		job, err := server.runJob(callCtx, path, params, args.Async)
		if err != nil {
			return fail(err)
		}
		return renderJob(job)
	}
	if isManagement(in.Name) {
		result, err := server.manage(ctx, in)
		if err != nil {
			return fail(err)
		}
		return toolResult{Content: []protocol.MCPContent{{Type: "text", Text: string(result)}}}
	}
	if server.access == "read" && in.Name != "cluster_status" {
		return fail(errors.New("read-only MCP connection"))
	}
	switch in.Name {
	case "cluster_status":
		var args struct {
			Refresh bool   `json:"refresh"`
			NodeID  string `json:"node_id"`
		}
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		if args.Refresh {
			if server.access == "read" {
				return fail(errors.New("read-only MCP connection"))
			}
			if err := server.refreshNodes(ctx, args.NodeID); err != nil {
				return fail(err)
			}
		}
		return handle(http.MethodGet, "api/status", nil)
	case "discover_plugins":
		var args protocol.PluginDiscoverRequest
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		return handle(http.MethodPost, "api/plugins/discover", args)
	case "call_plugin_tool":
		var args struct {
			protocol.PluginCallRequest
			routedArgs
		}
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		args.PluginCallRequest.Selector = args.selector(defaultStrategy)
		return run("api/plugins/call", args.PluginCallRequest, args.routedArgs)
	case "run_command":
		var input protocol.JobRequest
		if err := decodeArgs(in.Arguments, &input); err != nil {
			return fail(err)
		}
		var args routedArgs
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		input.Kind, input.Selector = protocol.Command, args.selector(defaultStrategy)
		input.SessionID, input.SessionTitle = "", ""
		return run("api/jobs/run", input, args)
	case "run_pipeline":
		var args struct {
			protocol.PipelineRequest
			routedArgs
		}
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		args.PipelineRequest.Selector = args.selector(defaultStrategy)
		return run("api/jobs/pipeline", args.PipelineRequest, args.routedArgs)
	case "run_remote_codex":
		var args struct {
			protocol.RemoteCodexRequest
			routedArgs
		}
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		args.RemoteCodexRequest.Selector = args.selector(defaultStrategy)
		return run("api/jobs/codex", args.RemoteCodexRequest, args.routedArgs)
	case "run_remote_agent":
		type submission struct {
			protocol.RemoteAgentRequest
			ParentJobID string `json:"parent_job_id,omitempty"`
			ThreadRef   string `json:"thread_ref,omitempty"`
		}
		var args struct {
			submission
			routedArgs
		}
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		args.RemoteAgentRequest.Selector = args.selector(defaultStrategy)
		return run("api/jobs/agent", args.submission, args.routedArgs)
	case "run_agent_workflow":
		var args struct {
			protocol.WorkflowRequest
			Async  bool `json:"async"`
			Stages []struct {
				protocol.WorkflowStageSpec
				routedArgs
			} `json:"stages"`
		}
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		for _, stage := range args.Stages {
			stage.WorkflowStageSpec.Selector = stage.selector(defaultStrategy)
			args.WorkflowRequest.Stages = append(args.WorkflowRequest.Stages, stage.WorkflowStageSpec)
		}
		workflow, err := server.runWorkflow(ctx, args.WorkflowRequest, args.Async)
		if err != nil {
			return fail(err)
		}
		data, err := json.Marshal(workflow)
		if err != nil {
			return fail(err)
		}
		return toolResult{
			Content: []protocol.MCPContent{{Type: "text", Text: string(data)}},
			IsError: !args.Async && (workflow.Status == protocol.Failed || workflow.Status == protocol.Cancelled),
		}
	case "watchdog_inspect":
		var args struct {
			Scan    bool   `json:"scan"`
			AlertID string `json:"ack_alert_id"`
			Action  string `json:"action,omitempty"`
		}
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		if args.AlertID != "" {
			if !protocol.ValidJobID(args.AlertID) {
				return fail(errors.New("invalid ack_alert_id"))
			}
			return handle(http.MethodPost, "api/watchdog/alerts/"+args.AlertID+"/ack", map[string]string{"action": args.Action})
		}
		if args.Scan {
			return handle(http.MethodPost, "api/watchdog/scan", nil)
		}
		return handle(http.MethodGet, "api/watchdog", nil)
	case "router_control":
		var args struct {
			Action    string                 `json:"action"`
			ThreadRef string                 `json:"thread_ref"`
			Status    string                 `json:"status"`
			Source    string                 `json:"source"`
			Decision  string                 `json:"decision"`
			Limit     *int                   `json:"limit"`
			Event     *protocol.TriggerEvent `json:"event"`
		}
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		switch args.Action {
		case "status":
			return handle(http.MethodGet, "api/router", nil)
		case "threads":
			return handleQuery(http.MethodGet, "api/router/threads", url.Values{"status": {args.Status}}, nil)
		case "thread":
			return handleQuery(http.MethodGet, "api/router/thread", url.Values{"ref": {args.ThreadRef}}, nil)
		case "triggers":
			query := url.Values{"thread_ref": {args.ThreadRef}, "source": {args.Source}, "decision": {args.Decision}}
			if args.Limit != nil {
				query.Set("limit", strconv.Itoa(*args.Limit))
			}
			return handleQuery(http.MethodGet, "api/triggers", query, nil)
		case "emit":
			if args.Event == nil {
				return fail(errors.New("event is required for emit"))
			}
			return handle(http.MethodPost, "api/triggers", args.Event)
		case "set_thread_state":
			return handle(http.MethodPost, "api/router/thread/state", map[string]string{
				"thread_ref": args.ThreadRef, "status": args.Status,
			})
		default:
			return fail(errors.New("invalid router_control action"))
		}
	case "transfer_files":
		var args struct {
			protocol.TransferRequest
			routedArgs
		}
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		args.TransferRequest.Selector = args.selector(defaultStrategy)
		return run("api/jobs/transfer", args.TransferRequest, args.routedArgs)
	case "fetch_files":
		var args struct {
			protocol.FetchFilesRequest
			routedArgs
		}
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		args.FetchFilesRequest.Selector = args.selector(defaultStrategy)
		var result protocol.FetchFilesResponse
		if err := server.do(ctx, http.MethodPost, "api/files/fetch", nil, args.FetchFilesRequest, &result); err != nil {
			return fail(err)
		}
		var imageData string
		if result.Mode == "read" && strings.HasPrefix(result.MIMEType, "image/") && result.Encoding == "base64" {
			imageData, result.Data = result.Data, ""
		}
		metadata, err := json.Marshal(result)
		if err != nil {
			return fail(err)
		}
		content := []protocol.MCPContent{{Type: "text", Text: string(metadata)}}
		if imageData != "" {
			content = append(content, protocol.MCPContent{Type: "image", MIMEType: result.MIMEType, Data: imageData})
		}
		return toolResult{Content: content}
	case "job_inspect":
		result, err := server.inspect(ctx, in.Arguments)
		if err != nil {
			return fail(err)
		}
		return result
	default:
		return fail(fmt.Errorf("unknown tool %q", in.Name))
	}
}

func (server *Server) refreshNodes(ctx context.Context, nodeID string) error {
	refresh := func(id string) error {
		segment := url.PathEscape(id)
		if segment == "." || segment == ".." {
			segment = strings.ReplaceAll(segment, ".", "%2E")
		}
		return server.do(ctx, http.MethodPost, "api/nodes/"+segment+"/refresh", nil, nil, nil)
	}
	if nodeID != "" {
		return refresh(nodeID)
	}
	var status struct {
		Nodes  []protocol.NodeInfo `json:"nodes"`
		Groups map[string]struct {
			Aliases []protocol.NodeInfo `json:"aliases"`
		} `json:"device_groups"`
	}
	if err := server.do(ctx, http.MethodGet, "api/status", nil, nil, &status); err != nil {
		return err
	}
	var pending sync.WaitGroup
	for _, group := range status.Groups {
		status.Nodes = append(status.Nodes, group.Aliases...)
	}
	for _, node := range status.Nodes {
		if node.Online && node.NodeID != "" {
			pending.Go(func() { _ = refresh(node.NodeID) })
		}
	}
	pending.Wait()
	return ctx.Err()
}

func (server *Server) inspect(ctx context.Context, input json.RawMessage) (toolResult, error) {
	var args struct {
		JobID       string `json:"job_id"`
		WorkflowID  string `json:"workflow_id"`
		SessionID   string `json:"session_id"`
		List        string `json:"list"`
		Status      string `json:"status"`
		Cancel      bool   `json:"cancel"`
		WaitSec     int    `json:"wait_sec"`
		WaitForLog  string `json:"wait_for_log"`
		WaitForPort int    `json:"wait_for_port"`
		ArtifactID  string `json:"artifact_id"`
		NodeID      string `json:"node_id"`
		Offset      int    `json:"offset"`
		Limit       int    `json:"limit"`
		Grep        string `json:"grep"`
		Tail        bool   `json:"tail"`
		Raw         bool   `json:"raw"`
	}
	if err := decodeArgs(input, &args); err != nil {
		return toolResult{}, err
	}
	var fields map[string]json.RawMessage
	if err := decodeArgs(input, &fields); err != nil {
		return toolResult{}, err
	}
	hasAny := func(names ...string) bool {
		for _, name := range names {
			if _, ok := fields[name]; ok {
				return true
			}
		}
		return false
	}
	if hasAny("wait_for_log", "wait_for_port") {
		switch {
		case hasAny("wait_for_log") && hasAny("wait_for_port"):
			return toolResult{}, errors.New("wait_for_log and wait_for_port cannot be combined")
		case hasAny("list", "cancel", "artifact_id", "offset", "limit", "grep", "tail", "raw"):
			return toolResult{}, errors.New("readiness waits cannot be combined with list, cancel, artifact_id, or log slicing")
		case hasAny("session_id") && args.JobID == "":
			return toolResult{}, errors.New("readiness waits require job_id for session inspection")
		case hasAny("wait_for_port") && (args.WaitForPort < 1 || args.WaitForPort > 65535):
			return toolResult{}, errors.New("wait_for_port must be between 1 and 65535")
		case len(args.WaitForLog) > 4096:
			return toolResult{}, errors.New("wait_for_log must be at most 4096 bytes")
		case hasAny("wait_sec") && (args.WaitSec < 1 || args.WaitSec > 120):
			return toolResult{}, errors.New("wait_sec must be between 1 and 120")
		case !hasAny("wait_sec") && (args.WaitForLog != "" || args.WaitForPort != 0):
			args.WaitSec = 30
		}
	}
	if args.List != "" {
		if hasAny("job_id", "workflow_id", "artifact_id", "cancel", "wait_sec", "grep", "tail", "raw") {
			return toolResult{}, errors.New("list cannot be combined with job_id, artifact_id, cancel, wait_sec, grep, tail, or raw")
		}
		if args.List != "jobs" && args.List != "sessions" && args.List != "workflows" {
			return toolResult{}, errors.New("list must be jobs, sessions or workflows")
		}
		query := url.Values{}
		if hasAny("session_id") {
			if args.List == "sessions" {
				return toolResult{}, errors.New("session_id cannot be combined with list sessions")
			}
			if !protocol.ValidSessionID(args.SessionID) {
				return toolResult{}, errors.New("invalid session_id")
			}
			query.Set("session_id", args.SessionID)
		}
		if args.List != "workflows" && hasAny("node_id") {
			query.Set("node_id", args.NodeID)
		}
		if hasAny("status") {
			query.Set("status", args.Status)
		}
		if hasAny("offset") {
			query.Set("offset", strconv.Itoa(args.Offset))
		}
		if hasAny("limit") {
			query.Set("limit", strconv.Itoa(args.Limit))
		}
		return server.inspectJSON(ctx, http.MethodGet, "api/"+args.List, query)
	}
	if hasAny("status") {
		return toolResult{}, errors.New("status requires list")
	}
	if hasAny("workflow_id") {
		if !protocol.ValidJobID(args.WorkflowID) {
			return toolResult{}, errors.New("valid workflow_id is required")
		}
		if hasAny("job_id", "session_id", "artifact_id", "wait_for_log", "wait_for_port", "node_id", "offset", "limit", "grep", "tail", "raw") {
			return toolResult{}, errors.New("workflow_id cannot be combined with job or session inspection fields")
		}
		path := "api/workflows/" + args.WorkflowID
		if args.Cancel {
			return server.inspectJSON(ctx, http.MethodPost, path+"/cancel", nil)
		}
		if hasAny("wait_sec") {
			if args.WaitSec < 1 || args.WaitSec > 120 {
				return toolResult{}, errors.New("wait_sec must be between 1 and 120")
			}
			return server.inspectJSON(ctx, http.MethodGet, path+"/wait", url.Values{"timeout_sec": {strconv.Itoa(args.WaitSec)}})
		}
		return server.inspectJSON(ctx, http.MethodGet, path, nil)
	}
	if args.SessionID != "" && args.JobID == "" && args.ArtifactID == "" {
		if hasAny("wait_sec", "offset", "limit", "grep", "tail", "raw", "node_id") {
			return toolResult{}, errors.New("session inspection cannot be combined with wait_sec, log slicing, or node_id")
		}
		if !protocol.ValidSessionID(args.SessionID) {
			return toolResult{}, errors.New("invalid session_id")
		}
		path := "api/sessions/" + args.SessionID
		if args.Cancel {
			return server.inspectJSON(ctx, http.MethodPost, path+"/cancel", nil)
		}
		return server.inspectJSON(ctx, http.MethodGet, path, nil)
	}
	if args.Tail && args.Offset != 0 {
		return toolResult{}, errors.New("offset and tail cannot be combined")
	}
	slice := args.Offset != 0 || args.Limit != 0 || args.Grep != "" || args.Tail || args.Raw
	if (args.Cancel || args.WaitSec != 0) && (slice || args.ArtifactID != "") {
		return toolResult{}, errors.New("cancel and wait_sec cannot be combined with artifact reads or log slicing")
	}
	if args.ArtifactID != "" || (args.JobID != "" && slice) {
		if args.NodeID == "" || args.ArtifactID == "" {
			if !protocol.ValidJobID(args.JobID) {
				return toolResult{}, errors.New("provide a valid job_id or both artifact_id and node_id")
			}
			var job protocol.JobRecord
			if err := server.do(ctx, http.MethodGet, "api/jobs/"+args.JobID, nil, nil, &job); err != nil {
				return toolResult{}, err
			}
			if args.NodeID == "" {
				args.NodeID = job.NodeID
			}
			if args.ArtifactID == "" {
				args.ArtifactID = job.ArtifactID
				if args.ArtifactID == "" && !job.Terminal() && protocol.HasJobLog(job.Request.Kind) {
					args.ArtifactID = job.JobID
				}
				if args.ArtifactID == "" {
					return toolResult{}, errors.New("job has no artifact_id")
				}
			}
		}
		if !logclean.ValidArtifactID(args.ArtifactID) || args.NodeID == "" || args.NodeID == "." || args.NodeID == ".." {
			return toolResult{}, errors.New("valid artifact_id and node_id are required")
		}
		path := "api/artifacts/" + url.PathEscape(args.NodeID) + "/" + url.PathEscape(args.ArtifactID)
		if args.Raw {
			data, mimeType, err := server.doRaw(ctx, path+"/raw")
			if err != nil {
				return toolResult{}, err
			}
			var encoding string
			if mimeType == logclean.TextArtifactMIME && !utf8.Valid(data) {
				encoding = "base64"
			}
			metadata, _ := json.Marshal(struct {
				ArtifactID string `json:"artifact_id"`
				NodeID     string `json:"node_id"`
				MIMEType   string `json:"mime_type"`
				SizeBytes  int    `json:"size_bytes"`
				Encoding   string `json:"encoding,omitempty"`
			}{args.ArtifactID, args.NodeID, mimeType, len(data), encoding})
			content := []protocol.MCPContent{{Type: "text", Text: string(metadata)}}
			if strings.HasPrefix(mimeType, "image/") {
				content = append(content, protocol.MCPContent{Type: "image", MIMEType: mimeType, Data: base64.StdEncoding.EncodeToString(data)})
			} else if mimeType == logclean.TextArtifactMIME {
				text := string(data)
				if encoding == "base64" {
					text = base64.StdEncoding.EncodeToString(data)
				}
				content = append(content, protocol.MCPContent{Type: "text", Text: text})
			}
			return toolResult{Content: content}, nil
		}
		query := url.Values{}
		if args.Offset != 0 {
			query.Set("offset", strconv.Itoa(args.Offset))
		}
		if args.Limit != 0 {
			query.Set("limit", strconv.Itoa(args.Limit))
		}
		if args.Grep != "" {
			query.Set("grep", args.Grep)
		}
		if args.Tail {
			query.Set("tail", "true")
		}
		return server.inspectJSON(ctx, http.MethodGet, path, query)
	}
	if !protocol.ValidJobID(args.JobID) {
		return toolResult{}, errors.New("valid job_id is required")
	}
	method, path := http.MethodGet, "api/jobs/"+args.JobID
	var query url.Values
	if args.Cancel {
		method, path = http.MethodPost, path+"/cancel"
	} else if args.WaitSec != 0 {
		if args.WaitSec < 1 || args.WaitSec > 120 {
			return toolResult{}, errors.New("wait_sec must be between 1 and 120")
		}
		path += "/wait"
		query = url.Values{"timeout_sec": {strconv.Itoa(args.WaitSec)}}
		if args.WaitForLog != "" {
			query.Set("wait_for_log", args.WaitForLog)
		}
		if args.WaitForPort != 0 {
			query.Set("wait_for_port", strconv.Itoa(args.WaitForPort))
		}
	}
	var job protocol.JobRecord
	if err := server.do(ctx, method, path, query, nil, &job); err != nil {
		return toolResult{}, err
	}
	return renderJob(job), nil
}

func (server *Server) inspectJSON(ctx context.Context, method, path string, query url.Values) (toolResult, error) {
	var result json.RawMessage
	if err := server.do(ctx, method, path, query, nil, &result); err != nil {
		return toolResult{}, err
	}
	return toolResult{Content: []protocol.MCPContent{{Type: "text", Text: string(result)}}}, nil
}

func (server *Server) runWorkflow(ctx context.Context, input protocol.WorkflowRequest, async bool) (workflow protocol.WorkflowRecord, err error) {
	if err := server.submit(ctx, "api/workflows", "workflows", input, &workflow); err != nil {
		return workflow, err
	}
	if !protocol.ValidJobID(workflow.WorkflowID) {
		return workflow, errors.New("hub did not return a valid workflow ID")
	}
	if async {
		return workflow, nil
	}
	id := workflow.WorkflowID
	path := "api/workflows/" + id
	defer func() {
		if ctx.Err() != nil && !workflow.Terminal() {
			cancelCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer stop()
			_ = server.do(cancelCtx, http.MethodPost, path+"/cancel", nil, nil, nil)
		}
	}()
	for !workflow.Terminal() {
		if err := server.waitForUpdate(ctx, path+"/wait", "workflow_id", id, &workflow); err != nil {
			return workflow, err
		}
	}
	return workflow, nil
}

func (server *Server) runJob(ctx context.Context, path string, params any, async bool) (job protocol.JobRecord, err error) {
	if err := server.submit(ctx, path, "jobs", params, &job); err != nil {
		return job, err
	}
	if !protocol.ValidJobID(job.JobID) {
		return job, errors.New("hub did not return a valid job ID")
	}
	if async {
		return job, nil
	}
	id := job.JobID
	defer func() {
		if ctx.Err() != nil && !job.Terminal() {
			cancelCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer stop()
			_ = server.do(cancelCtx, http.MethodPost, "api/jobs/"+id+"/cancel", nil, nil, nil)
		}
	}()
	waitPath := "api/jobs/" + id + "/wait"
	for !job.Terminal() {
		job.LiveTail = ""
		if err := server.waitForUpdate(ctx, waitPath, "job_id", id, &job); err != nil {
			return job, err
		}
	}
	return job, nil
}

// Losing a submission response does not tell us whether the Hub accepted it.
func (server *Server) submit(ctx context.Context, path, list string, data, result any) error {
	err := server.do(ctx, http.MethodPost, path, nil, data, result)
	if ctx.Err() == nil && (interruptedResponse(err) || errors.Is(err, context.DeadlineExceeded)) {
		return fmt.Errorf("未能确认 Hub 是否已接收请求。请先用 job_inspect(list=%q) 核对，避免重复提交。%w", list, err)
	}
	return err
}

// Only replay the read-only long poll. The Hub already accepted the submission.
func (server *Server) waitForUpdate(ctx context.Context, path, key, id string, result any) error {
	query := url.Values{"timeout_sec": {"30"}}
	poll := func() error { return server.do(ctx, http.MethodGet, path, query, nil, result) }
	err := poll()
	if err == nil || ctx.Err() != nil {
		return err
	}
	var op *net.OpError
	if interruptedResponse(err) || (errors.As(err, &op) && op.Op == "dial") {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
			err = poll()
		}
	}
	if err == nil || ctx.Err() != nil {
		return err
	}
	return fmt.Errorf("Hub 已接收请求，等待结果中断。请先用 job_inspect(%s=%q) 查询进度，避免重复提交。%w", key, id, err)
}

func interruptedResponse(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var op *net.OpError
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		(errors.As(err, &op) && (op.Op == "read" || op.Op == "write"))
}

func renderJob(job protocol.JobRecord) toolResult {
	var images []protocol.MCPContent
	if job.Plugin != nil {
		plugin := *job.Plugin
		images, plugin.Images = plugin.Images, nil
		job.Plugin = &plugin
	}
	view := struct {
		protocol.JobResult
		NodeID         string               `json:"node_id"`
		Kind           string               `json:"kind"`
		Session        *protocol.JobSession `json:"session,omitempty"`
		ParentJobID    string               `json:"parent_job_id,omitempty"`
		ThreadRef      string               `json:"thread_ref,omitempty"`
		DeliveryPath   string               `json:"delivery_path,omitempty"`
		DeliveryRegion string               `json:"delivery_region,omitempty"`
	}{job.JobResult, job.NodeID, job.Request.Kind, job.Session, job.Request.ParentJobID, job.Request.ThreadRef, job.DeliveryPath, job.DeliveryRegion}
	raw, _ := json.Marshal(view)
	content := append([]protocol.MCPContent{{Type: "text", Text: string(raw)}}, images...)
	return toolResult{Content: content, IsError: job.Status == protocol.Failed || job.Status == protocol.Cancelled}
}

func (server *Server) do(ctx context.Context, method, path string, query url.Values, data, result any) error {
	response, err := server.request(ctx, method, path, query, data)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if result == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(response.Body, 32<<20)).Decode(result)
}

func (server *Server) doRaw(ctx context.Context, path string) ([]byte, string, error) {
	response, err := server.request(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return nil, "", err
	}
	defer response.Body.Close()
	if response.ContentLength > logclean.MaxRawArtifactBytes {
		return nil, "", errors.New("raw artifact exceeds the size limit")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, logclean.MaxRawArtifactBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > logclean.MaxRawArtifactBytes {
		return nil, "", errors.New("raw artifact exceeds the size limit")
	}
	return data, logclean.RawArtifactMIME(response.Header.Get("Content-Type")), nil
}

func (server *Server) request(ctx context.Context, method, path string, query url.Values, data any) (*http.Response, error) {
	address := server.hub.JoinPath(path)
	address.RawQuery = query.Encode()
	var input io.Reader
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			return nil, err
		}
		input = bytes.NewReader(raw)
	}
	request, err := http.NewRequestWithContext(ctx, method, address.String(), input)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+server.token)
	request.Header.Set("X-Banyan-Origin", protocol.OriginMCP)
	request.Header.Set("X-Banyan-Connection-Id", server.connID)
	server.mu.Lock()
	clientName := server.clientName
	server.mu.Unlock()
	if clientName != "" {
		request.Header.Set("X-Banyan-Client", clientName)
	}
	if session, ok := ctx.Value(jobSessionContextKey{}).(jobSessionMeta); ok {
		if session.id != "" {
			request.Header.Set("X-Banyan-Session-Id", session.id)
		}
		if session.title != "" {
			request.Header.Set("X-Banyan-Session-Title", session.title)
		}
	}
	if data != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if path == "api/plugins/call" {
		request.Header.Set("Prefer", "respond-async")
	}
	response, err := server.client.Do(request)
	if err != nil {
		// The request URL can contain private search terms or thread references.
		var requestErr *url.Error
		if errors.As(err, &requestErr) {
			err = requestErr.Err
		}
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			if addr, ok := op.Addr.(*net.TCPAddr); ok && addr.IP.IsLoopback() {
				return nil, fmt.Errorf("无法连接本机 Hub。请确认 Hub 已启动并核对监听端口，再用 cluster_status 检查。%w", err)
			}
			return nil, fmt.Errorf("无法连接 Hub %s。请核对 Hub 地址和网络，再用 cluster_status 检查。%w", server.hub.Host, err)
		}
		return nil, fmt.Errorf("Hub %s 请求失败。%w", server.hub.Host, err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		defer response.Body.Close()
		var failure struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(response.Body, 8192)).Decode(&failure)
		if failure.Error == "" {
			failure.Error = response.Status
		}
		return nil, fmt.Errorf("hub HTTP %d: %s", response.StatusCode, failure.Error)
	}
	return response, nil
}
