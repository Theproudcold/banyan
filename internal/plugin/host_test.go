package plugin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
)

func newFixture(t *testing.T, edit func(*config.PluginConfig), lease GUILease) (*Host, string) {
	t.Helper()
	cfg := config.Defaults()
	cfg.DataDir = t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	item := config.PluginConfig{
		Name: "mock", Enabled: true, Command: exe, Args: []string{"-test.run=^TestHelperMCPPlugin$"}, TimeoutSec: 3,
		Env: map[string]string{"BANYAN_PLUGIN_HELPER": "1", "BANYAN_PLUGIN_DIR": cfg.DataDir},
	}
	if edit != nil {
		edit(&item)
	}
	disabled := item
	disabled.Name, disabled.Enabled = "disabled", false
	cfg.Plugins = []config.PluginConfig{item, disabled}
	store, err := logclean.NewArtifactStore(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	host := New(cfg, store, lease)
	t.Cleanup(host.Close)
	return host, cfg.DataDir
}

func TestLazyDiscoveryAndDisabledIsolation(t *testing.T) {
	host, dir := newFixture(t, nil, nil)
	if _, err := host.Discover(t.Context(), "disabled"); err == nil {
		t.Fatal("disabled plugin was discovered")
	}
	if _, err := host.Call(t.Context(), protocol.PluginCallRequest{Plugin: "disabled", Tool: "echo"}, "disabled-job", false); err == nil {
		t.Fatal("disabled plugin could be called")
	}
	marker := filepath.Join(dir, "started")
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a plugin spawned before use: %v", err)
	}
	discovery, err := host.Discover(t.Context(), "mock")
	if err != nil || len(discovery.Tools) != 1 || discovery.Tools[0].Name != "echo" {
		t.Fatalf("discovery: %+v %v", discovery, err)
	}
	tool := discovery.Tools[0]
	if len(tool.Description) > 180 {
		t.Fatalf("tool description exceeds 180 bytes: %q", tool.Description)
	}
	var schema map[string]any
	if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	properties, _ := schema["properties"].(map[string]any)
	field, _ := properties["description"].(map[string]any)
	description, _ := field["description"].(string)
	wantDescription := logclean.Limit("Parameter "+strings.Repeat("界", 45), 120)
	if field["type"] != "string" || description != wantDescription || len(description) > 120 {
		t.Fatalf("expected a compact description for the description property: %s", tool.InputSchema)
	}
	for _, key := range []string{"title", "examples", "$comment", "description"} {
		if _, ok := schema[key]; ok {
			t.Errorf("root schema retained %q: %s", key, tool.InputSchema)
		}
		if _, ok := field[key]; ok && key != "description" {
			t.Errorf("property schema retained %q: %s", key, tool.InputSchema)
		}
	}
	for _, fragment := range []string{
		`"blank":{"type":"number"}`,
		`"numeric":{"type":"boolean"}`,
		`"$defs":{"title":{"description":"definition help"}}`,
		`"definitions":{"examples":{"description":"legacy help"}}`,
		`"items":{"description":"item help"}`,
		`"allOf":[{"description":"required help"}]`,
		`"anyOf":[{"description":"alternative help"}]`,
		`"oneOf":[{"description":"choice help"}]`,
	} {
		if !bytes.Contains(tool.InputSchema, []byte(fragment)) {
			t.Errorf("schema missing %s: %s", fragment, tool.InputSchema)
		}
	}
	reply, err := host.Call(t.Context(), protocol.PluginCallRequest{
		Plugin: "mock", Tool: "echo", Arguments: json.RawMessage(`{"message":"hello fixture"}`),
	}, "echo", false)
	if err != nil || reply.Summary != "hello fixture" || reply.RawBytes != uint64(len(reply.Summary)) || reply.ArtifactID != "" {
		t.Fatalf("echo result %+v (%v)", reply, err)
	}
	if raw, err := os.ReadFile(marker); err != nil || bytes.Count(raw, []byte("\n")) != 1 {
		t.Fatalf("expected one reused plugin process, got %q (%v)", raw, err)
	}
}

func TestCompactSchemaSizeFallback(t *testing.T) {
	const compact = `{"properties":{"description":{"type":"string"}},"type":"object","x-padding":"%s"}`
	const annotated = `{"properties":{"description":{"type":"string","description":"parameter help"}},"type":"object","x-padding":"%s"}`
	padding := strings.Repeat("x", (32<<10)-len(fmt.Sprintf(compact, "")))
	result, err := compactSchema(json.RawMessage(fmt.Sprintf(annotated, padding)))
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf(compact, padding); string(result) != want {
		t.Fatalf("fallback returned %d bytes, expected %d bytes without description annotations", len(result), len(want))
	}
	if _, err := compactSchema(json.RawMessage(fmt.Sprintf(annotated, padding+"x"))); err == nil ||
		err.Error() != "schema exceeds 32 KiB" {
		t.Fatalf("oversized schema after fallback: %v", err)
	}
}

func TestRPCErrorKeepsRunningPlugin(t *testing.T) {
	host, dir := newFixture(t, nil, nil)
	if _, err := host.Discover(t.Context(), "mock"); err != nil {
		t.Fatal(err)
	}
	_, err := host.Call(t.Context(), protocol.PluginCallRequest{Plugin: "mock", Tool: "invalid"}, "invalid", false)
	var rpcErr *rpcCallError
	if !errors.As(err, &rpcErr) || err.Error() != "plugin tools/call failed (-32602): invalid arguments" {
		t.Fatalf("expected typed invalid-arguments error, got %v", err)
	}
	reply, err := host.Call(t.Context(), protocol.PluginCallRequest{
		Plugin: "mock", Tool: "echo", Arguments: json.RawMessage(`{"message":"after error"}`),
	}, "echo", false)
	if err != nil || reply.Summary != "after error" {
		t.Fatalf("echo after RPC error: %+v (%v)", reply, err)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "started")); err != nil || bytes.Count(raw, []byte("\n")) != 1 {
		t.Fatalf("expected one reused plugin process, got %q (%v)", raw, err)
	}
}

func TestPluginCallTimeoutOverride(t *testing.T) {
	host, dir := newFixture(t, func(cfg *config.PluginConfig) { cfg.TimeoutSec = 30 }, nil)
	request := protocol.PluginCallRequest{Plugin: "mock", Tool: "hang"}
	for _, invalid := range []int{-1, 86401} {
		request.TimeoutSec = invalid
		if _, err := host.Call(t.Context(), request, "hang", false); err == nil ||
			err.Error() != "timeout_sec must be between 0 and 86400" {
			t.Fatalf("timeout_sec=%d: expected validation error, got %v", invalid, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "started")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid timeout started a plugin: %v", err)
	}
	if _, err := host.Discover(t.Context(), "mock"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	request.TimeoutSec = 2
	if _, err := host.Call(ctx, request, "hang", false); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("expected the per-call deadline before the parent deadline, got %v (parent: %v)", err, ctx.Err())
	}
	if _, err := os.Stat(filepath.Join(dir, "hang-active")); err != nil {
		t.Fatalf("helper did not start the timed call: %v", err)
	}
}

func TestDiscoveryCacheSurvivesIdleReclamation(t *testing.T) {
	host, dir := newFixture(t, nil, nil)
	item := host.plugins["mock"]
	item.idleTimeoutOverride = 250 * time.Millisecond
	discovery, err := host.Discover(t.Context(), "mock")
	if err != nil || len(discovery.Tools) != 1 {
		t.Fatalf("discover: %+v (%v)", discovery, err)
	}
	item.mu.Lock()
	proc := item.proc
	item.mu.Unlock()
	if proc == nil {
		t.Fatal("discovery did not leave a running plugin")
	}
	schema := string(discovery.Tools[0].InputSchema)
	discovery.Tools[0].Name = "caller mutation"
	discovery.Tools[0].InputSchema[0] = '!'

	select {
	case <-proc.done:
	case <-time.After(5 * time.Second):
		t.Fatal("idle plugin process did not stop")
	}
	starts := func(want int) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, "started"))
		if err != nil || bytes.Count(raw, []byte("\n")) != want {
			t.Fatalf("expected %d process starts, got %q (%v)", want, raw, err)
		}
	}
	cached, err := host.Discover(t.Context(), "mock")
	if err != nil || len(cached.Tools) != 1 || cached.Tools[0].Name != "echo" || string(cached.Tools[0].InputSchema) != schema {
		t.Fatalf("cached discovery: %+v (%v)", cached, err)
	}
	cached.Tools[0].InputSchema[0] = '!'
	again, err := host.Discover(t.Context(), "mock")
	if err != nil || len(again.Tools) != 1 || string(again.Tools[0].InputSchema) != schema {
		t.Fatalf("cached response aliases a previous result: %+v (%v)", again, err)
	}
	starts(1)

	call, err := host.Call(t.Context(), protocol.PluginCallRequest{
		Plugin: "mock", Tool: "echo", Arguments: json.RawMessage(`{"message":"after eviction"}`),
	}, "idle-relaunch", false)
	if err != nil || call.Summary != "after eviction" {
		t.Fatalf("call after eviction: %+v (%v)", call, err)
	}
	starts(2)

	if err := os.WriteFile(filepath.Join(dir, "tool-name"), []byte("updated"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, refresh := range []bool{true, false} {
		reply, err := host.DiscoverWithRefresh(t.Context(), "mock", refresh)
		if err != nil || len(reply.Tools) != 1 || reply.Tools[0].Name != "updated" {
			t.Fatalf("discovery with refresh=%t: %+v (%v)", refresh, reply, err)
		}
	}
	host.Close()
	if _, err := host.Discover(t.Context(), "mock"); err == nil {
		t.Fatal("closed host returned cached tools")
	}
}

func TestPluginBudgetsAndArtifactSpill(t *testing.T) {
	host, dir := newFixture(t, nil, nil)
	big, err := host.Call(t.Context(), protocol.PluginCallRequest{Plugin: "mock", Tool: "big"}, "verbose", false)
	if err != nil || len(big.Summary) > 4096 || big.ArtifactID != "verbose" ||
		big.RawBytes <= 4096 || big.RawBytes != big.ReturnedBytes+big.SavedBytes ||
		strings.Contains(big.Summary, "\x1b") || !strings.Contains(big.Summary, "TAIL") {
		t.Fatalf("large text guard: summary %d bytes, %d raw, %d returned, artifact %q (%v)", len(big.Summary), big.RawBytes, big.ReturnedBytes, big.ArtifactID, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "artifacts", "verbose.log"))
	if err != nil || uint64(len(raw)) != big.RawBytes || !bytes.Contains(raw, []byte("\x1b[31m")) {
		t.Fatalf("full raw log missing or changed (%v)", err)
	}
	image, err := host.Call(t.Context(), protocol.PluginCallRequest{Plugin: "mock", Tool: "image"}, "capture", false)
	if err != nil || len(image.Output.Images) != 1 || len(image.Output.ImageArtifacts) != 1 ||
		image.Output.ImageArtifacts[0] != "capture-image-2" || !strings.Contains(image.Summary, "capture-image-2.png") ||
		image.SavedBytes < 150000 || image.Output.Images[0].Data != "aW1n" {
		t.Fatalf("image guard result: %+v (%v)", image, err)
	}
	raw, err = os.ReadFile(filepath.Join(dir, "artifacts", "capture-image-2.png"))
	if err != nil || len(raw) != logclean.DefaultMaxImageBytes+350 || raw[0] != 0x7c {
		t.Fatalf("raw image not persisted: %d bytes (%v)", len(raw), err)
	}
}

func TestTimeoutCrashAndCancelRecover(t *testing.T) {
	host, dir := newFixture(t, func(cfg *config.PluginConfig) { cfg.TimeoutSec = 3 }, nil)
	call := func(ctx context.Context, name string) error {
		_, err := host.Call(ctx, protocol.PluginCallRequest{Plugin: "mock", Tool: name}, name, false)
		return err
	}
	if err := call(t.Context(), "hang"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected tool timeout, got %v", err)
	}
	if err := call(t.Context(), "crash"); err == nil {
		t.Fatal("unexpected process exit was ignored")
	}
	if err := call(t.Context(), "echo"); err != nil {
		t.Fatalf("could not restart after exit: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- call(ctx, "wait") }()
	waitForFile(t, filepath.Join(dir, "wait-active"))
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancelled call, got %v", err)
	}
	if err := call(t.Context(), "echo"); err != nil {
		t.Fatalf("could not restart after cancel: %v", err)
	}
}

func TestPauseKillsActivePluginAndGUIGateRejectsLockedDesktop(t *testing.T) {
	var allowed atomic.Bool
	var guiLeases atomic.Int32
	host, dir := newFixture(t, func(cfg *config.PluginConfig) { cfg.GUIExclusive = true }, func(context.Context) (func(), error) {
		if !allowed.Load() {
			return nil, errors.New("interactive desktop locked")
		}
		guiLeases.Add(1)
		return func() { guiLeases.Add(-1) }, nil
	})
	call := func(name string) error {
		_, err := host.Call(t.Context(), protocol.PluginCallRequest{Plugin: "mock", Tool: name}, name, false)
		return err
	}
	if err := call("echo"); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("locked desktop accepted call: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "started")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("GUI rejection launched process: %v", err)
	}
	allowed.Store(true)
	done := make(chan error, 1)
	go func() { done <- call("wait") }()
	waitForFile(t, filepath.Join(dir, "wait-active"))
	if guiLeases.Load() != 1 {
		t.Fatal("active GUI call did not own a lease")
	}
	host.SetPaused(true)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "paused") || guiLeases.Load() != 0 {
		t.Fatalf("paused active call did not release: %v", err)
	}
	if err := call("echo"); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("paused host accepted tool call: %v", err)
	}
	if _, err := host.Discover(t.Context(), "mock"); err != nil {
		t.Fatalf("metadata discovery should remain available: %v", err)
	}
	host.SetPaused(false)
	if err := call("echo"); err != nil {
		t.Fatalf("resumed plugin could not run: %v", err)
	}
}

func TestWindowsBatchPluginLauncher(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows batch launcher")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "with space.cmd")
	host, _ := newFixture(t, func(cfg *config.PluginConfig) {
		body := fmt.Sprintf("@\"%s\" -test.run=^TestHelperMCPPlugin$\r\n", cfg.Command)
		if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg.Command, cfg.Args = script, nil
	}, nil)
	if _, err := host.Discover(t.Context(), "mock"); err != nil {
		t.Fatalf("batch plug-in launcher: %v", err)
	}
}

func TestDifferentGUIPluginsShareOneLease(t *testing.T) {
	lease := make(chan struct{}, 1)
	attempts := make(chan struct{}, 2)
	host, dir := newFixture(t, func(cfg *config.PluginConfig) { cfg.GUIExclusive = true }, func(ctx context.Context) (func(), error) {
		attempts <- struct{}{}
		select {
		case lease <- struct{}{}:
			return func() { <-lease }, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	second := host.plugins["mock"].cfg
	second.Name = "second"
	host.plugins[second.Name] = &instance{cfg: second, gate: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	firstResult := make(chan error, 1)
	go func() {
		_, err := host.Call(ctx, protocol.PluginCallRequest{Plugin: "mock", Tool: "wait"}, "first", false)
		firstResult <- err
	}()
	waitForFile(t, filepath.Join(dir, "wait-active"))
	<-attempts
	secondResult := make(chan error, 1)
	go func() {
		_, err := host.Call(t.Context(), protocol.PluginCallRequest{Plugin: "second", Tool: "echo"}, "second", false)
		secondResult <- err
	}()
	select {
	case <-attempts:
	case <-time.After(time.Second):
		t.Fatal("second plugin did not try to acquire the GUI lease")
	}
	select {
	case err := <-secondResult:
		t.Fatalf("second GUI operation ran while the first was active: %v", err)
	default:
	}
	cancel()
	if err := <-firstResult; !errors.Is(err, context.Canceled) {
		t.Fatalf("first operation cancel: %v", err)
	}
	if err := <-secondResult; err != nil {
		t.Fatalf("second operation after lease release: %v", err)
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("helper did not create %s", filepath.Base(path))
}

func TestHelperMCPPlugin(t *testing.T) {
	if os.Getenv("BANYAN_PLUGIN_HELPER") != "1" {
		return
	}
	dir := os.Getenv("BANYAN_PLUGIN_DIR")
	marker, err := os.OpenFile(filepath.Join(dir, "started"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(2)
	}
	_, _ = fmt.Fprintln(marker, os.Getpid())
	_ = marker.Close()
	mode := os.Getenv("AUDIT_PLUGIN_MODE")
	switch mode {
	case "banner", "bad-init", "bad-date":
		fmt.Fprint(os.Stdout, " \t\r\ninstall notice from launcher\n{\"message\":\"starting\"}\n\n")
	case "noise-limit":
		fmt.Fprint(os.Stdout, strings.Repeat("unrecognized launcher output\n", 512))
	}
	encoder := json.NewEncoder(os.Stdout)
	scanner := bufio.NewScanner(os.Stdin)
	initialized := false
	for scanner.Scan() {
		var frame protocol.RPCMessage
		if json.Unmarshal(scanner.Bytes(), &frame) != nil || frame.JSONRPC != "2.0" {
			os.Exit(3)
		}
		var result any
		switch frame.Method {
		case "initialize":
			if !bytes.Contains(frame.Params, []byte(protocol.MCPVersion)) {
				os.Exit(4)
			}
			version := "2025-06-18"
			switch mode {
			case "banner":
				version = "2028-03-19"
			case "bad-date":
				version = "2028-02-31"
			case "bad-init":
				fmt.Fprint(os.Stderr, "obsolete stderr prefix ", strings.Repeat("x", 128<<10), "\nuvx could not install plugin\n")
				os.Exit(5)
			}
			result = map[string]any{"protocolVersion": version, "capabilities": map[string]any{"tools": struct{}{}}}
		case "notifications/initialized":
			initialized = true
			continue
		case "tools/list":
			if !initialized {
				os.Exit(6)
			}
			name := "echo"
			if override, err := os.ReadFile(filepath.Join(dir, "tool-name")); err == nil {
				name = string(override)
			}
			result = map[string]any{"tools": []protocol.MCPTool{{
				Name: name, Description: strings.Repeat("echo description ", 30),
				InputSchema: json.RawMessage(fmt.Sprintf(`{
					"type":"object","description":"root help","title":"root title","examples":[{}],"$comment":"root comment",
					"properties":{
						"description":{"type":"string","description":%q,"title":"field title","examples":["value"],"$comment":"field comment"},
						"blank":{"type":"number","description":" \t "},
						"numeric":{"type":"boolean","description":42}
					},
					"$defs":{"title":{"description":" definition  help "}},
					"definitions":{"examples":{"description":"legacy help"}},
					"items":{"description":"item help"},
					"allOf":[{"description":"required help"}],
					"anyOf":[{"description":"alternative help"}],
					"oneOf":[{"description":"choice help"}]
				}`, " \tParameter\n  "+strings.Repeat("界", 45)+"  ")),
			}}}
		case "tools/call":
			var params struct {
				Name string `json:"name"`
				Args struct {
					Message string `json:"message"`
				} `json:"arguments"`
			}
			if !initialized || json.Unmarshal(frame.Params, &params) != nil {
				os.Exit(7)
			}
			content := []protocol.MCPContent{}
			switch params.Name {
			case "echo":
				content = append(content, protocol.MCPContent{Type: "text", Text: params.Args.Message})
			case "invalid":
				if err := encoder.Encode(protocol.RPCMessage{
					JSONRPC: "2.0", ID: frame.ID, Error: &protocol.RPCError{Code: -32602, Message: "invalid arguments"},
				}); err != nil {
					os.Exit(9)
				}
				continue
			case "big":
				content = append(content, protocol.MCPContent{Type: "text", Text: "\x1b[31mHEAD\x1b[0m " + strings.Repeat("large data ", 1000) + "TAIL"})
			case "image":
				content = append(content,
					protocol.MCPContent{Type: "image", MIMEType: "image/png", Data: "aW1n"},
					protocol.MCPContent{Type: "image", MIMEType: "image/png", Data: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x7c}, logclean.DefaultMaxImageBytes+350))})
			case "crash":
				fmt.Fprintln(os.Stderr, "child exited while running tool")
				os.Exit(7)
			case "hang", "wait":
				_ = os.WriteFile(filepath.Join(dir, params.Name+"-active"), nil, 0o600)
				time.Sleep(30 * time.Second)
			}
			result = map[string]any{"content": content}
		default:
			os.Exit(8)
		}
		raw, err := json.Marshal(result)
		if err != nil || encoder.Encode(protocol.RPCMessage{JSONRPC: "2.0", ID: frame.ID, Result: raw}) != nil {
			os.Exit(9)
		}
	}
	os.Exit(0)
}

func TestPluginStartupNoiseAndDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want []string
	}{
		{"banner", nil},
		{"bad-init", []string{"initialize plugin", "uvx could not install plugin", "install notice from launcher"}},
		{"bad-date", []string{"invalid MCP protocol date", "2028-02-31"}},
		{"noise-limit", []string{"too many consecutive non-JSON-RPC"}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			host, _ := newFixture(t, func(cfg *config.PluginConfig) {
				cfg.Env["AUDIT_PLUGIN_MODE"] = tc.mode
			}, nil)
			discovery, err := host.Discover(t.Context(), "mock")
			if tc.want == nil {
				if err != nil || len(discovery.Tools) != 1 {
					t.Fatalf("noisy plugin with newer date failed: %+v, %v", discovery, err)
				}
				if _, err := host.Call(t.Context(), protocol.PluginCallRequest{Plugin: "mock", Tool: "crash"}, "crash", false); err == nil ||
					!strings.Contains(err.Error(), "child exited while running tool") {
					t.Fatalf("tool exit did not retain stderr: %v", err)
				}
				return
			}
			if err == nil || len(err.Error()) > 1100 || strings.Contains(err.Error(), "obsolete stderr prefix") {
				t.Fatalf("expected bounded startup diagnostic, got %v", err)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("missing %q in %v", want, err)
				}
			}
		})
	}
}

func TestPluginReadDiscardsUnsolicitedNotifications(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	proc := &process{
		out:      r,
		frames:   make(chan protocol.RPCMessage, 4),
		stopped:  make(chan struct{}),
		readDone: make(chan struct{}),
		kill:     func() {},
	}
	go proc.read()
	for i := range 20 {
		fmt.Fprintf(w, "{\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{\"n\":%d}}\n", i)
	}
	fmt.Fprintln(w, `{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`)
	_ = w.Close()
	select {
	case frame := <-proc.frames:
		if string(frame.ID) != "1" {
			t.Fatalf("unexpected frame: %+v", frame)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("unsolicited notifications filled channel and blocked response")
	}
	<-proc.readDone
}
