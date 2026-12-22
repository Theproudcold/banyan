package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
)

func managementClient(t *testing.T, url, token string) (*Server, pipeClient) {
	t.Helper()
	s, err := New(url, token, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := connect(t, s)
	c.send(t, 1, "initialize", map[string]string{"protocolVersion": protocol.MCPVersion})
	if r := c.receive(t, 1); r.Error != nil {
		t.Fatal(r.Error)
	}
	return s, c
}

func TestManagementWorker(t *testing.T) {
	mesh, endpoint, cfg := fixtureMesh(t)
	if _, err := mesh.IssueWorkerToken("revocable"); err != nil {
		t.Fatal(err)
	}
	_, c := managementClient(t, endpoint.URL, cfg.Token)
	for i, tc := range []struct{ name, args, want string }{
		{"node_manage", `{"action":"pause","node_id":"local-runner","confirm":true}`, `"paused":true`},
		{"node_manage", `{"action":"resume","node_id":"local-runner","confirm":true}`, `"paused":false`},
		{"node_manage", `{"action":"drain","global":true,"confirm":true}`, `"draining":true`},
		{"node_manage", `{"action":"undrain","global":true,"confirm":true}`, `"global_paused":false`},
		{"node_manage", `{"action":"pair","ttl_sec":30,"confirm":true}`, `"scope":"worker"`},
		{"node_manage", `{"action":"remove","node_id":"revocable","confirm":true}`, `"ok":true`},
		{"config_manage", `{"action":"update","node_id":"local-runner","settings":{"max_concurrent_jobs":4},"confirm":true}`, `"changed":true`},
		{"config_manage", `{"action":"get","node_id":"local-runner"}`, `"max_concurrent_jobs":4`},
		{"plugin_manage", `{"action":"install","plugin":"my-test","node_id":"local-runner","settings":{"command":"example"},"confirm":true}`, `"changed":true`},
		{"plugin_manage", `{"action":"update","plugin":"my-test","node_id":"local-runner","settings":{"timeout_sec":60},"confirm":true}`, `"changed":true`},
		{"plugin_manage", `{"action":"disable","plugin":"my-test","node_id":"local-runner","confirm":true}`, `"changed":true`},
		{"plugin_manage", `{"action":"enable","plugin":"my-test","node_id":"local-runner","confirm":true}`, `"changed":true`},
		{"plugin_manage", `{"action":"list","node_id":"local-runner"}`, `"name":"my-test"`},
		{"plugin_manage", `{"action":"uninstall","plugin":"my-test","node_id":"local-runner","confirm":true}`, `"changed":true`},
		{"host_manage", `{"action":"add","host_id":"build","settings":{"host":"build.invalid","user":"runner","port":2222},"confirm":true}`, `"port":2222`},
		{"host_manage", `{"action":"update","host_id":"build","settings":{"name":"Build box"},"confirm":true}`, `"name":"Build box"`},
		{"host_manage", `{"action":"get","host_id":"build"}`, `"port":2222`},
		{"host_manage", `{"action":"remove","host_id":"build","confirm":true}`, `"ok":true`},
		{"system_manage", `{"action":"status"}`, `"version":`},
	} {
		r := c.call(t, i+2, tc.name, json.RawMessage(tc.args))
		if r.IsError || !strings.Contains(r.Content[0].Text, tc.want) {
			t.Fatalf("%s %s: %s", tc.name, tc.args, r.Content[0].Text)
		}
	}
}

func TestManagementSettings(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "private-hub-token", t.TempDir()
	cfg.Offload.Categories.Docker = "local"
	mesh, err := hub.New(cfg, hub.WithManagement(func(edit func(*hub.Settings) error) (hub.Settings, error) {
		next := hub.SettingsFrom(cfg)
		if edit != nil {
			if err := edit(&next); err != nil {
				return next, err
			}
			next.Apply(&cfg)
		}
		return next, nil
	}, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	endpoint := httptest.NewServer(mesh)
	defer endpoint.Close()
	gateway, c := managementClient(t, endpoint.URL, cfg.Token)
	for i, tc := range []struct{ name, args, want string }{
		{"config_manage", `{"action":"update","settings":{"job_retention_days":20,"watchdog":{"enabled":false}},"confirm":true}`, `"restart_required":true`},
		{"policy_manage", `{"action":"update","settings":{"default_strategy":"least_loaded","custom_rules":"example"},"confirm":true}`, `"docker":"local"`},
		{"policy_manage", `{"action":"get"}`, `"default_strategy":"least_loaded"`},
		{"config_manage", `{"action":"get"}`, `"job_retention_days":20`},
		{"policy_manage", `{"action":"reset","confirm":true}`, `"default_strategy":"auto"`},
	} {
		r := c.call(t, i+2, tc.name, json.RawMessage(tc.args))
		if r.IsError || !strings.Contains(r.Content[0].Text, tc.want) || strings.Contains(r.Content[0].Text, cfg.Token) {
			t.Fatal(tc.name, r.Content[0].Text)
		}
		gateway.mu.Lock()
		active := gateway.offload
		gateway.mu.Unlock()
		if i == 1 && active.DefaultStrategy != "least_loaded" || i == 4 && active.CustomRules != "" {
			t.Fatal(active)
		}
	}
}

func TestManagementGuards(t *testing.T) {
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request to %s", r.URL)
	}))
	defer endpoint.Close()
	for _, tc := range []struct{ access, name, args string }{
		{"read", "run_command", `{"command":"ignored"}`},
		{"read", "cluster_status", `{"refresh":true}`},
		{"execute", "node_manage", `{"action":"pause","global":true,"confirm":true}`},
		{"admin", "node_manage", `{"action":"remove","node_id":"foo"}`},
		{"admin", "node_manage", `{"action":"stop","confirm":true}`},
		{"admin", "node_manage", `{"action":"stop","node_id":"","confirm":true}`},
		{"admin", "system_manage", `{"action":"restart","node_id":"wrong","confirm":true}`},
		{"admin", "config_manage", `{"action":"update","node_id":"","settings":{"max_stored_jobs":1},"confirm":true}`},
		{"admin", "node_manage", `{"action":"pause","node_id":"one","global":true,"confirm":true}`},
		{"admin", "node_manage", `{"action":"remove","node_id":"..","confirm":true}`},
		{"admin", "host_manage", `{"action":"add","host_id":"a","settings":{"host":"b","password":"secret"},"confirm":true}`},
		{"admin", "policy_manage", `{"action":"update","settings":{"mode":"bad"},"confirm":true}`},
		{"admin", "config_manage", `{"action":"update","settings":{"token":"secret"},"confirm":true}`},
		{"admin", "system_manage", `{"action":"upgrade","confirm":true}`},
	} {
		t.Setenv("BANYAN_MCP_ACCESS", tc.access)
		s, err := New(endpoint.URL, "test", nil)
		if err != nil {
			t.Fatal(err)
		}
		r := s.call(t.Context(), toolInvocation{Name: tc.name, Arguments: json.RawMessage(tc.args)})
		if !r.IsError {
			t.Fatal(tc)
		}
		for _, item := range s.catalog() {
			if item.Name == "host_manage" && strings.Contains(string(item.InputSchema), `"remove"`) != (tc.access == "admin") {
				t.Fatal(tc.access)
			}
		}
	}
}

func TestManagementTrustAndRedaction(t *testing.T) {
	mutations := 0
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" || r.Header.Get("X-Banyan-Origin") != "mcp" {
			t.Error("missing auth/origin")
		}
		if r.URL.Path == "/api/ssh-hosts/test" {
			_, _ = w.Write([]byte(`{"host_key_fingerprint":"SHA256:verified","host_key_authorized":"probe-key"}`))
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["trust_host_key"] != true || body["host_key_authorized"] != "probe-key" {
			t.Error("expected verified key")
		}
		mutations++
		_, _ = w.Write([]byte(`{"config":{"id":"a","secret_ref":"never-return"},"recent_stderr":["never-return"]}`))
	}))
	defer endpoint.Close()
	s, err := New(endpoint.URL, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, fp := range []string{"wrong", "verified"} {
		r := s.call(t.Context(), toolInvocation{Name: "host_manage", Arguments: json.RawMessage(`{"action":"add","host_id":"a","confirm":true,"fingerprint":"SHA256:` + fp + `","settings":{"host":"build.invalid"}}`)})
		if r.IsError != (fp == "wrong") || strings.Contains(r.Content[0].Text, "never-return") {
			t.Fatal(r)
		}
	}
	if mutations != 1 {
		t.Fatal(mutations)
	}
}
