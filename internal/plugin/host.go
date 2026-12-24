// Package plugin hosts opt-in MCP stdio processes on a worker.
package plugin

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"banyan/internal/config"
	"banyan/internal/logclean"
	"banyan/internal/procutil"
	"banyan/internal/protocol"
)

const (
	maxMessage = 32 << 20
	maxSchema  = 32 << 10
	maxTools   = 128
)

type GUILease func(context.Context) (release func(), err error)

type Host struct {
	mu        sync.RWMutex
	plugins   map[string]*instance
	artifacts *logclean.ArtifactStore
	enterGUI  GUILease
	maxText   int
	maxImage  int
	paused    atomic.Bool
	closed    atomic.Bool
	idleWG    sync.WaitGroup
	retiredWG sync.WaitGroup
	stopWG    sync.WaitGroup
}

type instance struct {
	cfg                 config.PluginConfig
	retired             atomic.Bool
	gate                chan struct{}
	mu                  sync.Mutex
	proc                *process
	discovery           *protocol.PluginDiscoverResponse
	idleTimer           *time.Timer
	idleGen             uint64
	idleTimeoutOverride time.Duration
}

func New(cfg config.Config, artifacts *logclean.ArtifactStore, enterGUI GUILease) *Host {
	if cfg.MaxOutputBytes <= 0 {
		cfg.MaxOutputBytes = logclean.DefaultMaxOutputBytes
	}
	if cfg.MaxImageBytes <= 0 {
		cfg.MaxImageBytes = logclean.DefaultMaxImageBytes
	}
	host := &Host{
		plugins: make(map[string]*instance), artifacts: artifacts, enterGUI: enterGUI,
		maxText: min(cfg.MaxOutputBytes, 1<<20), maxImage: min(cfg.MaxImageBytes, 8<<20),
	}
	host.Reconcile(cfg)
	return host
}

// Reconcile keeps unchanged plugin instances and retires processes whose configuration changed.
func (host *Host) Reconcile(cfg config.Config) {
	enabled := make(map[string]config.PluginConfig, len(cfg.Plugins))
	for _, item := range cfg.Plugins {
		if item.Enabled {
			enabled[item.Name] = item
		}
	}
	host.mu.Lock()
	if host.closed.Load() {
		host.mu.Unlock()
		return
	}
	var retired []*instance
	for name, item := range host.plugins {
		if next, ok := enabled[name]; ok && reflect.DeepEqual(item.cfg, next) {
			delete(enabled, name)
			continue
		}
		item.retired.Store(true)
		retired = append(retired, item)
		delete(host.plugins, name)
	}
	for name, item := range enabled {
		host.plugins[name] = &instance{cfg: item.Clone(), gate: make(chan struct{}, 1)}
	}
	if len(retired) > 0 {
		host.retiredWG.Add(1)
	}
	host.mu.Unlock()
	if len(retired) > 0 {
		defer host.retiredWG.Done()
		var processes sync.WaitGroup
		for _, item := range retired {
			processes.Go(func() { host.stopInstance(item, true) })
		}
		processes.Wait()
	}
}

func (host *Host) lookup(name string) *instance {
	host.mu.RLock()
	defer host.mu.RUnlock()
	return host.plugins[name]
}

func (host *Host) SetPaused(paused bool) {
	host.paused.Store(paused)
	if paused {
		host.stopProcesses(false)
	}
}

func (host *Host) Close() {
	host.mu.Lock()
	host.closed.Store(true)
	host.mu.Unlock()
	host.stopProcesses(true)
	host.stopWG.Wait()
	host.retiredWG.Wait()
	host.idleWG.Wait()
}

func (host *Host) stopProcesses(wait bool) {
	host.mu.RLock()
	items := make([]*instance, 0, len(host.plugins))
	for _, item := range host.plugins {
		items = append(items, item)
	}
	host.mu.RUnlock()
	for _, item := range items {
		host.stopInstance(item, wait)
	}
}

func (host *Host) stopInstance(item *instance, wait bool) {
	item.mu.Lock()
	host.cancelIdleLocked(item)
	proc := item.proc
	item.mu.Unlock()
	if proc != nil {
		if !wait && proc.self {
			host.stopWG.Go(proc.stop)
			return
		}
		proc.stop()
		if wait {
			<-proc.done
			<-proc.readDone
		}
	}
}

func (host *Host) cancelIdleLocked(item *instance) {
	item.idleGen++
	if item.idleTimer != nil {
		if item.idleTimer.Stop() {
			// A stopped timer will not run its callback to release the wait group.
			host.idleWG.Done()
		}
		item.idleTimer = nil
	}
}

func (host *Host) scheduleIdleLocked(item *instance, proc *process) {
	const maxIdleSeconds = int64((1<<63 - 1) / time.Second)
	seconds := min(int64(cmp.Or(item.cfg.IdleTimeoutSec, 600)), maxIdleSeconds)
	idleDuration := cmp.Or(item.idleTimeoutOverride, time.Duration(seconds)*time.Second)
	generation := item.idleGen
	host.idleWG.Add(1)
	item.idleTimer = time.AfterFunc(idleDuration, func() {
		defer host.idleWG.Done()
		item.mu.Lock()
		if item.idleGen != generation || item.proc != proc {
			item.mu.Unlock()
			return
		}
		select {
		case item.gate <- struct{}{}:
			defer func() { <-item.gate }()
		default:
			item.mu.Unlock()
			return
		}
		item.idleTimer = nil
		item.proc = nil
		item.mu.Unlock()
		proc.stop()
		<-proc.done
		<-proc.readDone
	})
}

func (host *Host) Discover(ctx context.Context, name string) (protocol.PluginDiscoverResponse, error) {
	return host.DiscoverWithRefresh(ctx, name, false)
}

func (host *Host) DiscoverWithRefresh(ctx context.Context, name string, refresh bool) (protocol.PluginDiscoverResponse, error) {
	result := protocol.PluginDiscoverResponse{Plugin: name, Tools: []protocol.MCPTool{}}
	item := host.lookup(name)
	if item == nil {
		return result, fmt.Errorf("plugin %q is not enabled", name)
	}
	item.mu.Lock()
	cached := item.discovery
	closed := host.closed.Load()
	item.mu.Unlock()
	if closed {
		return result, errors.New("plugin host is closed")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if !refresh && cached != nil && !item.retired.Load() {
		return cloneDiscovery(*cached), nil
	}
	err := host.withProcess(ctx, item, true, false, 0, func(ctx context.Context, proc *process) error {
		if err := discoverTools(ctx, proc, &result); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		cached := cloneDiscovery(result)
		item.mu.Lock()
		item.discovery = &cached
		item.mu.Unlock()
		return nil
	})
	return result, err
}

func cloneDiscovery(result protocol.PluginDiscoverResponse) protocol.PluginDiscoverResponse {
	result.Tools = slices.Clone(result.Tools)
	for i := range result.Tools {
		result.Tools[i].InputSchema = bytes.Clone(result.Tools[i].InputSchema)
	}
	return result
}

func discoverTools(ctx context.Context, proc *process, result *protocol.PluginDiscoverResponse) error {
	cursor := ""
	for page := 0; page < 8; page++ {
		var reply struct {
			Tools      []protocol.MCPTool `json:"tools"`
			NextCursor string             `json:"nextCursor"`
		}
		var params any
		if cursor != "" {
			params = map[string]string{"cursor": cursor}
		}
		if err := proc.call(ctx, "tools/list", params, &reply); err != nil {
			return err
		}
		for _, tool := range reply.Tools {
			if len(result.Tools) == maxTools {
				result.Truncated = true
				return nil
			}
			tool.Description = logclean.Limit(strings.Join(strings.Fields(tool.Description), " "), 180)
			schema, err := compactSchema(tool.InputSchema)
			if err != nil {
				return fmt.Errorf("tool %q input schema: %w", tool.Name, err)
			}
			tool.InputSchema = schema
			result.Tools = append(result.Tools, tool)
		}
		if reply.NextCursor == "" {
			return nil
		}
		cursor = reply.NextCursor
	}
	result.Truncated = true
	return nil
}

type CallResult struct {
	Output          protocol.PluginOutput
	Summary         string
	ErrorHighlights []string
	ArtifactID      string
	RawBytes        uint64
	ReturnedBytes   uint64
	SavedBytes      uint64
}

type toolReply struct {
	Content    []json.RawMessage `json:"content"`
	Structured json.RawMessage   `json:"structuredContent"`
	IsError    bool              `json:"isError"`
}

func (host *Host) Call(ctx context.Context, request protocol.PluginCallRequest, artifactID string, guiRequired bool) (CallResult, error) {
	if !logclean.ValidArtifactID(artifactID) || strings.TrimSpace(request.Tool) == "" {
		return CallResult{}, errors.New("valid artifact ID and tool name are required")
	}
	if request.TimeoutSec < 0 || request.TimeoutSec > 86400 {
		return CallResult{}, errors.New("timeout_sec must be between 0 and 86400")
	}
	args := bytes.TrimSpace(request.Arguments)
	if len(args) == 0 {
		args = []byte("{}")
	}
	if args[0] != '{' || !json.Valid(args) {
		return CallResult{}, errors.New("tool arguments must be a JSON object")
	}
	var reply toolReply
	item := host.lookup(request.Plugin)
	if item == nil {
		return CallResult{}, fmt.Errorf("plugin %q is not enabled", request.Plugin)
	}
	err := host.withProcess(ctx, item, false, guiRequired, request.TimeoutSec, func(ctx context.Context, proc *process) error {
		return proc.call(ctx, "tools/call", struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}{request.Tool, args}, &reply)
	})
	if err != nil {
		return CallResult{}, err
	}
	return host.guard(request, artifactID, reply)
}

func (host *Host) guard(request protocol.PluginCallRequest, id string, reply toolReply) (CallResult, error) {
	result := CallResult{Output: protocol.PluginOutput{Plugin: request.Plugin, Tool: request.Tool, IsError: reply.IsError}}
	var text, notices []string
	var imagesReturned int
	var imageCount int
	for i, raw := range reply.Content {
		var block protocol.MCPContent
		if err := json.Unmarshal(raw, &block); err != nil {
			return result, err
		}
		switch block.Type {
		case "text":
			text = append(text, block.Text)
		case "image":
			imageCount++
			if imageCount > 64 {
				return result, errors.New("plugin returned more than 64 image blocks")
			}
			if len(block.MIMEType) > 128 {
				return result, errors.New("plugin returned an invalid image media type")
			}
			mediaType, _, err := mime.ParseMediaType(block.MIMEType)
			if err != nil || !strings.HasPrefix(mediaType, "image/") {
				return result, errors.New("plugin returned an invalid image media type")
			}
			data, err := base64.StdEncoding.DecodeString(block.Data)
			if err != nil || len(data) == 0 {
				return result, errors.New("plugin returned invalid base64 image data")
			}
			result.RawBytes += uint64(len(data))
			remaining := host.maxImage - imagesReturned
			imageID := fmt.Sprintf("%s-image-%d", id, i+1)
			var image logclean.ImageResult
			if remaining == 0 || len(result.Output.Images) >= 8 {
				image, err = host.artifacts.SpillImage(data, mediaType, imageID)
			} else {
				image, err = host.artifacts.GuardImage(data, mediaType, imageID, remaining)
			}
			if err != nil {
				return result, err
			}
			if image.ArtifactID != "" {
				result.Output.ImageArtifacts = append(result.Output.ImageArtifacts, image.ArtifactID)
				notices = append(notices, image.Notice)
			} else {
				imagesReturned += len(data)
				block.Data = base64.StdEncoding.EncodeToString(data)
				block.MIMEType = mediaType
				result.Output.Images = append(result.Output.Images, block)
			}
		default:
			// Resources, audio and extensions share the text budget.
			text = append(text, string(raw))
		}
	}
	if len(reply.Structured) > 0 && string(reply.Structured) != "null" {
		text = append(text, string(reply.Structured))
	}

	raw := []byte(strings.Join(text, "\n"))
	result.RawBytes += uint64(len(raw))
	notice := logclean.Limit(strings.Join(notices, "\n"), host.maxText)
	budget := host.maxText - len(notice)
	if notice != "" && budget > 0 {
		budget--
	}
	var clean logclean.CleanResult
	if budget > 0 {
		clean = logclean.CleanAndSummarize(request.Tool, raw, budget)
	}
	result.Summary, result.ErrorHighlights = clean.Summary, clean.ErrorHighlights
	if clean.Truncated || len(raw) > budget || uint64(len(raw)) > clean.ReturnedBytes {
		if err := host.artifacts.SaveText(id, raw); err != nil {
			return result, err
		}
		result.ArtifactID = id
	}
	if notice != "" {
		if result.Summary != "" {
			result.Summary += "\n"
		}
		result.Summary += notice
	}
	result.ReturnedBytes = uint64(imagesReturned + len(result.Summary) + int(clean.ReturnedBytes) - len(clean.Summary))
	result.SavedBytes = result.RawBytes - min(result.RawBytes, result.ReturnedBytes)
	return result, nil
}

func (host *Host) withProcess(ctx context.Context, item *instance, discovery, gui bool, timeoutSec int, use func(context.Context, *process) error) error {
	name := item.cfg.Name
	seconds := cmp.Or(timeoutSec, item.cfg.TimeoutSec)
	if seconds <= 0 {
		seconds = 120
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(min(seconds, 86400))*time.Second)
	defer cancel()
	checkState := func() error {
		if host.closed.Load() {
			return errors.New("plugin host is closed")
		}
		if item.retired.Load() {
			return fmt.Errorf("plugin %q configuration changed", name)
		}
		if !discovery && host.paused.Load() {
			return errors.New("worker is paused")
		}
		return ctx.Err()
	}
	if err := checkState(); err != nil {
		return err
	}
	select {
	case item.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	item.mu.Lock()
	host.cancelIdleLocked(item)
	generation := item.idleGen
	item.mu.Unlock()
	defer func() {
		item.mu.Lock()
		defer item.mu.Unlock()
		<-item.gate
		if proc := item.proc; proc != nil && item.idleGen == generation && !host.closed.Load() && !item.retired.Load() {
			select {
			case <-proc.stopped:
			default:
				host.scheduleIdleLocked(item, proc)
			}
		}
	}()
	if err := checkState(); err != nil {
		return err
	}
	if !discovery && (gui || item.cfg.GUIExclusive || protocol.RequiresGUI(item.cfg.Capabilities)) {
		if host.enterGUI == nil {
			return errors.New("GUI plugin requires an interactive desktop")
		}
		release, err := host.enterGUI(ctx)
		if err != nil {
			return err
		}
		defer release()
	}
	item.mu.Lock()
	if err := checkState(); err != nil {
		item.mu.Unlock()
		return err
	}
	// Discovery can acquire a process after a concurrent pause has stopped the old one.
	generation = item.idleGen
	proc := item.proc
	if proc != nil {
		select {
		case <-proc.stopped:
			<-proc.done
			<-proc.readDone
			proc = nil
		case <-proc.done:
			proc.stop()
			<-proc.readDone
			proc = nil
		default:
		}
	}
	fresh := proc == nil
	var err error
	if fresh {
		proc, err = launch(item.cfg)
		item.proc = proc
	}
	item.mu.Unlock()
	if err != nil {
		return err
	}
	if fresh {
		err = proc.initialize(ctx)
		if err != nil {
			err = fmt.Errorf("initialize plugin %q: %w", name, err)
		}
	}
	if err == nil {
		err = use(ctx, proc)
	}
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
		err = errors.Join(err, ctxErr)
	}
	if err != nil {
		var rpcErr *rpcCallError
		if !fresh && ctx.Err() == nil && (discovery || !host.paused.Load()) && errors.As(err, &rpcErr) {
			// readDone publishes readErr and also signals a clean EOF.
			select {
			case <-proc.readDone:
			case <-proc.done:
			case <-proc.stopped:
			default:
				return proc.diagnostic(err, false)
			}
		}
		proc.stop()
		<-proc.done
		<-proc.readDone
		if proc.readErr != nil && !errors.Is(err, proc.readErr) {
			err = errors.Join(err, fmt.Errorf("read plugin MCP stream: %w", proc.readErr))
		}
	}
	if !discovery && host.paused.Load() {
		err = errors.Join(err, errors.New("worker is paused"))
	}
	return proc.diagnostic(err, fresh)
}

func compactSchema(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.RawMessage(`{"type":"object"}`), nil
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return nil, errors.New("expected an object")
	}
	delete(object, "description")
	stripSchemaAnnotations(object, false)
	result, err := json.Marshal(object)
	if len(result) > maxSchema {
		stripSchemaAnnotations(object, true)
		result, err = json.Marshal(object)
	}
	if len(result) > maxSchema {
		return nil, errors.New("schema exceeds 32 KiB")
	}
	return result, err
}

func stripSchemaAnnotations(schema any, stripDescriptions bool) {
	switch value := schema.(type) {
	case map[string]any:
		for key, child := range value {
			switch key {
			case "title", "examples", "$comment":
				delete(value, key)
			case "description":
				description, _ := child.(string)
				description = logclean.Limit(strings.Join(strings.Fields(description), " "), 120)
				if stripDescriptions || description == "" {
					delete(value, key)
				} else {
					value[key] = description
				}
			case "properties", "$defs", "definitions", "patternProperties", "dependentSchemas", "dependencies":
				if fields, ok := child.(map[string]any); ok {
					for _, subschema := range fields {
						stripSchemaAnnotations(subschema, stripDescriptions)
					}
				}
			case "items", "prefixItems", "additionalItems", "unevaluatedItems",
				"additionalProperties", "unevaluatedProperties", "propertyNames",
				"allOf", "anyOf", "oneOf", "not", "if", "then", "else", "contains", "contentSchema":
				stripSchemaAnnotations(child, stripDescriptions)
			}
		}
	case []any:
		for _, child := range value {
			stripSchemaAnnotations(child, stripDescriptions)
		}
	}
}

type process struct {
	in       *os.File
	out      *os.File
	kill     func()
	frames   chan protocol.RPCMessage
	stopped  chan struct{}
	done     chan struct{}
	readDone chan struct{}
	once     sync.Once
	nextID   int
	stderr   *tailBuffer
	notices  *tailBuffer
	readErr  error
	self     bool
}

func launch(cfg config.PluginConfig) (*process, error) {
	command := cfg.Command
	self := command == "@self"
	if self {
		var err error
		command, err = os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve executable for plugin %q: %w", cfg.Name, err)
		}
	}
	cmd, err := procutil.Command(command, cfg.Args...)
	if err != nil {
		return nil, fmt.Errorf("start plugin %q: %w", cfg.Name, err)
	}
	stdin, in, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	out, stdout, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		_ = in.Close()
		return nil, err
	}
	defer stdin.Close()
	defer stdout.Close()
	proc := &process{
		in: in, out: out, frames: make(chan protocol.RPCMessage, 4),
		stopped: make(chan struct{}), done: make(chan struct{}), readDone: make(chan struct{}),
		stderr: &tailBuffer{data: make([]byte, 4096)}, notices: &tailBuffer{data: make([]byte, 1024)},
		self: self,
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, proc.stderr
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = cmd.Environ()
	for key, value := range cfg.Env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	child, err := procutil.Start(cmd)
	if err != nil {
		_ = in.Close()
		_ = out.Close()
		return nil, proc.diagnostic(fmt.Errorf("start plugin %q: %w", cfg.Name, err), false)
	}
	proc.kill = child.Kill
	go proc.read()
	go func() {
		_ = child.Wait()
		_ = in.Close()
		close(proc.done)
	}()
	return proc, nil
}

func (proc *process) stop() {
	proc.once.Do(func() {
		close(proc.stopped)
		if !proc.self {
			proc.kill()
		}
		_ = proc.in.Close()
		_ = proc.out.Close()
		if proc.self {
			// EOF lets built-in servers clean up child process groups and temp files.
			timer := time.NewTimer(3 * time.Second)
			defer timer.Stop()
			select {
			case <-proc.done:
				return
			case <-timer.C:
				proc.kill()
			}
		}
	})
}

func (proc *process) read() {
	defer close(proc.readDone)
	defer close(proc.frames)
	defer proc.out.Close()
	scanner := bufio.NewScanner(proc.out)
	scanner.Buffer(make([]byte, 64<<10), maxMessage)
	skipped := 0
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var frame protocol.RPCMessage
		if json.Unmarshal(line, &frame) != nil || frame.JSONRPC != "2.0" ||
			(frame.Method == "" && (len(frame.ID) == 0 || frame.Error == nil && len(frame.Result) == 0)) {
			_, _ = proc.notices.Write(line)
			_, _ = proc.notices.Write([]byte{'\n'})
			skipped++
			if skipped >= 512 {
				proc.readErr = errors.New("too many consecutive non-JSON-RPC stdout lines")
				proc.kill()
				return
			}
			continue
		}
		skipped = 0
		if frame.Method != "" && len(frame.ID) == 0 {
			// Discard unsolicited notifications so idle pipes cannot fill and deadlock.
			continue
		}
		select {
		case proc.frames <- frame:
		case <-proc.stopped:
			return
		}
	}
	if err := scanner.Err(); !errors.Is(err, os.ErrClosed) {
		proc.readErr = err
	}
}

func (proc *process) initialize(ctx context.Context) error {
	var result struct {
		Version string `json:"protocolVersion"`
	}
	params := map[string]any{
		"protocolVersion": protocol.MCPVersion, "capabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "banyan-worker", "version": "1.0"},
	}
	if err := proc.call(ctx, "initialize", params, &result); err != nil {
		return err
	}
	if _, err := time.Parse(time.DateOnly, result.Version); err != nil {
		return fmt.Errorf("invalid MCP protocol date %q", logclean.Limit(result.Version, 32))
	}
	return proc.write(ctx, protocol.RPCMessage{JSONRPC: "2.0", Method: "notifications/initialized"})
}

type rpcCallError struct {
	method  string
	code    int
	message string
}

func (err *rpcCallError) Error() string {
	return fmt.Sprintf("plugin %s failed (%d): %s", err.method, err.code, err.message)
}

func (proc *process) call(ctx context.Context, method string, params, result any) error {
	proc.nextID++
	id := json.RawMessage(fmt.Sprintf("%d", proc.nextID))
	message := protocol.RPCMessage{JSONRPC: "2.0", ID: id, Method: method}
	if params != nil {
		raw, err := json.Marshal(params)
		if err != nil {
			return err
		}
		message.Params = raw
	}
	if err := proc.write(ctx, message); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case reply, ok := <-proc.frames:
			if !ok {
				if proc.readErr != nil {
					return fmt.Errorf("read plugin MCP stream: %w", proc.readErr)
				}
				return errors.New("plugin MCP stream closed")
			}
			if reply.Method != "" && len(reply.ID) != 0 {
				response := protocol.RPCMessage{JSONRPC: "2.0", ID: reply.ID, Result: json.RawMessage("{}")}
				if reply.Method != "ping" {
					response.Result = nil
					response.Error = &protocol.RPCError{Code: -32601, Message: "Method not found"}
				}
				if err := proc.write(ctx, response); err != nil {
					return err
				}
			} else if reply.Method == "" && bytes.Equal(reply.ID, id) {
				if reply.Error != nil {
					return &rpcCallError{method: method, code: reply.Error.Code, message: logclean.Limit(reply.Error.Message, 1000)}
				}
				return json.Unmarshal(reply.Result, result)
			}
		}
	}
}

func (proc *process) diagnostic(err error, includeNotices bool) error {
	if err == nil {
		return nil
	}
	if stderr := proc.stderr.tail(600); stderr != "" {
		err = fmt.Errorf("%w (plugin stderr: %s)", err, stderr)
	}
	if includeNotices {
		if stdout := proc.notices.tail(240); stdout != "" {
			err = fmt.Errorf("%w (plugin stdout notices: %s)", err, stdout)
		}
	}
	return err
}

// tailBuffer keeps the latest output without ever blocking a pipe on capacity.
type tailBuffer struct {
	mu   sync.Mutex
	data []byte
	next int
	size int
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if n >= len(b.data) {
		copy(b.data, p[n-len(b.data):])
		b.next, b.size = 0, len(b.data)
		return n, nil
	}
	copied := copy(b.data[b.next:], p)
	copy(b.data, p[copied:])
	b.next = (b.next + n) % len(b.data)
	b.size = min(len(b.data), b.size+n)
	return n, nil
}

func (b *tailBuffer) tail(limit int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	start := (b.next + len(b.data) - b.size) % len(b.data)
	first := min(b.size, len(b.data)-start)
	raw := append(bytes.Clone(b.data[start:start+first]), b.data[:b.size-first]...)
	cleaned := strings.Join(strings.Fields(strings.ToValidUTF8(string(raw), "")), " ")
	if len(cleaned) > limit {
		cleaned = strings.ToValidUTF8(cleaned[len(cleaned)-limit:], "")
	}
	return cleaned
}

func (proc *process) write(ctx context.Context, frame protocol.RPCMessage) error {
	raw, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	written := make(chan error, 1)
	go func() {
		_, err := proc.in.Write(append(raw, '\n'))
		written <- err
	}()
	select {
	case <-ctx.Done():
		proc.stop()
		return ctx.Err()
	case <-proc.stopped:
		return errors.New("plugin process stopped")
	case err := <-written:
		return err
	}
}
