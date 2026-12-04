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
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"banyan/internal/logclean"
	"banyan/internal/protocol"
	"banyan/internal/tlsutil"
	"banyan/internal/transfer"
	"banyan/internal/version"
)

type Server struct {
	hub    *url.URL
	token  string
	client *http.Client
	diag   io.Writer
	connID string

	mu         sync.Mutex
	clientName string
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
	return &Server{
		hub: base, token: token, diag: diagnostics, client: client,
		connID: "mcp-" + hex.EncodeToString(nonce[:]),
	}, nil
}

func tool(name, description, fields, required string) protocol.MCPTool {
	schema := `{"type":"object","properties":{` + fields + `}`
	if required != "" {
		schema += `,"required":[` + required + `]`
	}
	return protocol.MCPTool{Name: name, Description: description, InputSchema: json.RawMessage(schema + "}")}
}

var tools = []protocol.MCPTool{
	tool("cluster_status", "Read cluster health and byte savings.", "", ""),
	tool("discover_plugins", "List a plugin's tools and schemas.",
		`"plugin":{"type":"string"},"target_node":{"type":"string"},"refresh":{"type":"boolean"}`, `"plugin"`),
	tool("call_plugin_tool", "Call a tool on an eligible worker.",
		`"plugin":{"type":"string"},"tool":{"type":"string"},"arguments":{"type":"object"},`+jobRoutingFields, `"plugin","tool"`),
	tool("run_command", "Run a command with timeout_sec. For long jobs use async=true, then job_inspect(job_id, wait_sec).",
		`"command":{"type":"string"},"args":{"type":"array","items":{"type":"string"}},"dir":{"type":"string"},"env":{"type":"object"},"timeout_sec":{"type":"integer"},"gui_exclusive":{"type":"boolean"},`+shellCommandFields+`,`+jobRoutingFields, `"command"`),
	tool("run_pipeline", "Sync an optional repo and run steps until failure. Supports timeout_sec and async.",
		`"repo_path":{"type":"string"},"include_overlay":{"type":"boolean"},"timeout_sec":{"type":"integer"},`+jobRoutingFields+
			`,"steps":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string"},"command":{"type":"string"},"args":{"type":"array","items":{"type":"string"}},"dir":{"type":"string"},"timeout_sec":{"type":"integer"},`+shellCommandFields+`},"required":["command"]}}`, `"steps"`),
	tool("run_remote_codex", "Run Codex on an isolated branch and return its diff.",
		`"repo_path":{"type":"string"},"prompt":{"type":"string"},"target_node":{"type":"string"},"timeout_sec":{"type":"integer"},"sandbox":{"enum":["workspace-write","read-only","danger-full-access"],"default":"workspace-write"},"extra_args":{"type":"array","items":{"type":"string"}},`+jobModeFields, `"repo_path","prompt"`),
	tool("job_inspect", "List jobs or sessions. Inspect or cancel by job_id or session_id. Wait for a job with wait_sec, or read live logs and artifacts with tail, offset, limit, grep, or raw.",
		`"job_id":{"type":"string"},"session_id":{"type":"string"},"list":{"enum":["jobs","sessions"]},"status":{"type":"string"},"cancel":{"type":"boolean"},"wait_sec":{"type":"integer"},"artifact_id":{"type":"string"},"node_id":{"type":"string"},"offset":{"type":"integer"},"limit":{"type":"integer"},"grep":{"type":"string"},"tail":{"type":"boolean"},"raw":{"type":"boolean"}`, ""),
	tool("transfer_files", "Send Hub files, inline files, or a unified patch to an allowed Worker directory. Use dry_run to preflight.",
		`"target_dir":{"type":"string"},"source_dir":{"type":"string"},"paths":{"type":"array","items":{"type":"string"}},"git_dirty":{"type":"boolean"},`+
			`"files":{"type":"array","items":{"type":"object","properties":{"path":{"type":"string"},"data":{"type":"string"},"encoding":{"enum":["","utf8","base64"]},"sha256":{"type":"string"},"executable":{"type":"boolean"},"delete":{"type":"boolean"}},"required":["path"]}},`+
			`"patch":{"type":"string"},"patch_encoding":{"enum":["","utf8","base64"]},"patch_sha256":{"type":"string"},"dry_run":{"type":"boolean"},`+jobRoutingFields, `"target_dir"`),
}

const instructions = `# Banyan

Use cluster_status to find available Worker nodes and discover_plugins to get a plugin's tool schemas before calling it.

Use shell (for example, auto) in run_command or a pipeline step to run a script without args. Use stdin to pass up to 1 MiB of input to the command.

run_command, run_pipeline, and run_remote_codex accept timeout_sec (1..86400). For builds, installs, or tests likely to exceed about 60 seconds, set async: true and timeout_sec together. Use job_inspect with the returned job_id and wait_sec between 30 and 120, repeating until the job reaches a terminal state.

Use optional session_id and session_title to group related calls. The Hub groups calls automatically when session_id is omitted. In job_inspect, use list with jobs or sessions, or pass session_id to inspect a session. Set cancel: true with job_id or session_id to stop active work.

Read live or completed job logs with job_inspect using job_id, tail: true, and limit: 120. For paging, use offset and limit, then continue at next_offset. Use grep to search. For a saved diff or image, pass artifact_id together with job_id or node_id. Use raw: true to fetch it whole.

Use transfer_files with source_dir and git_dirty or paths to stage Hub files, files for inline content, or patch for a unified diff. The Worker checks allowed_transfer_roots and SHA-256 before writing. Use dry_run: true to preflight.`

const (
	jobModeFields      = `"strategy":{"type":"string"},"async":{"type":"boolean"},"session_id":{"type":"string"},"session_title":{"type":"string"}`
	jobRoutingFields   = `"target_node":{"type":"string"},"os":{"type":"string"},"require_caps":{"type":"array","items":{"type":"string"}},` + jobModeFields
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
	loopErr := func() error {
		for {
			var frame input
			select {
			case <-ctx.Done():
				return ctx.Err()
			case read, ok := <-lines:
				if !ok {
					return nil
				}
				frame = read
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
					"instructions":    instructions,
				})
			case "ping":
				respond(request.ID, struct{}{})
			case "tools/list", "tools/call":
				if !initialized {
					send(rpcError(request.ID, -32002, "Initialize the MCP session first"))
					continue
				}
				if request.Method == "tools/list" {
					respond(request.ID, map[string]any{"tools": tools})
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
	TargetNode   string   `json:"target_node"`
	OS           string   `json:"os"`
	Caps         []string `json:"require_caps"`
	Strategy     string   `json:"strategy"`
	Async        bool     `json:"async"`
	SessionID    string   `json:"session_id,omitempty"`
	SessionTitle string   `json:"session_title,omitempty"`
}

type jobSessionContextKey struct{}

type jobSessionMeta struct {
	id    string
	title string
}

func (args routedArgs) selector() protocol.ScheduleSelector {
	return protocol.ScheduleSelector{TargetNode: args.TargetNode, OS: args.OS, RequireCaps: args.Caps, Strategy: args.Strategy}
}

func (server *Server) call(ctx context.Context, in toolInvocation) toolResult {
	fail := func(err error) toolResult {
		return toolResult{IsError: true, Content: []protocol.MCPContent{{Type: "text", Text: err.Error()}}}
	}
	handle := func(method, path string, params any) toolResult {
		var result json.RawMessage
		if err := server.do(ctx, method, path, nil, params, &result); err != nil {
			return fail(err)
		}
		return toolResult{Content: []protocol.MCPContent{{Type: "text", Text: string(result)}}}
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
	switch in.Name {
	case "cluster_status":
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
		args.PluginCallRequest.Selector = args.selector()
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
		input.Kind, input.Selector = protocol.Command, args.selector()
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
		args.PipelineRequest.Selector = args.selector()
		return run("api/jobs/pipeline", args.PipelineRequest, args.routedArgs)
	case "run_remote_codex":
		var args struct {
			protocol.RemoteCodexRequest
			routedArgs
		}
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		args.RemoteCodexRequest.Selector = args.selector()
		return run("api/jobs/codex", args.RemoteCodexRequest, args.routedArgs)
	case "transfer_files":
		var args struct {
			protocol.TransferRequest
			routedArgs
		}
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		args.TransferRequest.Selector = args.selector()
		return run("api/jobs/transfer", args.TransferRequest, args.routedArgs)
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

func (server *Server) inspect(ctx context.Context, input json.RawMessage) (toolResult, error) {
	var args struct {
		JobID      string `json:"job_id"`
		SessionID  string `json:"session_id"`
		List       string `json:"list"`
		Status     string `json:"status"`
		Cancel     bool   `json:"cancel"`
		WaitSec    int    `json:"wait_sec"`
		ArtifactID string `json:"artifact_id"`
		NodeID     string `json:"node_id"`
		Offset     int    `json:"offset"`
		Limit      int    `json:"limit"`
		Grep       string `json:"grep"`
		Tail       bool   `json:"tail"`
		Raw        bool   `json:"raw"`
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
	if args.List != "" {
		if hasAny("job_id", "artifact_id", "cancel", "wait_sec", "grep", "tail", "raw") {
			return toolResult{}, errors.New("list cannot be combined with job_id, artifact_id, cancel, wait_sec, grep, tail, or raw")
		}
		if args.List != "jobs" && args.List != "sessions" {
			return toolResult{}, errors.New("list must be jobs or sessions")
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
		if hasAny("node_id") {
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

func (server *Server) runJob(ctx context.Context, path string, params any, async bool) (job protocol.JobRecord, err error) {
	if err := server.do(ctx, http.MethodPost, path, nil, params, &job); err != nil {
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
	query := url.Values{"timeout_sec": {"30"}}
	for !job.Terminal() {
		if err := server.do(ctx, http.MethodGet, waitPath, query, nil, &job); err != nil {
			return job, err
		}
	}
	return job, nil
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
		NodeID  string               `json:"node_id"`
		Kind    string               `json:"kind"`
		Session *protocol.JobSession `json:"session,omitempty"`
	}{job.JobResult, job.NodeID, job.Request.Kind, job.Session}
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
		return nil, err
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
