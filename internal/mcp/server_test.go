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
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/logclean"
	"banyan/internal/protocol"
	"banyan/internal/worker"
)

type jobWaitTransport func(*http.Request) (*http.Response, error)

func (transport jobWaitTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return transport(r)
}

func TestRunJobUsesLongPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const id = "1234567890abcdef1234567890abcdef"
		waitPath := "/api/jobs/" + id + "/wait"
		gateway, err := New("http://hub.invalid", "token", nil)
		if err != nil {
			t.Fatal(err)
		}
		var calls []string
		gateway.client.Transport = jobWaitTransport(func(r *http.Request) (*http.Response, error) {
			calls = append(calls, r.Method+" "+r.URL.RequestURI())
			status, code := protocol.Running, http.StatusAccepted
			if len(calls) == 3 {
				status, code = protocol.Succeeded, http.StatusOK
			}
			return &http.Response{
				StatusCode: code,
				Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"job_id":%q,"status":%q}`, id, status))),
			}, nil
		})
		start := time.Now()
		job, err := gateway.runJob(t.Context(), "api/jobs/run", nil, false)
		if err != nil || job.Status != protocol.Succeeded {
			t.Fatalf("runJob = %+v, %v", job, err)
		}
		if spent := time.Since(start); spent != 0 {
			t.Errorf("runJob delayed requests by %s", spent)
		}
		want := []string{"POST /api/jobs/run", "GET " + waitPath + "?timeout_sec=30", "GET " + waitPath + "?timeout_sec=30"}
		if !slices.Equal(calls, want) {
			t.Fatalf("requests = %v, want %v", calls, want)
		}
	})
}

func TestRunJobCancelsRemoteJobDuringWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const id = "1234567890abcdef1234567890abcdef"
		gateway, err := New("http://hub.invalid", "token", nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		waiting := make(chan struct{})
		remoteCancelled := make(chan struct{})
		gateway.client.Transport = jobWaitTransport(func(r *http.Request) (*http.Response, error) {
			switch r.Method + " " + r.URL.Path {
			case "POST /api/jobs/run":
				return &http.Response{StatusCode: 202, Body: io.NopCloser(strings.NewReader(`{"job_id":"` + id + `","status":"running"}`))}, nil
			case "GET /api/jobs/" + id + "/wait":
				close(waiting)
				<-r.Context().Done()
				return nil, r.Context().Err()
			case "POST /api/jobs/" + id + "/cancel":
				if err := r.Context().Err(); err != nil {
					return nil, err
				}
				close(remoteCancelled)
				return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
			default:
				return nil, fmt.Errorf("unexpected request: %s %s", r.Method, r.URL)
			}
		})
		done := make(chan error, 1)
		go func() {
			_, err := gateway.runJob(ctx, "api/jobs/run", nil, false)
			done <- err
		}()
		select {
		case <-waiting:
		case err := <-done:
			t.Fatalf("runJob exited before waiting: %v", err)
		}
		start := time.Now()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("runJob error = %v, want canceled", err)
		}
		select {
		case <-remoteCancelled:
		default:
			t.Fatal("remote job was not cancelled")
		}
		if spent := time.Since(start); spent != 0 {
			t.Errorf("remote cancellation was delayed by %s", spent)
		}
	})
}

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
	init := next()
	var initialization struct{ Instructions string }
	if string(init.ID) != `"init"` || !bytes.Contains(init.Result, []byte("2025-11-25")) ||
		json.Unmarshal(init.Result, &initialization) != nil || len(initialization.Instructions) < 1000 ||
		len(initialization.Instructions) > 1500 || !strings.Contains(initialization.Instructions, "transfer_files") ||
		!strings.Contains(initialization.Instructions, "session_id") || !strings.Contains(initialization.Instructions, "session_title") {
		t.Fatalf("bad negotiation: %+v", init)
	}
	reply := next()
	assertCatalog(t, reply.Result)
	t.Logf("serialized tools/list result: %d bytes", len(reply.Result))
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
	want := []string{"cluster_status", "discover_plugins", "call_plugin_tool", "run_command", "run_pipeline", "run_remote_codex", "job_inspect", "transfer_files"}
	var catalog struct {
		Tools []protocol.MCPTool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &catalog); err != nil || len(raw) >= 4700 || len(catalog.Tools) != len(want) {
		t.Fatalf("unexpected catalog (%d bytes) %s (%v)", len(raw), raw, err)
	}
	for i, tool := range catalog.Tools {
		if tool.Name != want[i] || !json.Valid(tool.InputSchema) {
			t.Fatalf("tool %d is %+v, expected %q", i, tool, want[i])
		}
		switch tool.Name {
		case "call_plugin_tool", "run_command", "run_pipeline", "run_remote_codex", "transfer_files":
			var schema struct {
				Properties map[string]struct{ Type string } `json:"properties"`
				Required   []string                         `json:"required"`
			}
			if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"session_id", "session_title"} {
				if schema.Properties[field].Type != "string" || slices.Contains(schema.Required, field) {
					t.Fatalf("%s must have optional string %s", tool.Name, field)
				}
			}
		}
	}
	for i, fields := range map[int][]string{
		3: {`"shell":{"enum":["auto","pwsh","powershell","cmd","sh","bash"]}`, `"stdin":{"type":"string"}`, `"gui_exclusive":{"type":"boolean"}`},
		4: {`"shell":{"enum":["auto","pwsh","powershell","cmd","sh","bash"]}`, `"stdin":{"type":"string"}`},
		6: {`"raw":{"type":"boolean"}`, `"tail":{"type":"boolean"}`, `"list":{"enum":["jobs","sessions"]}`, `"session_id":{"type":"string"}`, `"status":{"type":"string"}`},
	} {
		for _, field := range fields {
			if !bytes.Contains(catalog.Tools[i].InputSchema, []byte(field)) {
				t.Errorf("%s schema is missing %s", catalog.Tools[i].Name, field)
			}
		}
	}
	if !bytes.Contains(catalog.Tools[7].InputSchema, []byte(`"required":["target_dir"]`)) {
		t.Fatal("transfer_files schema must require target_dir")
	}
}

func TestGatewaySessionHeaders(t *testing.T) {
	headers := make(chan http.Header, 3)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
		_ = json.NewEncoder(w).Encode(protocol.JobRecord{
			JobResult: protocol.JobResult{JobID: strings.Repeat("a", 32), Status: protocol.Dispatched},
			Session:   &protocol.JobSession{ID: "test-session"},
		})
	}))
	defer remote.Close()
	gateway, err := New(remote.URL, "fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	client := connect(t, gateway)
	client.send(t, 1, "initialize", map[string]any{
		"protocolVersion": protocol.MCPVersion,
		"clientInfo":      map[string]string{"name": "  Eg\nLite  "},
	})
	if reply := client.receive(t, 1); reply.Error != nil {
		t.Fatal(reply.Error)
	}

	// Submit two calls before reading the responses to exercise per-call metadata.
	client.send(t, 2, "tools/call", map[string]any{
		"name": "run_command",
		"arguments": map[string]any{
			"command": "fixture", "async": true, "session_id": "topic-1", "session_title": " Inspect\n build ",
		},
	})
	client.send(t, 3, "tools/call", map[string]any{
		"name": "call_plugin_tool",
		"arguments": map[string]any{
			"plugin": "fixture", "tool": "inspect", "async": true, "session_id": "topic-2", "session_title": "Browse",
		},
	})
	for range 2 {
		var reply protocol.RPCMessage
		if err := client.dec.Decode(&reply); err != nil {
			t.Fatal(err)
		}
		if reply.Error != nil || !bytes.Contains(reply.Result, []byte("test-session")) {
			t.Fatalf("job session missing from MCP response: %+v", reply)
		}
	}
	if result := client.call(t, 4, "run_pipeline", map[string]any{"async": true}); result.IsError {
		t.Fatalf("submit without explicit session: %+v", result)
	}

	want := map[string]string{"topic-1": "Inspect build", "topic-2": "Browse", "": ""}
	for range 3 {
		header := <-headers
		id := header.Get("X-Banyan-Session-Id")
		if title, ok := want[id]; !ok || title != header.Get("X-Banyan-Session-Title") {
			t.Fatalf("unexpected session headers: %v", header)
		}
		delete(want, id)
		connID := header.Get("X-Banyan-Connection-Id")
		if header.Get("X-Banyan-Origin") != protocol.OriginMCP || header.Get("X-Banyan-Client") != "EgLite" ||
			connID != gateway.connID || !strings.HasPrefix(connID, "mcp-") || len(connID) != 20 {
			t.Fatalf("unexpected MCP headers: %v", header)
		}
	}
}

const gatewayArtifactPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR4nGOw/w8AAYABP9XTFikAAAAASUVORK5CYII="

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
		"arguments": map[string]string{"message": "searchable artifact marker", "spill_image": "yes"},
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
	jobID := job.JobID
	artifact = protocol.ReadArtifactResponse{}
	parseText(t, client.call(t, 18, "job_inspect", map[string]any{
		"job_id": jobID, "tail": true, "limit": 2,
	}), &artifact)
	if artifact.ArtifactID != job.ArtifactID || artifact.StartOffset != artifact.TotalLines-1 || artifact.NextOffset != 0 ||
		!artifact.Truncated || !slices.Equal(artifact.Lines, []string{"long trace line", "searchable artifact marker"}) {
		t.Fatalf("job log tail: %+v", artifact)
	}
	artifact = protocol.ReadArtifactResponse{}
	parseText(t, client.call(t, 19, "job_inspect", map[string]any{
		"job_id": jobID, "offset": 2, "limit": 1, "grep": "searchable artifact marker",
	}), &artifact)
	if artifact.StartOffset != 2 || artifact.NextOffset != artifact.TotalLines ||
		!slices.Equal(artifact.Lines, []string{"searchable artifact marker"}) {
		t.Fatalf("job log search: %+v", artifact)
	}
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"job_id": jobID, "offset": 2, "tail": true}, "offset and tail"},
		{map[string]any{"job_id": jobID, "cancel": true, "tail": true}, "cannot be combined"},
		{map[string]any{"job_id": jobID, "wait_sec": 5, "limit": 1}, "cannot be combined"},
	} {
		if result := client.call(t, 20, "job_inspect", tc.args); !result.IsError || !strings.Contains(result.Content[0].Text, tc.want) {
			t.Fatalf("inspect arguments %v returned %+v", tc.args, result)
		}
	}
	if job.Plugin == nil || len(job.Plugin.ImageArtifacts) != 1 {
		t.Fatalf("plugin did not spill an image: %+v", job.Plugin)
	}
	imageID := job.Plugin.ImageArtifacts[0]
	result = client.call(t, 17, "job_inspect", map[string]any{"artifact_id": imageID, "node_id": cfg.NodeID, "raw": true})
	var metadata struct {
		ArtifactID string `json:"artifact_id"`
		NodeID     string `json:"node_id"`
		MIMEType   string `json:"mime_type"`
		SizeBytes  int    `json:"size_bytes"`
	}
	parseText(t, result, &metadata)
	if metadata.ArtifactID != imageID || metadata.NodeID != cfg.NodeID || metadata.MIMEType != "image/png" || metadata.SizeBytes != 68 ||
		len(result.Content) != 2 || result.Content[0].Type != "text" || result.Content[1].Type != "image" ||
		result.Content[1].MIMEType != metadata.MIMEType || result.Content[1].Data != gatewayArtifactPNG {
		t.Fatalf("raw artifact result: %+v", result)
	}
	result = client.call(t, 21, "job_inspect", map[string]any{"job_id": jobID, "artifact_id": imageID, "raw": true})
	if result.IsError || len(result.Content) != 2 || result.Content[1].Data != gatewayArtifactPNG {
		t.Fatalf("raw artifact with job_id: %+v", result)
	}
	store, err := logclean.NewArtifactStore(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	diffID, diff := jobID+"-diff", "--- a/file\n+++ b/file\n@@ -1 +1 @@\n-old\n+new\n"
	if err := store.SaveText(diffID, []byte(diff)); err != nil {
		t.Fatal(err)
	}
	result = client.call(t, 22, "job_inspect", map[string]any{"job_id": jobID, "artifact_id": diffID, "raw": true})
	parseText(t, result, &metadata)
	if metadata.ArtifactID != diffID || metadata.MIMEType != logclean.TextArtifactMIME ||
		len(result.Content) != 2 || result.Content[1].Type != "text" || result.Content[1].Text != diff {
		t.Fatalf("raw diff with job_id: %+v", result)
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
	var codexJob protocol.JobRecord
	parseText(t, client.call(t, 12, "run_remote_codex", map[string]any{
		"repo_path": source, "prompt": "mock Codex change\nDetails for Codex", "target_node": cfg.NodeID, "timeout_sec": 15,
	}), &codexJob)
	job = codexJob.JobResult
	if job.Status != protocol.Succeeded || !strings.Contains(job.DiffPatch, "+changed by gateway Codex") ||
		!slices.Equal(job.ChangedFiles, []string{"base.txt"}) {
		t.Fatalf("remote Codex gateway result: %+v", job)
	}
	if codexJob.Session == nil {
		t.Fatal("remote Codex response is missing a session")
	}
	var session protocol.SessionDetail
	api(t, endpoint, cfg.Token, http.MethodGet, "/api/sessions/"+codexJob.Session.ID, nil, false, &session)
	if session.Title != "mock Codex change" || session.Workspace != source || session.DiffCount != 1 {
		t.Fatalf("remote Codex session metadata: %+v", session.SessionSummary)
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

func TestGatewayAsyncWaitAndRefresh(t *testing.T) {
	_, endpoint, cfg := fixtureMesh(t)
	gateway, err := New(endpoint.URL, cfg.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := connect(t, gateway)
	client.send(t, 1, "initialize", map[string]string{"protocolVersion": protocol.MCPVersion})
	if reply := client.receive(t, 1); reply.Error != nil {
		t.Fatal(reply.Error)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(cfg.DataDir, "command-gate")
	var job protocol.JobResult
	parseText(t, client.call(t, 2, "run_command", map[string]any{
		"command": exe, "args": []string{"-test.run=^TestGatewayCommandHelper$"},
		"env": map[string]string{"BANYAN_GATEWAY_CMD": "gated", "BANYAN_GATEWAY_GATE": gate},
		"os":  runtime.GOOS, "require_caps": []string{"shell"},
		"strategy": protocol.PreferNonWorkstation, "timeout_sec": 15, "async": true,
	}), &job)
	id := job.JobID
	if !protocol.ValidJobID(id) || (protocol.JobRecord{JobResult: job}).Terminal() {
		t.Fatalf("async submission did not return an accepted job: %+v", job)
	}
	var record protocol.JobRecord
	api(t, endpoint, cfg.Token, http.MethodGet, "/api/jobs/"+id, nil, false, &record)
	if record.Request.Selector.Strategy != protocol.PreferNonWorkstation || record.Request.TimeoutSec != 15 ||
		record.Request.Selector.OS != runtime.GOOS || !slices.Equal(record.Request.Selector.RequireCaps, []string{"shell"}) {
		t.Fatalf("request parameters were not forwarded: %+v", record.Request)
	}
	for _, seconds := range []int{-1, 121} {
		result := client.call(t, 3, "job_inspect", map[string]any{"job_id": id, "wait_sec": seconds})
		if !result.IsError || !strings.Contains(result.Content[0].Text, "wait_sec") {
			t.Fatalf("invalid wait_sec %d: %+v", seconds, result)
		}
	}
	start := time.Now()
	parseText(t, client.call(t, 4, "job_inspect", map[string]any{"job_id": id, "wait_sec": 1}), &job)
	if (protocol.JobRecord{JobResult: job}).Terminal() || time.Since(start) < time.Second {
		t.Fatalf("bounded wait returned early: %+v", job)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	parseText(t, client.call(t, 5, "job_inspect", map[string]any{"job_id": id, "wait_sec": 10}), &job)
	if job.Status != protocol.Succeeded || !strings.Contains(job.Summary, "gateway command ran") {
		t.Fatalf("async job did not complete: %+v", job)
	}

	discover := func(id int, refresh bool, want string) {
		t.Helper()
		var result protocol.PluginDiscoverResponse
		parseText(t, client.call(t, id, "discover_plugins", map[string]any{"plugin": "fixture", "refresh": refresh}), &result)
		if len(result.Tools) != 1 || result.Tools[0].Name != want {
			t.Fatalf("discovery with refresh=%t: %+v, want %s", refresh, result, want)
		}
	}
	discover(6, false, "emit")
	if err := os.WriteFile(filepath.Join(cfg.DataDir, "gateway-tool-name"), []byte("new_tool"), 0o600); err != nil {
		t.Fatal(err)
	}
	discover(7, false, "emit")
	discover(8, true, "new_tool")
	discover(9, false, "new_tool")
}

func TestGatewayShellCommands(t *testing.T) {
	_, endpoint, cfg := fixtureMesh(t)
	gateway, err := New(endpoint.URL, cfg.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := connect(t, gateway)
	client.send(t, 1, "initialize", map[string]string{"protocolVersion": protocol.MCPVersion})
	if reply := client.receive(t, 1); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	var status hub.Status
	parseText(t, client.call(t, 2, "cluster_status", nil), &status)
	env := status.Nodes[0].Env
	if env == nil || env.WorkspaceRoot != cfg.WorkspaceRoot || !slices.Equal(env.AllowedTransferRoots, []string{cfg.WorkspaceRoot}) || !slices.Contains(env.Tools, "codex") {
		t.Fatalf("worker environment over MCP: %+v", env)
	}
	if env.DefaultShell == "" {
		t.Skip("no preferred shell on PATH")
	}
	const hello = "你好 Banyan"
	script, stdin := "cat | cat", hello+"\n"
	switch env.DefaultShell {
	case "pwsh", "powershell":
		script = `[Console]::In.ReadLine() | ForEach-Object { [Console]::WriteLine($_) }`
	case "cmd":
		script, stdin = "set /p fixture=\r\necho %fixture% | findstr Banyan\r\necho "+hello, "Banyan\r\n"
	}
	var job protocol.JobResult
	parseText(t, client.call(t, 3, "run_command", map[string]any{"command": script, "shell": "auto", "stdin": stdin}), &job)
	if job.Status != protocol.Succeeded || !strings.Contains(job.Summary, hello) {
		t.Fatalf("auto shell with UTF-8 and stdin: %+v", job)
	}
	parseText(t, client.call(t, 4, "run_pipeline", map[string]any{
		"steps": []protocol.PipelineStep{{Name: "shell step", Command: script, Shell: "auto", Stdin: stdin}},
	}), &job)
	if job.Status != protocol.Succeeded || len(job.Steps) != 1 || !strings.Contains(job.Summary, hello) {
		t.Fatalf("pipeline shell step: %+v", job)
	}
	if runtime.GOOS == "windows" && slices.Contains(env.Shells, "cmd") {
		t.Run("cmd", func(t *testing.T) {
			temp := filepath.Join(t.TempDir(), "temp with spaces")
			if err := os.Mkdir(temp, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TMP", temp)
			t.Setenv("TEMP", temp)
			var job protocol.JobResult
			result := client.call(t, 5, "run_command", map[string]any{
				"command": "echo hello | findstr hello\r\necho " + hello, "shell": "cmd",
			})
			parseContent(t, result, &job)
			if result.IsError || !strings.Contains(job.Summary, hello) {
				t.Fatalf("cmd script with UTF-8 and a spaced temp path: %+v", job)
			}
			entries, err := os.ReadDir(temp)
			if err != nil || len(entries) != 0 {
				t.Fatalf("temporary script was not removed: %v (%v)", entries, err)
			}
		})
	}
	if result := client.call(t, 5, "run_command", map[string]any{"command": script, "shell": "auto", "gui_exclusive": true}); !result.IsError || !strings.Contains(result.Content[0].Text, "protection") {
		t.Fatalf("explicit GUI command bypassed workstation protection: %+v", result)
	}
	for _, tc := range []struct {
		step protocol.PipelineStep
		want string
	}{
		{protocol.PipelineStep{Command: "echo", Shell: "zsh"}, "invalid shell"},
		{protocol.PipelineStep{Command: "echo", Shell: "auto", Args: []string{"hello"}}, "args cannot be combined with shell mode"},
		{protocol.PipelineStep{Command: "echo", Stdin: strings.Repeat("x", protocol.MaxStdinBytes+1)}, "stdin exceeds"},
	} {
		for _, tool := range []string{"run_command", "run_pipeline"} {
			var args any = tc.step
			if tool == "run_pipeline" {
				args = protocol.PipelineRequest{Steps: []protocol.PipelineStep{tc.step}}
			}
			result := client.call(t, 6, tool, args)
			if !result.IsError || !strings.Contains(result.Content[0].Text, tc.want) {
				t.Fatalf("%s expected %q: %+v", tool, tc.want, result)
			}
		}
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	parseText(t, client.call(t, 7, "run_command", map[string]any{
		"command": exe, "args": []string{"-test.run=^TestGatewayCommandHelper$"},
		"env":   map[string]string{"BANYAN_GATEWAY_CMD": "count-stdin"},
		"stdin": strings.Repeat("<", protocol.MaxStdinBytes),
	}), &job)
	if !strings.Contains(job.Summary, "stdin bytes: 1048576") {
		t.Fatalf("max-size stdin was not delivered: %+v", job)
	}
}

func TestGatewayLiveLogsAndSessions(t *testing.T) {
	_, endpoint, cfg := fixtureMesh(t)
	gateway, err := New(endpoint.URL, cfg.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := connect(t, gateway)
	client.send(t, 1, "initialize", map[string]string{"protocolVersion": protocol.MCPVersion})
	if reply := client.receive(t, 1); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const sessionID = "live-log-session"
	var job protocol.JobResult
	parseText(t, client.call(t, 2, "run_command", map[string]any{
		"command": exe, "args": []string{"-test.run=^TestGatewayCommandHelper$"},
		"env":        map[string]string{"BANYAN_GATEWAY_CMD": "live", "BANYAN_GATEWAY_GATE": filepath.Join(cfg.DataDir, "closed-gate")},
		"session_id": sessionID, "async": true, "timeout_sec": 30,
	}), &job)
	var artifact protocol.ReadArtifactResponse
	wait(t, func() bool {
		parseText(t, client.call(t, 3, "job_inspect", map[string]any{"job_id": job.JobID, "tail": true, "limit": 1}), &artifact)
		return slices.Equal(artifact.Lines, []string{"live log marker"})
	})
	if artifact.ArtifactID != job.JobID {
		t.Fatalf("unexpected live artifact: %+v", artifact)
	}
	var jobs []protocol.JobRecord
	parseText(t, client.call(t, 4, "job_inspect", map[string]any{
		"list": "jobs", "node_id": cfg.NodeID, "status": protocol.Running, "session_id": sessionID, "offset": 0, "limit": 1,
	}), &jobs)
	if len(jobs) != 1 || jobs[0].JobID != job.JobID || jobs[0].ArtifactID != job.JobID || jobs[0].Status != protocol.Running {
		t.Fatalf("expected job with live log ID: %+v", jobs)
	}
	var sessions []protocol.SessionSummary
	parseText(t, client.call(t, 5, "job_inspect", map[string]any{
		"list": "sessions", "node_id": cfg.NodeID, "status": protocol.Running, "limit": 1,
	}), &sessions)
	if len(sessions) != 1 || sessions[0].SessionID != sessionID || sessions[0].ActiveCount != 1 {
		t.Fatalf("expected running session: %+v", sessions)
	}
	parseText(t, client.call(t, 6, "job_inspect", map[string]any{"list": "sessions", "offset": 1}), &sessions)
	if len(sessions) != 0 {
		t.Fatalf("session offset was not applied: %+v", sessions)
	}
	var detail protocol.SessionDetail
	parseText(t, client.call(t, 7, "job_inspect", map[string]any{"session_id": sessionID}), &detail)
	if detail.SessionID != sessionID || len(detail.Jobs) != 1 || detail.Jobs[0].JobID != job.JobID {
		t.Fatalf("unexpected session detail: %+v", detail)
	}
	var cancelled protocol.CancelSessionResponse
	parseText(t, client.call(t, 8, "job_inspect", map[string]any{"session_id": sessionID, "cancel": true}), &cancelled)
	if cancelled.SessionID != sessionID || len(cancelled.Cancelled) != 1 || cancelled.Cancelled[0].JobID != job.JobID {
		t.Fatalf("unexpected session cancellation: %+v", cancelled)
	}
	result := client.call(t, 9, "job_inspect", map[string]any{"job_id": job.JobID, "wait_sec": 5})
	parseContent(t, result, &job)
	if !result.IsError || job.Status != protocol.Cancelled {
		t.Fatalf("session cancellation did not stop the job: %+v", job)
	}
}

func TestInspectListAndSessionValidation(t *testing.T) {
	gateway, err := New("http://127.0.0.1:1", "fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	gateway.client.Transport = jobWaitTransport(func(request *http.Request) (*http.Response, error) {
		t.Fatalf("invalid inspection sent a hub request: %s", request.URL)
		return nil, nil
	})
	for _, tc := range []struct{ input, want string }{
		{`{"list":"unknown"}`, "list must be jobs or sessions"},
		{`{"list":"sessions","session_id":""}`, "session_id cannot be combined"},
		{`{"list":"jobs","session_id":"../invalid"}`, "invalid session_id"},
		{`{"list":"jobs","cancel":false}`, "list cannot be combined"},
		{`{"status":"running"}`, "status requires list"},
		{`{"session_id":"../invalid","cancel":true}`, "invalid session_id"},
		{`{"session_id":"fixture","offset":0}`, "session inspection cannot be combined"},
		{`{"session_id":"fixture","wait_sec":1}`, "session inspection cannot be combined"},
		{`{"session_id":"fixture","node_id":"worker"}`, "session inspection cannot be combined"},
	} {
		if _, err := gateway.inspect(t.Context(), json.RawMessage(tc.input)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("inspect %s: got %v, want %q", tc.input, err, tc.want)
		}
	}
}

func TestInspectLiveLogWithoutArtifactID(t *testing.T) {
	gateway, err := New("http://127.0.0.1:1", "fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	const nodeID = "runner"
	id := strings.Repeat("a", 32)
	for _, kind := range []string{protocol.Command, protocol.Pipeline, protocol.RemoteCodex} {
		t.Run(kind, func(t *testing.T) {
			gateway.client.Transport = jobWaitTransport(func(request *http.Request) (*http.Response, error) {
				var response any
				switch request.URL.Path {
				case "/api/jobs/" + id:
					response = protocol.JobRecord{
						JobResult: protocol.JobResult{JobID: id, Status: protocol.Dispatched},
						NodeID:    nodeID, Request: protocol.JobRequest{Kind: kind},
					}
				case "/api/artifacts/" + nodeID + "/" + id:
					if request.URL.Query().Get("tail") != "true" {
						t.Fatalf("tail option was not forwarded: %s", request.URL)
					}
					response = protocol.ReadArtifactResponse{ArtifactID: id, Lines: []string{}}
				default:
					t.Fatalf("unexpected hub request: %s", request.URL)
				}
				raw, err := json.Marshal(response)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(raw))}, err
			})
			result, err := gateway.inspect(t.Context(), json.RawMessage(`{"job_id":"`+id+`","tail":true}`))
			if err != nil {
				t.Fatal(err)
			}
			var artifact protocol.ReadArtifactResponse
			parseText(t, result, &artifact)
			if artifact.ArtifactID != id || artifact.Lines == nil || len(artifact.Lines) != 0 {
				t.Fatalf("unexpected live artifact: %+v", artifact)
			}
		})
	}
}

func TestGatewayTransferFiles(t *testing.T) {
	_, endpoint, cfg := fixtureMesh(t)
	gateway, err := New(endpoint.URL, cfg.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := connect(t, gateway)
	client.send(t, 1, "initialize", map[string]string{"protocolVersion": protocol.MCPVersion})
	if reply := client.receive(t, 1); reply.Error != nil {
		t.Fatal(reply.Error)
	}
	source := gatewayRepo(t)
	sub := filepath.Join(source, "sub")
	target := filepath.Join(cfg.WorkspaceRoot, "transfer")
	for _, dir := range []string{sub, target} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(dir, name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name, want string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(target, name))
		if err != nil || string(data) != want {
			t.Fatalf("%s = %d bytes, want %d bytes (%v)", name, len(data), len(want), err)
		}
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=Banyan Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = source
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("config", "core.autocrlf", "false")
	for name, data := range map[string]string{"modify.txt": "before\n", "delete.txt": "deleted\n", "old name.txt": "renamed\n", "clean.txt": "explicit\n"} {
		write(sub, name, data)
		write(target, name, data)
	}
	git("add", "sub")
	git("commit", "-m", "transfer baseline")
	write(sub, "modify.txt", "after\n")
	write(sub, "untracked.txt", "untracked\n")
	write(sub, "added.txt", "staged new\n")
	write(source, "sibling.txt", "outside source_dir\n")
	git("add", "sub/added.txt")
	git("rm", "sub/delete.txt")
	git("mv", "sub/old name.txt", "sub/new name.txt")
	head := git("rev-parse", "HEAD")
	git("update-index", "--add", "--cacheinfo", "160000,"+head+",sub/submodule")
	t.Setenv("GIT_DIR", filepath.Join(source, "wrong"))
	t.Setenv("GIT_CONFIG_COUNT", "invalid")
	var job protocol.JobRecord
	parseText(t, client.call(t, 2, "transfer_files", map[string]any{
		"target_dir": "transfer", "source_dir": sub, "git_dirty": true, "paths": []string{"modify.txt"},
		"target_node": cfg.NodeID, "os": runtime.GOOS, "require_caps": []string{"shell"},
	}), &job)
	if job.Transfer == nil || !slices.Equal(job.Transfer.Warnings, []string{`Skipped non-regular Git path "submodule"`}) {
		t.Fatalf("Git dirty transfer: %+v", job.Transfer)
	}
	for name, data := range map[string]string{"modify.txt": "after\n", "new name.txt": "renamed\n", "added.txt": "staged new\n", "untracked.txt": "untracked\n"} {
		read(name, data)
	}
	for _, name := range []string{"delete.txt", "old name.txt", "sibling.txt", "submodule"} {
		if _, err := os.Lstat(filepath.Join(target, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s should be missing: %v", name, err)
		}
	}
	var persisted protocol.JobRecord
	api(t, endpoint, cfg.Token, http.MethodGet, "/api/jobs/"+job.JobID, nil, false, &persisted)
	if persisted.Request.Kind != protocol.TransferFilesJob || persisted.Request.Payload != nil ||
		persisted.Request.Selector.OS != runtime.GOOS || !slices.Equal(persisted.Request.Selector.RequireCaps, []string{"shell"}) {
		t.Fatalf("transfer job record: %+v", persisted.Request)
	}

	if err := os.Remove(filepath.Join(target, "clean.txt")); err != nil {
		t.Fatal(err)
	}
	parseText(t, client.call(t, 3, "transfer_files", map[string]any{
		"target_dir": target, "source_dir": sub, "paths": []string{"clean.txt", "clean.txt"}, "async": true,
	}), &job)
	parseText(t, client.call(t, 4, "job_inspect", map[string]any{"job_id": job.JobID, "wait_sec": 10}), &job)
	if job.Transfer == nil || len(job.Transfer.Files) != 1 {
		t.Fatalf("explicit paths: %+v", job.Transfer)
	}
	read("clean.txt", "explicit\n")

	large := strings.Repeat("x", (4<<20)+1)
	parseText(t, client.call(t, 5, "transfer_files", map[string]any{
		"target_dir": target, "files": []protocol.TransferFile{
			{Path: "large", Data: large}, {Path: "binary", Encoding: "base64", Data: "AP8="}, {Path: "clean.txt", Delete: true},
		},
	}), &job)
	read("large", large)
	read("binary", "\x00\xff")
	if _, err := os.Lstat(filepath.Join(target, "clean.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted inline file: %v", err)
	}
	patch := "--- a/modify.txt\n+++ b/modify.txt\n@@ -1 +1 @@\n-after\n+patched\n"
	var preview protocol.JobResult
	parseText(t, client.call(t, 6, "transfer_files", map[string]any{"target_dir": target, "patch": patch, "dry_run": true}), &preview)
	if transfer := preview.Transfer; transfer == nil || !transfer.DryRun || transfer.PatchApplied ||
		len(transfer.Files) != 1 || transfer.Files[0].Action != "would_patch" {
		t.Fatalf("patch preview: %+v", preview.Transfer)
	}
	read("modify.txt", "after\n")
	preview = protocol.JobResult{}
	parseText(t, client.call(t, 7, "transfer_files", map[string]any{"target_dir": target, "patch": patch}), &preview)
	if preview.Transfer == nil || !preview.Transfer.PatchApplied {
		t.Fatalf("patch result: %+v", preview.Transfer)
	}
	read("modify.txt", "patched\n")
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"target_dir": t.TempDir(), "files": []protocol.TransferFile{{Path: "data"}}}, "allowed_transfer_roots"},
		{map[string]any{"target_dir": target, "files": []protocol.TransferFile{{Path: "bad", Data: "wrong", SHA256: strings.Repeat("0", 64)}}}, "HTTP 400"},
		{map[string]any{"target_dir": target, "patch": patch, "patch_sha256": strings.Repeat("0", 64)}, "SHA-256"},
		{map[string]any{"target_dir": target, "patch": patch, "files": []protocol.TransferFile{{Path: "data"}}}, "cannot be combined"},
		{map[string]any{"target_dir": target, "source_dir": sub, "paths": []string{"."}}, "invalid transfer path"},
	} {
		if result := client.call(t, 8, "transfer_files", tc.args); !result.IsError || !strings.Contains(result.Content[0].Text, tc.want) {
			t.Fatalf("transfer arguments %v returned %+v", tc.args, result)
		}
	}
	if result := client.call(t, 9, "job_inspect", map[string]any{"job_id": job.JobID, "tail": true}); !result.IsError ||
		!strings.Contains(result.Content[0].Text, "job has no artifact_id") {
		t.Fatalf("tail for a transfer job: %+v", result)
	}
}

func TestInspectRejectsOversizedRawArtifact(t *testing.T) {
	for _, withLength := range []bool{true, false} {
		t.Run(strconv.FormatBool(withLength), func(t *testing.T) {
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/artifacts/worker/capture/raw" || r.Header.Get("Authorization") != "Bearer fixture" {
					t.Errorf("unexpected raw request %q or missing authorization", r.URL.Path)
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "image/png")
				if withLength {
					w.Header().Set("Content-Length", strconv.Itoa(logclean.MaxRawArtifactBytes+1))
					return
				}
				w.(http.Flusher).Flush()
				chunk := make([]byte, 64<<10)
				for sent := 0; sent <= logclean.MaxRawArtifactBytes; sent += len(chunk) {
					if _, err := w.Write(chunk); err != nil {
						return
					}
				}
			}))
			defer hub.Close()
			server, err := New(hub.URL, "fixture", nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = server.inspect(t.Context(), json.RawMessage(`{"artifact_id":"capture","node_id":"worker","raw":true}`))
			if err == nil || !strings.Contains(err.Error(), "raw artifact exceeds the size limit") {
				t.Fatalf("oversized raw artifact: %v", err)
			}
		})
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
	cfg.MaxImageBytes = 64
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
			name := "emit"
			if override, err := os.ReadFile(filepath.Join(dir, "gateway-tool-name")); err == nil {
				name = string(override)
			}
			result = map[string]any{"tools": []protocol.MCPTool{{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`)}}}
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
			content := []protocol.MCPContent{
				{Type: "text", Text: text}, {Type: "image", MIMEType: "image/png", Data: "aW1n"},
			}
			if params.Args["spill_image"] == "yes" {
				content = append(content, protocol.MCPContent{Type: "image", MIMEType: "image/png", Data: gatewayArtifactPNG})
			}
			result = map[string]any{"content": content}
		}
		raw, _ := json.Marshal(result)
		if err := enc.Encode(protocol.RPCMessage{JSONRPC: "2.0", ID: request.ID, Result: raw}); err != nil {
			os.Exit(2)
		}
	}
	os.Exit(0)
}

func TestGatewayCommandHelper(t *testing.T) {
	switch os.Getenv("BANYAN_GATEWAY_CMD") {
	case "fail":
		fmt.Println("error: pipeline fixture")
		os.Exit(8)
	case "count-stdin":
		count, err := io.Copy(io.Discard, os.Stdin)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Println("stdin bytes:", count)
	case "gated", "live":
		if os.Getenv("BANYAN_GATEWAY_CMD") == "live" {
			fmt.Println("live log marker")
		}
		for {
			if _, err := os.Stat(os.Getenv("BANYAN_GATEWAY_GATE")); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	fmt.Println("gateway command ran")
}

func TestMain(m *testing.M) {
	if len(os.Args) > 2 && os.Args[1] == "exec" && os.Getenv("BANYAN_GATEWAY_CODEX") == "1" {
		prompt := os.Args[len(os.Args)-1]
		want := map[string][]string{
			"mock Codex change\nDetails for Codex": {"exec", "-s", "workspace-write", prompt},
			"mock read-only":                       {"exec", "-s", "read-only", "--mock-option", "fixture", prompt},
			"mock sandbox override":                {"exec", "--sandbox=danger-full-access", prompt},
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
