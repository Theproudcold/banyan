package plugin

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"banyan/internal/procutil"
	"banyan/internal/protocol"
)

const (
	egoServerNamePattern = `^[A-Za-z0-9._-]{1,64}$`
	egoOutputLimit       = 4 << 20
)

var egoServerName = regexp.MustCompile(egoServerNamePattern)

var egoTools = []protocol.MCPTool{
	{
		Name: "ego_run_script", Description: "Run a JavaScript module with Ego Lite's browser automation API.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{` +
			`"script":{"type":"string","minLength":1},` +
			`"server_name":{"type":"string","pattern":"` + egoServerNamePattern + `"},` +
			`"timeout_sec":{"type":"integer","minimum":1,"maximum":600,"default":90}` +
			`},"required":["script"],"additionalProperties":false}`),
	},
	{
		Name: "ego_version", Description: "Show the ego-browser executable path and version.",
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false}`),
	},
	{
		Name: "ego_skill", Description: "Print the installed ego-browser usage guide.",
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false}`),
	},
	{
		Name: "ego_import_list", Description: "List browser profiles available to import into Ego Lite.",
		InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false}`),
	},
}

type egoResult struct {
	Content []protocol.MCPContent `json:"content"`
	IsError bool                  `json:"isError,omitempty"`
}

// ServeEgoLite serves newline-delimited MCP. Closing stdin cancels active tools.
func ServeEgoLite(ctx context.Context, in io.Reader, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	var calls sync.WaitGroup
	defer func() {
		cancel()
		calls.Wait()
	}()
	lines := make(chan []byte)
	var scanErr error
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(in)
		scanner.Buffer(make([]byte, 64<<10), maxMessage)
		for scanner.Scan() {
			select {
			case lines <- bytes.Clone(scanner.Bytes()):
			case <-ctx.Done():
				return
			}
		}
		scanErr = scanner.Err()
	}()

	type completion struct {
		id     json.RawMessage
		ctx    context.Context
		result egoResult
	}
	finished := make(chan completion)
	pending := make(map[string]context.CancelFunc)
	encoder := json.NewEncoder(out)
	initialized := false
	for {
		reply := protocol.RPCMessage{JSONRPC: "2.0", ID: json.RawMessage("null")}
		var result any
		select {
		case <-ctx.Done():
			return ctx.Err()
		case call := <-finished:
			cancelled := call.ctx.Err() != nil
			pending[string(call.id)]()
			delete(pending, string(call.id))
			if cancelled {
				continue
			}
			reply.ID, result = call.id, call.result
		case line, ok := <-lines:
			if !ok {
				return scanErr
			}
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var request protocol.RPCMessage
			switch {
			case !json.Valid(line):
				reply.Error = &protocol.RPCError{Code: -32700, Message: "Parse error"}
			case json.Unmarshal(line, &request) != nil || request.JSONRPC != "2.0" || request.Method == "" || !egoRequestID(request.ID):
				reply.Error = &protocol.RPCError{Code: -32600, Message: "Invalid request"}
			case len(request.ID) == 0:
				if request.Method == "notifications/cancelled" {
					var notice struct {
						ID json.RawMessage `json:"requestId"`
					}
					if json.Unmarshal(request.Params, &notice) == nil && pending[string(notice.ID)] != nil {
						pending[string(notice.ID)]()
					}
				}
				continue
			default:
				reply.ID = request.ID
				switch request.Method {
				case "initialize":
					var params struct {
						Version string `json:"protocolVersion"`
					}
					if initialized || json.Unmarshal(request.Params, &params) != nil || params.Version == "" {
						reply.Error = &protocol.RPCError{Code: -32602, Message: "Invalid initialization"}
						break
					}
					initialized = true
					result = map[string]any{
						"protocolVersion": protocol.NegotiateMCPVersion(params.Version),
						"capabilities":    map[string]any{"tools": struct{}{}},
						"serverInfo":      map[string]string{"name": "ego-lite", "version": "1.0.0"},
					}
				case "ping":
					result = struct{}{}
				case "tools/list", "tools/call":
					if !initialized {
						reply.Error = &protocol.RPCError{Code: -32002, Message: "Initialize the MCP session first"}
						break
					}
					if request.Method == "tools/list" {
						result = map[string]any{"tools": egoTools}
						break
					}
					var invocation struct {
						Name string          `json:"name"`
						Args json.RawMessage `json:"arguments"`
					}
					var args map[string]json.RawMessage
					if json.Unmarshal(request.Params, &invocation) != nil || invocation.Name == "" ||
						(len(invocation.Args) != 0 && (json.Unmarshal(invocation.Args, &args) != nil || args == nil)) {
						reply.Error = &protocol.RPCError{Code: -32602, Message: "Invalid tool parameters"}
						break
					}
					id := string(request.ID)
					if pending[id] != nil || len(pending) >= 16 {
						reply.Error = &protocol.RPCError{Code: -32000, Message: "Duplicate request ID or too many pending calls"}
						break
					}
					callCtx, stop := context.WithCancel(ctx)
					pending[id] = stop
					calls.Go(func() {
						result := callEgoTool(callCtx, invocation.Name, args)
						select {
						case finished <- completion{request.ID, callCtx, result}:
						case <-ctx.Done():
						}
					})
					continue
				default:
					reply.Error = &protocol.RPCError{Code: -32601, Message: "Method not found"}
				}
			}
		}
		if reply.Error == nil {
			raw, err := json.Marshal(result)
			if err != nil {
				return err
			}
			reply.Result = raw
		}
		if err := encoder.Encode(reply); err != nil {
			return err
		}
	}
}

func egoRequestID(id json.RawMessage) bool {
	return len(id) == 0 || id[0] == '"' || id[0] == '-' || id[0] >= '0' && id[0] <= '9'
}

func callEgoTool(ctx context.Context, name string, args map[string]json.RawMessage) egoResult {
	text, err := runEgoTool(ctx, name, args)
	if err != nil {
		if text != "" {
			text = "\n" + text
		}
		text = err.Error() + text
	}
	return egoResult{Content: []protocol.MCPContent{{Type: "text", Text: text}}, IsError: err != nil}
}

func runEgoTool(ctx context.Context, name string, args map[string]json.RawMessage) (string, error) {
	if name == "ego_run_script" {
		return runEgoScript(ctx, args)
	}
	if len(args) != 0 {
		return "", fmt.Errorf("%s takes no arguments", name)
	}
	switch name {
	case "ego_version":
		return runEgoBrowser(ctx, 15, true, "--version")
	case "ego_skill":
		return runEgoBrowser(ctx, 15, false, "skill")
	case "ego_import_list":
		return runEgoBrowser(ctx, 15, false, "import", "list")
	default:
		return "", fmt.Errorf("unknown tool %q", name)
	}
}

func runEgoScript(ctx context.Context, args map[string]json.RawMessage) (string, error) {
	var script string
	if json.Unmarshal(args["script"], &script) != nil || script == "" {
		return "", errors.New("script must be a non-empty string")
	}
	timeout := 90
	var cliArgs []string
	for key, value := range args {
		switch key {
		case "script":
		case "server_name":
			var name string
			if json.Unmarshal(value, &name) != nil || !egoServerName.MatchString(name) {
				return "", fmt.Errorf("server_name must match %s", egoServerNamePattern)
			}
			cliArgs = append(cliArgs, "--ego-server-name="+name)
		case "timeout_sec":
			timeout = 0
			if json.Unmarshal(value, &timeout) != nil || timeout < 1 || timeout > 600 {
				return "", errors.New("timeout_sec must be an integer between 1 and 600")
			}
		default:
			return "", fmt.Errorf("unknown script argument %q", key)
		}
	}
	dir, err := os.MkdirTemp("", "banyan-ego-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	path, err := filepath.Abs(filepath.Join(dir, "script.mjs"))
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		return "", err
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	if runtime.GOOS == "windows" {
		if unc, ok := strings.CutPrefix(uri.Path, "//"); ok {
			uri.Host, uri.Path, _ = strings.Cut(unc, "/")
		}
		uri.Path = "/" + uri.Path
	}
	entryPoint := "await import('" + strings.ReplaceAll(uri.String(), "'", "%27") + "')"
	return runEgoBrowser(ctx, timeout, false, append(cliArgs, "nodejs", "-e", entryPoint)...)
}

func runEgoBrowser(ctx context.Context, seconds int, showPath bool, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
	defer cancel()
	binary := cmp.Or(os.Getenv("BANYAN_EGO_BROWSER_BIN"), "ego-browser")
	path, err := exec.LookPath(binary)
	if err != nil {
		return "", err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", err
	}
	cmd, err := procutil.Command(path, args...)
	if err != nil {
		return "", err
	}
	var output egoOutput
	cmd.Stdout, cmd.Stderr = &output, &output
	cmd.WaitDelay = 2 * time.Second
	err = procutil.Run(ctx, cmd)
	text := output.buffer.String()
	if output.truncated {
		text += "\n[ego-browser output truncated at 4 MiB]"
	}
	if showPath {
		text = path + "\n" + text
	}
	return text, err
}

type egoOutput struct {
	buffer    bytes.Buffer
	truncated bool
}

func (out *egoOutput) Write(data []byte) (int, error) {
	// Leave space for JSON escaping within the host's frame limit.
	size := min(len(data), egoOutputLimit-out.buffer.Len())
	_, _ = out.buffer.Write(data[:size])
	out.truncated = out.truncated || size < len(data)
	return len(data), nil
}
