package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	"banyan/internal/worker"
)

func TestStdioProtocolAndFixedCatalog(t *testing.T) {
	server, err := New("http://127.0.0.1:7788", "fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	input := strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":0,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":"2025-11-25"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":4,"method":"unknown"}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"cluster_status","arguments":[]}}`,
		`{invalid json}`,
		`[]`,
	}, "\n"))
	var output bytes.Buffer
	if err := server.Serve(t.Context(), input, &output); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(&output)
	next := func() protocol.RPCMessage {
		t.Helper()
		var reply protocol.RPCMessage
		if err := decoder.Decode(&reply); err != nil || reply.JSONRPC != "2.0" {
			t.Fatalf("invalid reply %+v (%v)", reply, err)
		}
		return reply
	}
	expectError := func(code int) {
		t.Helper()
		reply := next()
		if reply.Error == nil || reply.Error.Code != code {
			t.Fatalf("expected RPC error %d, got %+v", code, reply)
		}
	}
	expectError(-32002)
	if init := next(); string(init.ID) != `"init"` || !bytes.Contains(init.Result, []byte("2025-11-25")) {
		t.Fatalf("bad negotiation: %+v", init)
	}
	reply := next()
	assertCatalog(t, reply.Result)
	if ping := next(); string(ping.Result) != "{}" {
		t.Fatalf("bad ping: %+v", ping)
	}
	expectError(-32601)
	expectError(-32602)
	expectError(-32700)
	expectError(-32600)
	if err := decoder.Decode(new(protocol.RPCMessage)); err != io.EOF {
		t.Fatalf("expected no notification response, got %v", err)
	}
}

func assertCatalog(t *testing.T, raw json.RawMessage) {
	t.Helper()
	want := []string{"cluster_status", "discover_plugins", "call_plugin_tool", "run_command", "run_pipeline", "run_remote_codex", "job_inspect"}
	var catalog struct {
		Tools []protocol.MCPTool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &catalog); err != nil || len(raw) >= 3600 || len(catalog.Tools) != len(want) {
		t.Fatalf("unexpected catalog (%d bytes) %s (%v)", len(raw), raw, err)
	}
	for i, tool := range catalog.Tools {
		if tool.Name != want[i] || !json.Valid(tool.InputSchema) {
			t.Fatalf("tool %d is %+v, expected %q", i, tool, want[i])
		}
	}
}

func TestGatewayEndToEnd(t *testing.T) {
	mesh, endpoint, cfg := fixtureMesh(t)
	gateway, err := New(endpoint.URL, cfg.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := connect(t, gateway)
	client.send(t, 1, "initialize", map[string]string{"protocolVersion": protocol.MCPVersion})
	if reply := client.receive(t, 1); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	client.send(t, 0, "notifications/initialized", nil)
	client.send(t, 2, "tools/list", nil)
	assertCatalog(t, client.receive(t, 2).Result)

	var status hub.Status
	parseText(t, client.call(t, 3, "cluster_status", nil), &status)
	if len(status.Nodes) != 1 || status.Nodes[0].NodeID != cfg.NodeID || len(status.Nodes[0].Plugins) != 2 {
		t.Fatalf("unexpected cluster status: %+v", status)
	}
	var discovery protocol.PluginDiscoverResponse
	parseText(t, client.call(t, 4, "discover_plugins", map[string]string{"plugin": "fixture", "target_node": cfg.NodeName}), &discovery)
	if discovery.NodeID != cfg.NodeID || len(discovery.Tools) != 1 || discovery.Tools[0].Name != "emit" {
		t.Fatalf("plugin discovery: %+v", discovery)
	}
	parseText(t, client.call(t, 5, "discover_plugins", map[string]string{"plugin": "gui-fixture"}), &discovery)
	if discovery.Plugin != "gui-fixture" {
		t.Fatal("protected GUI worker should still allow plugin inspection")
	}
	if call := client.call(t, 6, "call_plugin_tool", map[string]string{"plugin": "gui-fixture", "tool": "emit"}); !call.IsError || !strings.Contains(call.Content[0].Text, "protection") {
		t.Fatalf("GUI call bypassed scheduling: %+v", call)
	}

	var job protocol.JobResult
	result := client.call(t, 7, "call_plugin_tool", map[string]any{
		"plugin": "fixture", "tool": "emit", "target_node": cfg.NodeName,
		"arguments": map[string]string{"message": "searchable artifact marker"},
	})
	parseText(t, result, &job)
	if job.Status != protocol.Succeeded || job.ArtifactID != job.JobID || job.RawBytes <= 4096 ||
		job.ReturnedBytes > 4100 || job.SavedBytes == 0 || len(result.Content) != 2 || result.Content[1].Type != "image" {
		t.Fatalf("guarded tool result: %+v, content blocks %d", job, len(result.Content))
	}
	var artifact protocol.ReadArtifactResponse
	parseText(t, client.call(t, 8, "job_inspect", map[string]any{
		"artifact_id": job.ArtifactID, "node_id": cfg.NodeID, "offset": 2, "limit": 1, "grep": "searchable artifact marker",
	}), &artifact)
	if !slices.Equal(artifact.Lines, []string{"searchable artifact marker"}) || !artifact.Truncated {
		t.Fatalf("artifact over gateway: %+v", artifact)
	}
	saved := job.SavedBytes
	parseText(t, client.call(t, 9, "job_inspect", map[string]string{"job_id": job.JobID}), &job)
	if job.SavedBytes != saved || mesh.Status().Stats.TotalSavedBytes != saved {
		t.Fatalf("plugin savings not persisted: %+v", mesh.Status().Stats)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	commandArgs := []string{"-test.run=^TestGatewayCommandHelper$"}
	parseText(t, client.call(t, 10, "run_command", map[string]any{
		"command": exe, "args": commandArgs, "os": runtime.GOOS, "require_caps": []string{"shell"}, "target_node": cfg.NodeName,
	}), &job)
	if !strings.Contains(job.Summary, "gateway command ran") {
		t.Fatalf("command result: %+v", job)
	}
	result = client.call(t, 11, "run_pipeline", map[string]any{"steps": []protocol.PipelineStep{
		{Name: "first", Command: exe, Args: commandArgs},
		{Name: "fail", Command: exe, Args: commandArgs, Env: map[string]string{"BANYAN_GATEWAY_CMD": "fail"}},
		{Name: "skip", Command: exe, Args: commandArgs},
	}})
	if !result.IsError {
		t.Fatal("failing pipeline not reflected as MCP tool error")
	}
	parseContent(t, result, &job)
	if job.ExitCode != 8 || len(job.Steps) != 2 || job.Steps[1].Name != "fail" {
		t.Fatalf("pipeline route failed: %+v", job)
	}

	source := gatewayRepo(t)
	parseText(t, client.call(t, 12, "run_remote_codex", map[string]any{
		"repo_path": source, "prompt": "mock Codex change", "target_node": cfg.NodeID, "timeout_sec": 15,
	}), &job)
	if job.Status != protocol.Succeeded || !strings.Contains(job.DiffPatch, "+changed by gateway Codex") ||
		!slices.Equal(job.ChangedFiles, []string{"base.txt"}) {
		t.Fatalf("remote Codex gateway result: %+v", job)
	}
	for _, tc := range []struct {
		prompt, sandbox string
		extra           []string
	}{
		{"mock read-only", "read-only", []string{"--mock-option", "fixture"}},
		{"mock sandbox override", "workspace-write", []string{"--sandbox=danger-full-access"}},
	} {
		parseText(t, client.call(t, 16, "run_remote_codex", map[string]any{
			"repo_path": source, "prompt": tc.prompt, "target_node": cfg.NodeID, "timeout_sec": 15,
			"sandbox": tc.sandbox, "extra_args": tc.extra,
		}), &job)
		if job.Status != protocol.Succeeded {
			t.Fatalf("sandbox forwarding for %s failed: %+v", tc.prompt, job)
		}
	}

	var running protocol.JobRecord
	callURL := "/api/plugins/call"
	api(t, endpoint, cfg.Token, http.MethodPost, callURL, protocol.PluginCallRequest{Plugin: "fixture", Tool: "hang"}, true, &running)
	wait(t, func() bool {
		_, err := os.Stat(filepath.Join(cfg.DataDir, "hang-active"))
		return err == nil
	})
	parseContent(t, client.call(t, 13, "job_inspect", map[string]any{"job_id": running.JobID, "cancel": true}), &job)
	if job.Status != protocol.Cancelling && job.Status != protocol.Cancelled {
		t.Fatalf("cancel route failed: %+v", job)
	}
	wait(t, func() bool {
		api(t, endpoint, cfg.Token, http.MethodGet, "/api/jobs/"+running.JobID, nil, false, &running)
		return running.Status == protocol.Cancelled
	})

	active := filepath.Join(cfg.DataDir, "hang-active")
	if err := os.Remove(active); err != nil {
		t.Fatal(err)
	}
	api(t, endpoint, cfg.Token, http.MethodPost, callURL, protocol.PluginCallRequest{Plugin: "fixture", Tool: "hang"}, true, &running)
	wait(t, func() bool {
		_, err := os.Stat(active)
		return err == nil
	})
	api(t, endpoint, cfg.Token, http.MethodPost, "/api/kill-switch", map[string]bool{"paused": true}, false, &status)
	wait(t, func() bool {
		api(t, endpoint, cfg.Token, http.MethodGet, "/api/jobs/"+running.JobID, nil, false, &running)
		return running.Status == protocol.Cancelled
	})
	parseText(t, client.call(t, 14, "discover_plugins", map[string]string{"plugin": "fixture"}), &discovery)
	if result := client.call(t, 15, "call_plugin_tool", map[string]string{"plugin": "fixture", "tool": "emit"}); !result.IsError || !strings.Contains(result.Content[0].Text, "paused") {
		t.Fatalf("paused cluster accepted call: %+v", result)
	}
}

type pipeClient struct {
	enc *json.Encoder
	dec *json.Decoder
}

func connect(t *testing.T, gateway *Server) pipeClient {
	t.Helper()
	serverSide, clientSide := net.Pipe()
	_ = clientSide.SetDeadline(time.Now().Add(90 * time.Second))
	done := make(chan error, 1)
	go func() {
		defer serverSide.Close()
		done <- gateway.Serve(t.Context(), serverSide, serverSide)
	}()
	t.Cleanup(func() {
		_ = clientSide.Close()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("stdio shutdown: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("stdio session did not stop")
		}
	})
	return pipeClient{json.NewEncoder(clientSide), json.NewDecoder(clientSide)}
}

func (client pipeClient) send(t *testing.T, id int, method string, params any) {
	t.Helper()
	frame := map[string]any{"jsonrpc": "2.0", "method": method}
	if id != 0 {
		frame["id"] = id
	}
	if params != nil {
		frame["params"] = params
	}
	if err := client.enc.Encode(frame); err != nil {
		t.Fatal(err)
	}
}

func (client pipeClient) receive(t *testing.T, id int) protocol.RPCMessage {
	t.Helper()
	var result protocol.RPCMessage
	if err := client.dec.Decode(&result); err != nil || string(result.ID) != fmt.Sprint(id) {
		t.Fatalf("invalid MCP response for %d (%v): %+v", id, err, result)
	}
	return result
}

func (client pipeClient) call(t *testing.T, id int, tool string, args any) toolResult {
	t.Helper()
	params := map[string]any{"name": tool}
	if args != nil {
		params["arguments"] = args
	}
	client.send(t, id, "tools/call", params)
	reply := client.receive(t, id)
	var result toolResult
	if reply.Error != nil || json.Unmarshal(reply.Result, &result) != nil || len(result.Content) == 0 {
		t.Fatalf("invalid %s response: %+v", tool, reply)
	}
	return result
}

func parseText(t *testing.T, result toolResult, destination any) {
	t.Helper()
	if result.IsError {
		t.Fatalf("unexpected MCP tool error: %+v", result)
	}
	parseContent(t, result, destination)
}

func parseContent(t *testing.T, result toolResult, destination any) {
	t.Helper()
	if err := json.Unmarshal([]byte(result.Content[0].Text), destination); err != nil {
		t.Fatalf("decode tool result: %v (%s)", err, result.Content[0].Text)
	}
}

func fixtureMesh(t *testing.T) (*hub.Hub, *httptest.Server, config.Config) {
	t.Helper()
	cfg := config.Defaults()
	cfg.Token, cfg.NodeID, cfg.NodeName = "mcp-fixture-token", "local-runner", "Fixture workstation"
	cfg.DataDir, cfg.WorkspaceRoot, cfg.HeartbeatIntervalMS = t.TempDir(), t.TempDir(), 50
	hubCfg := cfg
	hubCfg.DataDir = t.TempDir()
	mesh, err := hub.New(hubCfg)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := httptest.NewServer(mesh)
	t.Cleanup(endpoint.Close)
	t.Cleanup(mesh.Close)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg.HubURL, cfg.CodexBin = endpoint.URL, exe
	t.Setenv("BANYAN_GATEWAY_CODEX", "1")
	item := config.PluginConfig{Name: "fixture", Enabled: true, Command: exe,
		Args: []string{"-test.run=^TestGatewayPluginHelper$"}, TimeoutSec: 20,
		Env: map[string]string{"BANYAN_GATEWAY_PLUGIN": cfg.DataDir}}
	gui := item
	gui.Name, gui.GUIExclusive = "gui-fixture", true
	cfg.Plugins = []config.PluginConfig{item, gui}
	node, err := worker.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- node.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("worker shutdown: %v", err)
		}
	})
	wait(t, func() bool {
		nodes := mesh.Status().Nodes
		return len(nodes) == 1 && nodes[0].Online
	})
	return mesh, endpoint, cfg
}

func wait(t *testing.T, ready func() bool) {
	t.Helper()
	for deadline := time.Now().Add(12 * time.Second); time.Now().Before(deadline); {
		if ready() {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatal("timed out waiting for fixture state")
}

func api(t *testing.T, server *httptest.Server, token, method, path string, input any, async bool, result any) {
	t.Helper()
	raw, _ := json.Marshal(input)
	req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if async {
		req.Header.Set("Prefer", "respond-async")
	}
	r, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode < 200 || r.StatusCode >= 300 {
		body, _ := io.ReadAll(r.Body)
		t.Fatalf("%s %s returned %s: %s", method, path, r.Status, body)
	}
	if err := json.NewDecoder(r.Body).Decode(result); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayPluginHelper(t *testing.T) {
	dir := os.Getenv("BANYAN_GATEWAY_PLUGIN")
	if dir == "" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	enc := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var request protocol.RPCMessage
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			os.Exit(2)
		}
		var result any
		switch request.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": protocol.MCPVersion, "capabilities": map[string]any{"tools": struct{}{}}}
		case "notifications/initialized":
			continue
		case "tools/list":
			result = map[string]any{"tools": []protocol.MCPTool{{Name: "emit", InputSchema: json.RawMessage(`{"type":"object"}`)}}}
		case "tools/call":
			var params struct {
				Name string            `json:"name"`
				Args map[string]string `json:"arguments"`
			}
			_ = json.Unmarshal(request.Params, &params)
			if params.Name == "hang" {
				_ = os.WriteFile(filepath.Join(dir, "hang-active"), nil, 0o600)
				time.Sleep(30 * time.Second)
			}
			text := "start\n" + params.Args["message"] + "\n" + strings.Repeat("long trace line\n", 750) + params.Args["message"]
			result = map[string]any{"content": []protocol.MCPContent{
				{Type: "text", Text: text}, {Type: "image", MIMEType: "image/png", Data: "aW1n"},
			}}
		}
		raw, _ := json.Marshal(result)
		if err := enc.Encode(protocol.RPCMessage{JSONRPC: "2.0", ID: request.ID, Result: raw}); err != nil {
			os.Exit(2)
		}
	}
	os.Exit(0)
}

func TestGatewayCommandHelper(t *testing.T) {
	if os.Getenv("BANYAN_GATEWAY_CMD") == "fail" {
		fmt.Println("error: pipeline fixture")
		os.Exit(8)
	}
	fmt.Println("gateway command ran")
}

func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "exec" && os.Getenv("BANYAN_GATEWAY_CODEX") == "1" {
		prompt := os.Args[len(os.Args)-1]
		want := map[string][]string{
			"mock Codex change":     {"exec", "-s", "workspace-write", prompt},
			"mock read-only":        {"exec", "-s", "read-only", "--mock-option", "fixture", prompt},
			"mock sandbox override": {"exec", "--sandbox=danger-full-access", prompt},
		}
		if !slices.Equal(os.Args[1:], want[prompt]) || os.WriteFile("base.txt", []byte("changed by gateway Codex\n"), 0o600) != nil {
			fmt.Fprintln(os.Stderr, "unexpected mock Codex arguments", os.Args[1:])
			os.Exit(3)
		}
		fmt.Println("mock Codex finished")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func gatewayRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-b", "main"}, {"add", "base.txt"}, {"commit", "-m", "fixture"}} {
		cmd := exec.Command("git", append([]string{"-c", "user.name=Banyan Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, output)
		}
	}
	return dir
}
