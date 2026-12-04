package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/sshhost"
	"golang.org/x/crypto/ssh"
)

const (
	sshCLIToken  = "ssh-cli-token"
	sshCLIMirror = "https://configured.example/banyan"
)

func sshCLIServer(t *testing.T) *hub.Hub {
	t.Helper()
	mesh, err := hub.New(config.Config{
		DataDir: t.TempDir(), Token: sshCLIToken, SSHBinaryMirrorURL: sshCLIMirror,
		SSHHosts: []config.SSHHostConfig{{ID: "declared", Host: "declared.example"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mesh.Close)
	return mesh
}

func sshCLIEnv(t *testing.T, server *httptest.Server) {
	t.Helper()
	t.Setenv("BANYAN_HUB_URL", server.URL)
	t.Setenv("BANYAN_TOKEN", sshCLIToken)
	t.Setenv("BANYAN_TLS_CA", "")
}

func runSSHCLI(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	err := runSSH(t.Context(), args, strings.NewReader(stdin), &out, &stderr)
	return out.String(), err
}

func expectSSHCLI(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	out, err := runSSHCLI(t, stdin, args...)
	if err != nil {
		t.Fatalf("ssh %v: %v; output %s", args, err, out)
	}
	return out
}

func sshDecode[T any](t *testing.T, out string) T {
	t.Helper()
	var value T
	if err := json.Unmarshal([]byte(out), &value); err != nil {
		t.Fatalf("output %q is not JSON: %v", out, err)
	}
	return value
}

func TestSSHCLIListSettingsAndAliases(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.Mkdir(sshDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "config"),
		[]byte("Host cloud-alias\n  HostName cloud.example\n  User cloud\n  Port 2222\n"), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(sshCLIServer(t))
	t.Cleanup(server.Close)
	sshCLIEnv(t, server)
	for _, marker := range []string{"ID", "Name", "Target", "Mode", "State", "Online", "Remote", "Mirror/Error", "declared.example:22", sshCLIMirror} {
		if out := expectSSHCLI(t, "", "list"); !strings.Contains(out, marker) {
			t.Errorf("list missing %q in %s", marker, out)
		}
	}
	list := sshDecode[sshHostList](t, expectSSHCLI(t, "", "list", "--json"))
	if len(list.Hosts) != 1 || list.Hosts[0].Config.ID != "declared" || list.Settings.EffectiveBinaryMirrorURL != sshCLIMirror {
		t.Fatalf("list: %+v", list)
	}
	const mirror = "https://mirror.example/bin"
	for _, tc := range []struct {
		flags               []string
		override, effective string
	}{
		{nil, "", sshCLIMirror},
		{[]string{"--default-mirror", mirror}, mirror, mirror},
		{nil, mirror, mirror},
		{[]string{"--clear-mirror"}, "", sshCLIMirror},
	} {
		args := append([]string{"settings", "--json"}, tc.flags...)
		got := sshDecode[sshhost.Settings](t, expectSSHCLI(t, "", args...))
		if got.DefaultBinaryMirrorURL != tc.override || got.EffectiveBinaryMirrorURL != tc.effective || got.SecretBackend == "" {
			t.Errorf("settings %v: %+v", tc.flags, got)
		}
	}
	out := expectSSHCLI(t, "", "ssh-config")
	if !strings.Contains(out, "cloud-alias") || !strings.Contains(out, "cloud@cloud.example:2222") {
		t.Fatalf("aliases: %s", out)
	}
	aliasJSON := expectSSHCLI(t, "", "ssh-config", "--json")
	if !strings.Contains(aliasJSON, `"alias":"cloud-alias"`) {
		t.Fatalf("alias JSON: %s", aliasJSON)
	}
}

func TestSSHCLIAddUpdateAndLifecycle(t *testing.T) {
	mesh := sshCLIServer(t)
	var cleanupRequested atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && r.URL.Query().Get("cleanup_remote") == "true" {
			cleanupRequested.Store(true)
		}
		mesh.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	sshCLIEnv(t, server)
	const password = "  stdin-secret  "
	add := expectSSHCLI(t, password+"\r\n", "add", "--id", "cloud", "--name", "Worker", "--host", "127.0.0.1",
		"--port", "1", "--user", "operator", "--auth", "password", "--password-stdin", "--connect=false",
		"--workspace-root", "/srv/work", "--allowed-transfer-root", "/first", "--allowed-transfer-root", "/second",
		"--cap", "cpu", "--cap", "gpu", "--binary-mirror", "https://host.example/bin", "--json")
	if strings.Contains(add, password) || strings.Contains(add, `"password":`) {
		t.Fatal("add exposed a credential")
	}
	view := sshDecode[sshhost.HostView](t, add)
	if !view.HasSecret || !view.Config.AutoConnect || view.State != sshhost.Disconnected ||
		len(view.Config.AllowedTransferRoots) != 2 || len(view.Config.Capabilities) != 2 {
		t.Fatalf("created host: %+v", view)
	}
	update := expectSSHCLI(t, "", "update", "--json", "cloud", "--name", "Renamed", "--auto-connect=false", "--cap", "new")
	view = sshDecode[sshhost.HostView](t, update)
	if !view.HasSecret || view.Config.AutoConnect || view.Config.Name != "Renamed" || view.Config.Host != "127.0.0.1" ||
		view.Config.Port != 1 || view.Config.User != "operator" || view.Config.WorkspaceRoot != "/srv/work" ||
		view.Config.BinaryMirrorURL != "https://host.example/bin" || len(view.Config.AllowedTransferRoots) != 2 ||
		strings.Join(view.Config.Capabilities, ",") != "new" {
		t.Fatalf("update lost or overwrote fields: %+v", view)
	}
	view = sshDecode[sshhost.HostView](t, expectSSHCLI(t, "", "update", "cloud", "--clear-secret", "--cap=", "--json"))
	if view.HasSecret || len(view.Config.Capabilities) != 0 {
		t.Fatalf("clear flags not applied: %+v", view)
	}
	for _, action := range []string{"connect", "disconnect", "redeploy", "disconnect"} {
		if got := expectSSHCLI(t, "", action, "cloud", "--json"); strings.TrimSpace(got) != "null" {
			t.Fatalf("%s returned %q", action, got)
		}
	}
	expectSSHCLI(t, "", "remove", "cloud")
	if _, err := runSSHCLI(t, "", "remove", "cloud", "--cleanup-remote"); err == nil || !strings.Contains(err.Error(), "404") || !cleanupRequested.Load() {
		t.Fatalf("cleanup flag or missing-host error: %v (sent %t)", err, cleanupRequested.Load())
	}
}

func TestSSHCLITrustAndFailedProbe(t *testing.T) {
	mesh := sshCLIServer(t)
	public, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := ssh.FingerprintSHA256(key)
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/ssh-hosts/test" {
			var req sshhost.TestRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode test request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.Host != "" {
				probes.Add(1)
				result := sshhost.TestResult{HostKeyType: key.Type(), HostKeyFingerprint: fingerprint,
					HostKeyAuthorized: string(ssh.MarshalAuthorizedKey(key)), HostKeyStatus: "untrusted", Error: "trust required"}
				switch req.Host {
				case "mismatch.example":
					result.HostKeyStatus, result.Error = "mismatch", "different key"
				case "trusted.example":
					result = sshhost.TestResult{OK: true, HostKeyStatus: "trusted", HostKeyFingerprint: fingerprint,
						RemoteOS: "linux", RemoteArch: "amd64", RemoteVersion: "v1.2.3", RemoteTools: []string{"tar"}, SystemdUserOK: true}
				}
				if err := json.NewEncoder(w).Encode(result); err != nil {
					t.Errorf("encode test response: %v", err)
				}
				return
			}
			// Ask the Hub to handle a saved host ID.
			raw, _ := json.Marshal(req)
			r.Body = http.NoBody
			r = httptest.NewRequestWithContext(r.Context(), r.Method, r.URL.Path, bytes.NewReader(raw))
			r.Header.Set("Authorization", "Bearer "+sshCLIToken)
		}
		mesh.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	sshCLIEnv(t, server)
	out := expectSSHCLI(t, "", "test", "--host", "trusted.example")
	for _, part := range []string{"OK: true", fingerprint, "linux", "amd64", "v1.2.3", "tar", "Systemd user service: true"} {
		if !strings.Contains(out, part) {
			t.Errorf("test output missing %q: %s", part, out)
		}
	}
	out, err = runSSHCLI(t, "", "test", "--host", "untrusted.example")
	if err == nil || !strings.Contains(out, "TOFU") || !strings.Contains(out, fingerprint) {
		t.Fatalf("untrusted test: %s, %v", out, err)
	}
	out, err = runSSHCLI(t, "", "test", "--host", "mismatch.example")
	if err == nil || !strings.Contains(out, "WARNING") || !strings.Contains(out, fingerprint) {
		t.Fatalf("mismatch test: %s, %v", out, err)
	}
	out, err = runSSHCLI(t, "", "test", "--id", "missing", "--json")
	if err == nil || sshDecode[sshhost.TestResult](t, out).Error != sshhost.ErrNotFound.Error() {
		t.Fatalf("failed JSON test: %s, %v", out, err)
	}
	t.Setenv("BANYAN_TEST_SSH_PASSWORD", "env-credential")
	created := sshDecode[sshhost.HostView](t, expectSSHCLI(t, "", "add", "--id", "cloud", "--host", "untrusted.example",
		"--auth", "password", "--password-env", "BANYAN_TEST_SSH_PASSWORD", "--trust-host-key", "--connect=false", "--json"))
	if created.Config.HostKeyFingerprint != fingerprint || !created.HasSecret {
		t.Fatalf("TOFU add: %+v", created)
	}
	_, err = runSSHCLI(t, "", "add", "--id", "bad", "--host", "mismatch.example", "--trust-host-key", "--connect=false")
	if err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("TOFU mismatch add: %v", err)
	}
	list := sshDecode[sshHostList](t, expectSSHCLI(t, "", "list", "--json"))
	if len(list.Hosts) != 2 || probes.Load() != 5 {
		t.Fatalf("unexpected mutations or probes: %v, %d", list.Hosts, probes.Load())
	}
}

func TestSSHCLIConfigTLSAndErrors(t *testing.T) {
	server := httptest.NewTLSServer(sshCLIServer(t))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BANYAN_HUB_URL", "")
	t.Setenv("BANYAN_TOKEN", "")
	t.Setenv("BANYAN_TLS_CA", ca)
	cfg := config.Defaults()
	cfg.HubURL, cfg.Token = strings.Replace(server.URL, "https:", "wss:", 1)+"/ws/worker", sshCLIToken
	path := filepath.Join(dir, defaultConfig)
	if err := cfg.SaveNew(path); err != nil {
		t.Fatal(err)
	}
	expectSSHCLI(t, "", "list", "--config", path)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"list"}, "requires a hub bearer token"},
		{[]string{"list", "--config", path, "--token", "wrong"}, "401"},
		{[]string{"list", "--config", path, "--tls-ca", ca + ".missing"}, "ca.pem.missing"},
		{[]string{"unknown"}, "unknown SSH action"},
		{[]string{"connect"}, "requires a host ID"},
		{[]string{"update", "missing", "--config", path}, "not found"},
		{[]string{"update", "declared", "--config", path, "--name", "changed"}, "409"},
		{[]string{"settings", "--config", path, "--default-mirror", "file:///a"}, "400"},
		{[]string{"settings", "--config", path, "--default-mirror", "https://example.test/bin", "--clear-mirror"}, "mutually exclusive"},
		{[]string{"add", "--config", path, "--id", "cloud", "--password-stdin"}, "stdin is empty"},
	} {
		if _, err := runSSHCLI(t, "", tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("ssh %v: error %v, want %q", tc.args, err, tc.want)
		}
	}
}
