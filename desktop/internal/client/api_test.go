package client

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	"banyan/internal/sshconn"
	"banyan/internal/sshhost"
)

func TestHubClientUsesCustomTLSCA(t *testing.T) {
	mesh, err := hub.New(config.Config{Token: "test-admin", DataDir: t.TempDir(), NodeName: "TLS Hub"})
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	server := httptest.NewTLSServer(mesh)
	defer server.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	api, err := NewWithTLS(strings.TrimPrefix(server.URL, "https://"), "test-admin", ca)
	if err != nil || api.Address() != server.URL {
		t.Fatalf("with-CA client: address %s, %v", server.URL, err)
	}
	if status, err := api.FetchStatus(t.Context()); err != nil || status.HubName != "TLS Hub" {
		t.Fatalf("with-CA status: %+v, %v", status, err)
	}
	if !IsBanyanHubWithTLS(t.Context(), server.URL, ca) || IsBanyanHub(t.Context(), server.URL) {
		t.Fatal("HTTPS probing did not verify the custom trust root")
	}
	if transport := api.http.Transport.(*http.Transport); transport == sharedTransport || transport.Proxy == nil ||
		sharedTransport.TLSClientConfig != nil && sharedTransport.TLSClientConfig.RootCAs != nil {
		t.Fatal("custom trust roots must use a private transport with the local proxy policy")
	}
	bad := filepath.Join(t.TempDir(), "invalid.pem")
	if err := os.WriteFile(bad, []byte("not a PEM certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{bad, bad + ".missing"} {
		if _, err := NewWithTLS(server.URL, "test-admin", path); err == nil || !strings.Contains(err.Error(), "TLS CA") {
			t.Fatalf("invalid TLS CA %q error = %v", path, err)
		}
	}
}

func TestSSHHostEndpoints(t *testing.T) {
	cfg := config.SSHHostConfig{ID: "cloud-1", Host: "cloud.example", Mode: "stdio"}
	host := sshhost.HostView{Config: cfg, State: sshhost.Disconnected}
	settings := sshhost.Settings{DefaultBinaryMirrorURL: "https://mirror.example/banyan", SecretBackend: "test"}
	entries := []sshconn.SSHConfigEntry{{Alias: "cloud", HostName: cfg.Host}}
	probe := sshhost.TestResult{HostKeyStatus: "untrusted", HostKeyFingerprint: "SHA256:sample"}
	mutation := sshhost.HostMutationRequest{SSHHostConfig: cfg, Password: "test-password", SkipConnect: true}
	probeRequest := sshhost.TestRequest{SSHHostConfig: cfg, Password: "test-password"}
	ctx := t.Context()
	tests := []struct {
		method, path, query  string
		payload, reply, want any
		status               int
		call                 func(*API) (any, error)
	}{
		{"GET", "", "", nil, SSHHostsResponse{[]sshhost.HostView{host}, settings}, SSHHostsResponse{[]sshhost.HostView{host}, settings}, 200,
			func(api *API) (any, error) { return api.SSHHosts(ctx) }},
		{"PUT", "/settings", "", map[string]string{"default_binary_mirror_url": settings.DefaultBinaryMirrorURL}, settings, settings, 200,
			func(api *API) (any, error) { return api.UpdateSSHSettings(ctx, settings.DefaultBinaryMirrorURL) }},
		{"GET", "/ssh-config", "", nil, map[string]any{"entries": entries}, entries, 200,
			func(api *API) (any, error) { return api.SSHConfigEntries(ctx) }},
		{"POST", "/test", "", probeRequest, probe, probe, 200,
			func(api *API) (any, error) { return api.TestSSHHost(ctx, probeRequest) }},
		{"POST", "", "", mutation, host, host, 201,
			func(api *API) (any, error) { return api.CreateSSHHost(ctx, mutation) }},
		{"PUT", "/cloud-1", "", mutation, host, host, 200,
			func(api *API) (any, error) { return api.UpdateSSHHost(ctx, cfg.ID, mutation) }},
		{"DELETE", "/cloud-1", "cleanup_remote=true", nil, nil, nil, 204,
			func(api *API) (any, error) { return nil, api.DeleteSSHHost(ctx, cfg.ID, true) }},
		{"DELETE", "/cloud-1", "cleanup_remote=false", nil, nil, nil, 204,
			func(api *API) (any, error) { return nil, api.DeleteSSHHost(ctx, cfg.ID, false) }},
		{"POST", "/cloud-1/connect", "", nil, nil, nil, 202,
			func(api *API) (any, error) { return nil, api.ConnectSSHHost(ctx, cfg.ID) }},
		{"POST", "/cloud-1/disconnect", "", nil, nil, nil, 204,
			func(api *API) (any, error) { return nil, api.DisconnectSSHHost(ctx, cfg.ID) }},
		{"POST", "/cloud-1/redeploy", "", nil, nil, nil, 202,
			func(api *API) (any, error) { return nil, api.RedeploySSHHost(ctx, cfg.ID) }},
	}
	for _, tc := range tests {
		t.Run(tc.method+tc.path+tc.query, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tc.method || r.URL.Path != "/hub/api/ssh-hosts"+tc.path || r.URL.RawQuery != tc.query ||
					r.Header.Get("Authorization") != "Bearer admin" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				if tc.payload != nil {
					raw, _ := json.Marshal(tc.payload)
					var got, want any
					_ = json.Unmarshal(raw, &want)
					if err := json.NewDecoder(r.Body).Decode(&got); err != nil || !reflect.DeepEqual(got, want) ||
						r.Header.Get("Content-Type") != "application/json" {
						t.Errorf("unexpected JSON payload: decode error %v", err)
					}
				}
				w.WriteHeader(tc.status)
				if tc.reply != nil {
					_ = json.NewEncoder(w).Encode(tc.reply)
				}
			}))
			defer server.Close()
			api, err := New(server.URL+"/hub", "admin")
			if err != nil {
				t.Fatal(err)
			}
			got, err := tc.call(api)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("response = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestProxyUnlessLocal(t *testing.T) {
	const (
		child      = "BANYAN_TEST_PROXY_CHILD"
		httpProxy  = "http://127.0.0.1:8888"
		httpsProxy = "http://127.0.0.1:8889"
	)
	// ProxyFromEnvironment caches its configuration for the life of the process.
	if os.Getenv(child) != "1" {
		t.Setenv(child, "1")
		t.Setenv("HTTP_PROXY", httpProxy)
		t.Setenv("HTTPS_PROXY", httpsProxy)
		t.Setenv("NO_PROXY", "")
		t.Setenv("no_proxy", "")
		t.Setenv("REQUEST_METHOD", "")
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestProxyUnlessLocal$", "-test.v")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("proxy subprocess failed: %v\n%s", err, output)
		}
		return
	}

	for _, req := range []*http.Request{nil, {}} {
		if got, err := proxyUnlessLocal(req); got != nil || err != nil {
			t.Errorf("proxy for request without a URL = %v, %v", got, err)
		}
	}
	for _, host := range []string{
		"127.0.0.1", "[::1]", "localhost", "dev.LOCALHOST.", "box.LOCAL.",
		"192.168.150.18", "10.0.0.5", "172.16.1.2", "169.254.1.2", "224.0.0.1",
		"100.64.0.1", "100.100.100.100", "[fd00::1]", "[fe80::1%25eth0]", "[::ffff:192.168.150.18]",
	} {
		for _, scheme := range []string{"http", "https"} {
			address := scheme + "://" + host + ":7788/api/status"
			req := httptest.NewRequest(http.MethodGet, address, nil)
			if got, err := proxyUnlessLocal(req); got != nil || err != nil {
				t.Errorf("proxy for %s = %v, %v, want direct connection", address, got, err)
			}
		}
	}
	for address, want := range map[string]string{
		"http://8.8.8.8:7788/api/status":            httpProxy,
		"http://hub.example.com:7788/api/status":    httpProxy,
		"https://[2001:4860::8888]:7788/api/status": httpsProxy,
		"https://hub.example.com:7788/api/status":   httpsProxy,
	} {
		req := httptest.NewRequest(http.MethodGet, address, nil)
		if got, err := proxyUnlessLocal(req); err != nil || got == nil || got.String() != want {
			t.Errorf("proxy for %s = %v, %v, want %s", address, got, err, want)
		}
	}
}

func TestNewUsesSharedProxyTransport(t *testing.T) {
	const address = "http://100.64.0.1:7788"
	api, err := New(address, "credential")
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := api.http.Transport.(*http.Transport)
	if !ok || transport != sharedTransport || transport == http.DefaultTransport || transport.Proxy == nil {
		t.Fatal("client does not use the shared proxy transport")
	}
	req := httptest.NewRequest(http.MethodGet, address+"/api/status", nil)
	if got, err := transport.Proxy(req); got != nil || err != nil {
		t.Fatalf("client proxy for %s = %v, %v, want direct connection", address, got, err)
	}
}

func TestRefreshNode(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /mesh/api/nodes/{id}/refresh", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if r.Header.Get("Authorization") != "Bearer credential" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("missing auth or JSON content type for %q", id)
		}
		var body struct {
			Deep *bool `json:"deep"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Deep == nil || *body.Deep != (id != "..") {
			t.Errorf("unexpected refresh payload for %q: %+v, %v", id, body, err)
		}
		if id == "offline" {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "设备离线"})
			return
		}
		_ = json.NewEncoder(w).Encode(protocol.NodeInfo{NodeID: id, CapabilityRev: 3,
			Agents: []protocol.AgentStatus{{Name: "claude", Status: protocol.AgentReady}}})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	api, _ := New(server.URL+"/mesh", "credential")
	for _, id := range []string{"上海 / 一号?#%", ".."} {
		node, err := api.RefreshNode(t.Context(), id, id != "..")
		if err != nil || node.NodeID != id || node.CapabilityRev != 3 || len(node.Agents) != 1 || node.Agents[0].Name != "claude" {
			t.Fatalf("refresh %q returned %+v, %v", id, node, err)
		}
	}
	if _, err := api.RefreshNode(t.Context(), " \t", true); err == nil || err.Error() != "请输入设备编号" {
		t.Fatalf("invalid ID error = %v", err)
	}
	var httpErr *HTTPError
	if _, err := api.RefreshNode(t.Context(), "offline", true); !errors.As(err, &httpErr) || httpErr.Status != http.StatusConflict {
		t.Fatalf("offline refresh error = %v", err)
	}
}

func TestNodeConfigRequests(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/mesh/api/nodes/{id}/config", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if r.Header.Get("Authorization") != "Bearer credential" {
			t.Errorf("missing auth for %q", id)
		}
		if id == "offline" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "设备已断开"})
			return
		}
		config := protocol.NodeConfigSnapshot{NodeID: id, NodeName: "副机", Writable: true}
		detail := ""
		if id == "failed" {
			detail = "保存失败 credential"
		}
		switch r.Method {
		case http.MethodGet:
			want := "1"
			if id == ".." {
				want = "0"
			}
			if r.URL.Query().Get("tools") != want {
				t.Errorf("tools for %q = %q, want %q", id, r.URL.RawQuery, want)
			}
			config.Error = detail
			_ = json.NewEncoder(w).Encode(config)
		case http.MethodPut:
			var req protocol.UpdateNodeConfigRequest
			if r.Header.Get("Content-Type") != "application/json" || r.URL.RawQuery != "" {
				t.Errorf("unexpected PUT headers or query: %v %s", r.Header, r.URL.RawQuery)
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !req.Plugins["demo"] || !req.ReplaceAgents {
				t.Errorf("unexpected update: %+v, %v", req, err)
			}
			_ = json.NewEncoder(w).Encode(protocol.UpdateNodeConfigResponse{
				NodeID: id, Config: &config, Node: &protocol.NodeInfo{NodeID: id}, Changed: true, Error: detail,
			})
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	api, _ := New(server.URL+"/mesh", "credential")
	req := protocol.UpdateNodeConfigRequest{Plugins: map[string]bool{"demo": true}, ReplaceAgents: true}
	for _, id := range []string{"上海 / 一号?#%", ".", ".."} {
		config, err := api.GetNodeConfig(t.Context(), id, id != "..")
		if err != nil || config.NodeID != id || !config.Writable {
			t.Fatalf("get %q = %+v, %v", id, config, err)
		}
		update, err := api.UpdateNodeConfig(t.Context(), id, req)
		if err != nil || update.Config == nil || update.Config.NodeID != id || !update.Changed {
			t.Fatalf("update %q = %+v, %v", id, update, err)
		}
	}
	for _, call := range []func(string) error{
		func(id string) error { _, err := api.GetNodeConfig(t.Context(), id, true); return err },
		func(id string) error { _, err := api.UpdateNodeConfig(t.Context(), id, req); return err },
	} {
		if err := call(" \t"); err == nil || err.Error() != "请输入设备编号" {
			t.Fatalf("blank ID error = %v", err)
		}
		var httpErr *HTTPError
		if err := call("offline"); !errors.As(err, &httpErr) || httpErr.Status != http.StatusServiceUnavailable ||
			!strings.Contains(err.Error(), "设备已断开") {
			t.Fatalf("offline error = %v", err)
		}
		if err := call("failed"); err == nil || err.Error() != "保存失败 ［凭据已隐藏］" {
			t.Fatalf("response body error = %v", err)
		}
	}
}

func TestRESTAgainstRealHub(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir, cfg.NodeName = "local-test-token", t.TempDir(), "工作室"
	mesh, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	server := httptest.NewServer(mesh)
	defer server.Close()
	api, err := New(strings.TrimPrefix(server.URL, "http://"), cfg.Token)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := api.SetPause(ctx, "", true); err != nil {
		t.Fatal(err)
	}
	status, err := api.FetchStatus(ctx)
	if err != nil || !status.GlobalPaused {
		t.Fatalf("pause not reflected: %+v, %v", status, err)
	}
	if err := api.SetPause(ctx, "", false); err != nil {
		t.Fatal(err)
	}
	jobs, err := api.FetchJobs(ctx, JobFilter{Limit: 30})
	if err != nil || jobs.Total != 0 || len(jobs.Items) != 0 {
		t.Fatalf("unexpected initial tasks: %+v, %v", jobs, err)
	}
	code, err := api.CreatePairCode(ctx)
	if err != nil || len(code.Code) != 6 || code.ExpiresAt.IsZero() {
		t.Fatalf("invalid pair code response: %v", err)
	}
	public, _ := New(server.URL, "")
	claim, err := public.ClaimPairCode(ctx, code.Code)
	if err != nil || claim.Token == "" || claim.Token == cfg.Token || claim.HubName != cfg.NodeName {
		t.Fatalf("claim failed: %v", err)
	}
	var httpErr *HTTPError
	if _, err := public.ClaimPairCode(ctx, code.Code); !errors.As(err, &httpErr) || httpErr.Status != 401 {
		t.Fatalf("expected a single-use code: %v", err)
	}
	if _, err := public.FetchStatus(ctx); !errors.As(err, &httpErr) || httpErr.Status != 401 {
		t.Fatalf("expected authentication to be required: %v", err)
	}
}

func TestPhase2JobsAndArtifacts(t *testing.T) {
	const id = "1234567890abcdef1234567890abcdef"
	const sessionID = "task:command"
	const node = "上海 / 一号"
	const grep = "^错误.+\\+$"
	mux := http.NewServeMux()
	check := func(w http.ResponseWriter, r *http.Request) {
		t.Helper()
		if r.Header.Get("Authorization") != "Bearer credential" {
			t.Errorf("unexpected auth on %s", r.URL.Path)
		}
	}
	job := protocol.JobRecord{JobResult: protocol.JobResult{JobID: id, Status: protocol.Running}, NodeID: node}
	mux.HandleFunc("GET /mesh/api/jobs", func(w http.ResponseWriter, r *http.Request) {
		check(w, r)
		query := r.URL.Query()
		if query.Get("node_id") != node || query.Get("status") != protocol.Running ||
			query.Get("offset") != "30" || query.Get("limit") != "10" || query.Get("session_id") != sessionID {
			t.Errorf("filter = %v", query)
		}
		w.Header().Set("X-Total-Count", "46")
		_ = json.NewEncoder(w).Encode([]protocol.JobRecord{job})
	})
	mux.HandleFunc("GET /mesh/api/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		check(w, r)
		if r.PathValue("id") != id {
			t.Errorf("job id = %q", r.PathValue("id"))
		}
		_ = json.NewEncoder(w).Encode(job)
	})
	mux.HandleFunc("POST /mesh/api/jobs/{type}", func(w http.ResponseWriter, r *http.Request) {
		check(w, r)
		if r.Header.Get("X-Banyan-Origin") != protocol.OriginDesktop || r.Header.Get("X-Banyan-Client") != "banyan-desktop" {
			t.Errorf("desktop submission metadata is missing for %s", r.URL.Path)
		}
		decode := json.NewDecoder(r.Body)
		switch r.PathValue("type") {
		case "run":
			var req protocol.JobRequest
			if err := decode.Decode(&req); err != nil || req.Command != "go" || req.Selector.TargetNode != node {
				t.Errorf("command = %+v, %v", req, err)
			}
		case "pipeline":
			var req protocol.PipelineRequest
			if err := decode.Decode(&req); err != nil || len(req.Steps) != 2 || !req.IncludeOverlay {
				t.Errorf("pipeline = %+v, %v", req, err)
			}
		case "codex":
			var req protocol.RemoteCodexRequest
			if err := decode.Decode(&req); err != nil || req.Prompt != "修复测试\n保留原有行为" || req.TimeoutSec != 600 || req.Sandbox != "read-only" {
				t.Errorf("codex = %+v, %v", req, err)
			}
		case "agent":
			var req protocol.RemoteAgentRequest
			if err := decode.Decode(&req); err != nil || req.Agent != "claude" || req.Model != "sonnet" ||
				req.Prompt != "执行测试" || req.Selector.TargetNode != node {
				t.Errorf("agent = %+v, %v", req, err)
			}
		default:
			t.Errorf("unexpected submission %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(job)
	})
	mux.HandleFunc("GET /mesh/api/artifacts/{node}/{id}", func(w http.ResponseWriter, r *http.Request) {
		check(w, r)
		artifactID := r.PathValue("id")
		expected := grep
		if artifactID == "diff" {
			expected = ""
		}
		q := r.URL.Query()
		if r.PathValue("node") != node || q.Get("offset") != "11" || q.Get("limit") != "2" || q.Get("grep") != expected {
			t.Errorf("artifact request %v %v", r.URL, q)
		}
		_ = json.NewEncoder(w).Encode(protocol.ReadArtifactResponse{
			ArtifactID: artifactID, Lines: []string{"+补丁"}, TotalLines: 42, NextOffset: 31, Truncated: true,
		})
	})
	mux.HandleFunc("GET /mesh/api/artifacts/{node}/{id}/raw", func(w http.ResponseWriter, r *http.Request) {
		check(w, r)
		switch r.PathValue("id") {
		case "raw":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("image bytes"))
		case "large":
			w.Header().Set("Content-Type", "image/png")
			w.(http.Flusher).Flush() // No Content-Length. The reader must still enforce the limit.
			_, _ = w.Write(bytes.Repeat([]byte{'x'}, (16<<20)+1))
		case "broken":
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte("short"))
		default:
			http.NotFound(w, r)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	api, _ := New(server.URL+"/mesh", "credential")
	ctx := t.Context()
	page, err := api.FetchJobs(ctx, JobFilter{NodeID: node, Status: protocol.Running, SessionID: sessionID, Offset: 30, Limit: 10})
	if err != nil || page.Total != 46 || len(page.Items) != 1 {
		t.Fatalf("jobs = %+v, %v", page, err)
	}
	checkJob := func(got protocol.JobRecord, err error) {
		t.Helper()
		if err != nil || got.JobID != id || got.NodeID != node {
			t.Fatalf("job = %+v, %v", got, err)
		}
	}
	checkJob(api.GetJob(ctx, id))
	checkJob(api.RunCommand(ctx, protocol.JobRequest{Command: "go", Selector: protocol.ScheduleSelector{TargetNode: node}}))
	checkJob(api.RunPipeline(ctx, protocol.PipelineRequest{RepoPath: "C:\\repo", IncludeOverlay: true,
		Steps: []protocol.PipelineStep{{Command: "go"}, {Command: "git"}}}))
	checkJob(api.RunCodex(ctx, protocol.RemoteCodexRequest{Prompt: "修复测试\n保留原有行为", Sandbox: "read-only", TimeoutSec: 600}))
	checkJob(api.RunAgent(ctx, protocol.RemoteAgentRequest{Agent: "claude", Model: "sonnet", Prompt: "执行测试",
		Selector: protocol.ScheduleSelector{TargetNode: node}}))
	for artifact, pattern := range map[string]string{"log": grep, "diff": ""} {
		result, err := api.ReadArtifact(ctx, node, protocol.ReadArtifactRequest{
			ArtifactID: artifact, OffsetLine: 11, LimitLines: 2, Grep: pattern,
		})
		if err != nil || result.ArtifactID != artifact || result.TotalLines != 42 ||
			result.NextOffset != 31 || !result.Truncated || len(result.Lines) != 1 {
			t.Fatalf("artifact = %+v, %v", result, err)
		}
	}
	raw, mime, err := api.ReadRawImage(ctx, node, "raw")
	if err != nil || mime != "image/png" || string(raw) != "image bytes" {
		t.Fatalf("raw image = %q, %q, %v", raw, mime, err)
	}
	for id, want := range map[string]string{"large": "16 MiB", "broken": "不完整", "gone": "已被清理"} {
		if _, _, err := api.ReadRawImage(ctx, node, id); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("raw %s error = %v", id, err)
		}
	}
}

func TestSessionEndpoints(t *testing.T) {
	const id = "new:session"
	const node = "上海 一号"
	summary := protocol.SessionSummary{SessionID: id, JobCount: 1, NodeIDs: []string{node}, Status: protocol.Running}
	job := protocol.JobRecord{JobResult: protocol.JobResult{JobID: strings.Repeat("a", 32), Status: protocol.Running}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /mesh/api/sessions", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("node_id") != node || query.Get("status") != protocol.Running ||
			query.Get("origin") != protocol.OriginMCP || query.Get("offset") != "5" || query.Get("limit") != "2" {
			t.Errorf("session filter = %v", query)
		}
		w.Header().Set("X-Total-Count", "12")
		_ = json.NewEncoder(w).Encode([]protocol.SessionSummary{summary})
	})
	mux.HandleFunc("GET /mesh/api/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != id {
			t.Errorf("session ID = %q", r.PathValue("id"))
		}
		_ = json.NewEncoder(w).Encode(protocol.SessionDetail{SessionSummary: summary, Jobs: []protocol.JobRecord{job}})
	})
	mux.HandleFunc("POST /mesh/api/sessions/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != id {
			t.Errorf("session ID = %q", r.PathValue("id"))
		}
		cancelled := job
		cancelled.Status = protocol.Cancelling
		_ = json.NewEncoder(w).Encode(protocol.CancelSessionResponse{SessionID: id, Cancelled: []protocol.JobRecord{cancelled}})
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer credential" {
			t.Errorf("missing auth on %s", r.URL.Path)
		}
		mux.ServeHTTP(w, r)
	}))
	defer server.Close()
	api, err := New(server.URL+"/mesh", "credential")
	if err != nil {
		t.Fatal(err)
	}
	page, err := api.FetchSessions(t.Context(), SessionFilter{NodeID: node, Status: protocol.Running, Origin: protocol.OriginMCP, Offset: 5, Limit: 2})
	if err != nil || page.Total != 12 || len(page.Items) != 1 || page.Items[0].SessionID != id {
		t.Fatalf("sessions = %+v, %v", page, err)
	}
	detail, err := api.GetSession(t.Context(), id)
	if err != nil || detail.SessionID != id || len(detail.Jobs) != 1 || detail.Jobs[0].JobID != job.JobID {
		t.Fatalf("session detail = %+v, %v", detail, err)
	}
	cancelled, err := api.CancelSession(t.Context(), id)
	if err != nil || cancelled.SessionID != id || len(cancelled.Cancelled) != 1 || cancelled.Cancelled[0].Status != protocol.Cancelling {
		t.Fatalf("cancelled session = %+v, %v", cancelled, err)
	}
	if _, err := api.GetSession(t.Context(), "unsafe/../id"); err == nil || err.Error() != "会话编号无效" {
		t.Fatalf("invalid ID GetSession error = %v", err)
	}
	if _, err := api.CancelSession(t.Context(), "unsafe/../id"); err == nil || err.Error() != "会话编号无效" {
		t.Fatalf("invalid ID CancelSession error = %v", err)
	}
}

type transportFunc func(*http.Request) (*http.Response, error)

func (fn transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestOperationTimeoutsAndErrorMapping(t *testing.T) {
	api, _ := New("http://localhost", "credential")
	status := 400
	var deadline time.Time
	api.http.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		deadline, _ = r.Context().Deadline()
		return &http.Response{StatusCode: status, Body: http.NoBody, Header: make(http.Header)}, nil
	})
	ctx := t.Context()
	assertTimeout := func(seconds int) {
		t.Helper()
		remaining := time.Until(deadline)
		if expected := time.Duration(seconds) * time.Second; remaining > expected || remaining < expected-time.Second {
			t.Errorf("timeout = %v, expected %v", remaining, expected)
		}
	}
	_, _ = api.FetchStatus(ctx)
	assertTimeout(5)
	_, _ = api.RunCommand(ctx, protocol.JobRequest{})
	assertTimeout(15)
	_, _ = api.RunPipeline(ctx, protocol.PipelineRequest{})
	assertTimeout(120)
	_, _ = api.RunCodex(ctx, protocol.RemoteCodexRequest{})
	assertTimeout(120)
	_, _ = api.ReadArtifact(ctx, "node", protocol.ReadArtifactRequest{ArtifactID: "log"})
	assertTimeout(20)
	_, _, _ = api.ReadRawImage(ctx, "node", "raw")
	assertTimeout(35)
	api.http.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	short, cancel := context.WithTimeout(ctx, 5*time.Millisecond)
	defer cancel()
	if _, err := api.RunCodex(short, protocol.RemoteCodexRequest{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("caller timeout = %v", err)
	}
	for _, row := range []struct {
		status int
		want   string
		detail bool
	}{
		{400, "检查填写内容", true}, {409, "刷新后重试", true}, {502, "执行设备", true},
		{401, "重新配对", false}, {429, "60 秒", false}, {503, "离线", false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(row.status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "bad regexp in credential"})
		}))
		api, _ := New(srv.URL, "credential")
		_, err := api.FetchStatus(ctx)
		srv.Close()
		var response *HTTPError
		if !errors.As(err, &response) || response.Status != row.status ||
			!strings.Contains(response.Message, row.want) || strings.Contains(response.Message, "bad regexp") != row.detail ||
			strings.Contains(response.Message, "credential") {
			t.Errorf("status %d mapped to %v", row.status, err)
		}
	}
}

func TestIsBanyanHub(t *testing.T) {
	for _, tc := range []struct {
		name, challenge, body string
		status                int
		want                  bool
	}{
		{name: "public status", status: http.StatusOK, want: true},
		{name: "Banyan challenge", status: http.StatusUnauthorized, challenge: "Bearer", body: `{"error":"valid bearer token required"}`, want: true},
		{name: "other challenge", status: http.StatusUnauthorized, challenge: "Basic", body: `{"error":"valid bearer token required"}`},
		{name: "other bearer service", status: http.StatusUnauthorized, challenge: "Bearer", body: `{"error":"invalid token"}`},
		{name: "plain text", status: http.StatusUnauthorized, challenge: "Bearer", body: "valid bearer token required"},
		{name: "redirect", status: http.StatusFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/cluster/api/status" || r.Method != http.MethodGet || r.Header.Get("Authorization") != "" {
					t.Errorf("unexpected status request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusOK)
					return
				}
				w.Header().Set("WWW-Authenticate", tc.challenge)
				w.Header().Set("Location", "/other")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			if got := IsBanyanHub(t.Context(), server.URL+"/cluster"); got != tc.want {
				t.Fatalf("IsBanyanHub = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestRequestShapeAndLeadingZero(t *testing.T) {
	const jobID = "1234567890abcdef1234567890abcdef"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cluster/api/pair/claim":
			var data map[string]string
			if r.Method != "POST" || r.Header.Get("Authorization") != "" ||
				json.NewDecoder(r.Body).Decode(&data) != nil || data["code"] != "001234" {
				t.Errorf("incorrect pairing request")
			}
			_, _ = w.Write([]byte(`{"token":"claimed"}`))
		case "/cluster/api/jobs/" + jobID + "/cancel":
			if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer secret" {
				t.Errorf("incorrect cancellation request")
			}
			_, _ = w.Write([]byte(`{"job_id":"` + jobID + `","status":"cancelling"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	api, err := New(strings.Replace(server.URL, "http:", "ws:", 1)+"/cluster/ws/worker", "secret")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.ClaimPairCode(t.Context(), "001234"); err != nil {
		t.Fatal(err)
	}
	job, err := api.CancelJob(t.Context(), jobID)
	if err != nil || job.Status != "cancelling" {
		t.Fatalf("cancel failed: %+v, %v", job, err)
	}
	if _, err := api.ClaimPairCode(t.Context(), "1234"); err == nil {
		t.Fatal("short code accepted")
	}
	if _, err := New("http://localhost:99999", ""); err == nil {
		t.Fatal("invalid port accepted")
	}
}
