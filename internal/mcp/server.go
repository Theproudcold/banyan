// Package mcp serves Banyan's fixed tool catalog over MCP stdio.
package mcp

import (
	"bufio"
	"bytes"
	"context"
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

	"banyan/internal/logclean"
	"banyan/internal/protocol"
)

type Server struct {
	hub    *url.URL
	token  string
	client *http.Client
	diag   io.Writer
}

func New(hubURL, token string, diagnostics io.Writer) (*Server, error) {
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
	return &Server{
		hub: base, token: token, diag: diagnostics,
		client: &http.Client{
			Timeout:       140 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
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
	tool("cluster_status", "Read live cluster health and byte savings.", "", ""),
	tool("discover_plugins", "Load tool schemas for one enabled plugin.", `"plugin":{"type":"string"},"target_node":{"type":"string"}`, `"plugin"`),
	tool("call_plugin_tool", "Call a discovered tool on an eligible worker.", `"plugin":{"type":"string"},"tool":{"type":"string"},"arguments":{"type":"object"},"target_node":{"type":"string"}`, `"plugin","tool"`),
	tool("run_command", "Run an executable with load-aware routing and cleaned output.",
		`"command":{"type":"string"},"args":{"type":"array","items":{"type":"string"}},"dir":{"type":"string"},"target_node":{"type":"string"},"os":{"type":"string"},"require_caps":{"type":"array","items":{"type":"string"}}`, `"command"`),
	tool("run_pipeline", "Optionally sync a repo, then run steps until one fails.",
		`"repo_path":{"type":"string"},"include_overlay":{"type":"boolean"},"target_node":{"type":"string"},"steps":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string"},"command":{"type":"string"},"args":{"type":"array","items":{"type":"string"}},"dir":{"type":"string"}},"required":["command"]}}`, `"steps"`),
	tool("run_remote_codex", "Run Codex on an isolated worker branch and return its diff.",
		`"repo_path":{"type":"string"},"prompt":{"type":"string"},"target_node":{"type":"string"},"timeout_sec":{"type":"integer"},"sandbox":{"enum":["workspace-write","read-only","danger-full-access"],"default":"workspace-write"},"extra_args":{"type":"array","items":{"type":"string"}}`, `"repo_path","prompt"`),
	tool("job_inspect", "Read or cancel a job, or fetch a slice of an artifact.",
		`"job_id":{"type":"string"},"cancel":{"type":"boolean"},"artifact_id":{"type":"string"},"node_id":{"type":"string"},"offset":{"type":"integer"},"limit":{"type":"integer"},"grep":{"type":"string"}`, ""),
}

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
		scanner.Buffer(make([]byte, 64<<10), 4<<20)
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
					Version string `json:"protocolVersion"`
				}
				if json.Unmarshal(request.Params, &params) != nil || params.Version == "" || initialized {
					send(rpcError(request.ID, -32602, "Invalid initialization"))
					continue
				}
				initialized = true
				respond(request.ID, map[string]any{
					"protocolVersion": protocol.NegotiateMCPVersion(params.Version),
					"capabilities":    map[string]any{"tools": struct{}{}},
					"serverInfo":      map[string]string{"name": "banyan", "version": "1.0.0"},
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
	TargetNode string   `json:"target_node"`
	OS         string   `json:"os"`
	Caps       []string `json:"require_caps"`
}

func (args routedArgs) selector() protocol.ScheduleSelector {
	return protocol.ScheduleSelector{TargetNode: args.TargetNode, OS: args.OS, RequireCaps: args.Caps}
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
	run := func(path string, params any) toolResult {
		job, err := server.runJob(ctx, path, params)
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
		return run("api/plugins/call", args.PluginCallRequest)
	case "run_command":
		var args struct {
			protocol.JobRequest
			routedArgs
		}
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		args.JobRequest.Kind, args.JobRequest.Selector = protocol.Command, args.selector()
		return run("api/jobs/run", args.JobRequest)
	case "run_pipeline":
		var args struct {
			protocol.PipelineRequest
			routedArgs
		}
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		args.PipelineRequest.Selector = args.selector()
		return run("api/jobs/pipeline", args.PipelineRequest)
	case "run_remote_codex":
		var args struct {
			protocol.RemoteCodexRequest
			routedArgs
		}
		if err := decodeArgs(in.Arguments, &args); err != nil {
			return fail(err)
		}
		args.RemoteCodexRequest.Selector = args.selector()
		return run("api/jobs/codex", args.RemoteCodexRequest)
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
		Cancel     bool   `json:"cancel"`
		ArtifactID string `json:"artifact_id"`
		NodeID     string `json:"node_id"`
		Offset     int    `json:"offset"`
		Limit      int    `json:"limit"`
		Grep       string `json:"grep"`
	}
	if err := decodeArgs(input, &args); err != nil {
		return toolResult{}, err
	}
	if args.ArtifactID != "" && !args.Cancel {
		if !logclean.ValidArtifactID(args.ArtifactID) || args.NodeID == "" || args.NodeID == "." || args.NodeID == ".." {
			return toolResult{}, errors.New("valid artifact_id and node_id are required")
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
		var result json.RawMessage
		path := "api/artifacts/" + url.PathEscape(args.NodeID) + "/" + url.PathEscape(args.ArtifactID)
		if err := server.do(ctx, http.MethodGet, path, query, nil, &result); err != nil {
			return toolResult{}, err
		}
		return toolResult{Content: []protocol.MCPContent{{Type: "text", Text: string(result)}}}, nil
	}
	if !protocol.ValidJobID(args.JobID) {
		return toolResult{}, errors.New("valid job_id is required")
	}
	method, path := http.MethodGet, "api/jobs/"+args.JobID
	if args.Cancel {
		method, path = http.MethodPost, path+"/cancel"
	}
	var job protocol.JobRecord
	if err := server.do(ctx, method, path, nil, nil, &job); err != nil {
		return toolResult{}, err
	}
	return renderJob(job), nil
}

func (server *Server) runJob(ctx context.Context, path string, params any) (job protocol.JobRecord, err error) {
	if err := server.do(ctx, http.MethodPost, path, nil, params, &job); err != nil {
		return job, err
	}
	if !protocol.ValidJobID(job.JobID) {
		return job, errors.New("hub did not return a valid job ID")
	}
	id := job.JobID
	defer func() {
		if ctx.Err() != nil && !job.Terminal() {
			cancelCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer stop()
			_ = server.do(cancelCtx, http.MethodPost, "api/jobs/"+id+"/cancel", nil, nil, nil)
		}
	}()
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for !job.Terminal() {
		select {
		case <-ctx.Done():
			return job, ctx.Err()
		case <-ticker.C:
		}
		if err := server.do(ctx, http.MethodGet, "api/jobs/"+id, nil, nil, &job); err != nil {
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
		NodeID string `json:"node_id"`
		Kind   string `json:"kind"`
	}{job.JobResult, job.NodeID, job.Request.Kind}
	raw, _ := json.Marshal(view)
	content := append([]protocol.MCPContent{{Type: "text", Text: string(raw)}}, images...)
	return toolResult{Content: content, IsError: job.Status == protocol.Failed || job.Status == protocol.Cancelled}
}

func (server *Server) do(ctx context.Context, method, path string, query url.Values, data, result any) error {
	address := server.hub.JoinPath(path)
	address.RawQuery = query.Encode()
	var input io.Reader
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			return err
		}
		input = bytes.NewReader(raw)
	}
	request, err := http.NewRequestWithContext(ctx, method, address.String(), input)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+server.token)
	if data != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if path == "api/plugins/call" {
		request.Header.Set("Prefer", "respond-async")
	}
	response, err := server.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body := io.LimitReader(response.Body, 32<<20)
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var failure struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(body, 8192)).Decode(&failure)
		if failure.Error == "" {
			failure.Error = response.Status
		}
		return fmt.Errorf("hub HTTP %d: %s", response.StatusCode, failure.Error)
	}
	if result == nil {
		return nil
	}
	return json.NewDecoder(body).Decode(result)
}
