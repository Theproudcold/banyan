package hub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"banyan/internal/config"
	"banyan/internal/sshconn"
	"banyan/internal/sshhost"
)

func TestSSHHostHTTPAPI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "config"), []byte("Host cloud-alias\n  HostName cloud.example\n  User cloud\n  Port 2222\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		DataDir: t.TempDir(), Token: "admin-ssh-test",
		WorkerTokens:       map[string]string{"worker": "worker-ssh-test"},
		SSHBinaryMirrorURL: "https://config.example/banyan",
		SSHHosts:           []config.SSHHostConfig{{ID: "declared", Host: "declared.example"}},
	}
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	const prefix = "/api/ssh-hosts"
	const password = "this-password-must-stay-private"
	const passphrase = "this-passphrase-must-stay-private"
	call := func(token, method, url, body string, status int, result any) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res := httptest.NewRecorder()
		mesh.ServeHTTP(res, req)
		raw := res.Body.String()
		if strings.Contains(raw, password) || strings.Contains(raw, passphrase) ||
			strings.Contains(raw, `"password":`) || strings.Contains(raw, `"passphrase":`) {
			t.Fatal("SSH API leaked plaintext credentials")
		}
		if res.Code != status {
			t.Fatalf("%s %s = %d, want %d: %s", method, url, res.Code, status, raw)
		}
		if result != nil {
			if err := json.Unmarshal(res.Body.Bytes(), result); err != nil {
				t.Fatalf("decode %s: %v", raw, err)
			}
		}
	}

	for _, endpoint := range []struct{ method, suffix string }{
		{"GET", ""}, {"GET", "/settings"}, {"PUT", "/settings"}, {"GET", "/ssh-config"},
		{"POST", "/test"}, {"POST", ""}, {"PUT", "/cloud"}, {"DELETE", "/cloud"},
		{"POST", "/cloud/connect"}, {"POST", "/cloud/disconnect"}, {"POST", "/cloud/redeploy"},
	} {
		call("", endpoint.method, prefix+endpoint.suffix, "", http.StatusUnauthorized, nil)
	}
	call("worker-ssh-test", "GET", prefix, "", http.StatusUnauthorized, nil)
	var sshConfig struct {
		Entries []sshconn.SSHConfigEntry `json:"entries"`
	}
	call(cfg.Token, "GET", prefix+"/ssh-config", "", http.StatusOK, &sshConfig)
	if len(sshConfig.Entries) != 1 || sshConfig.Entries[0].Alias != "cloud-alias" || sshConfig.Entries[0].Port != 2222 {
		t.Fatalf("unexpected SSH config entries: %+v", sshConfig.Entries)
	}

	var settings sshhost.Settings
	call(cfg.Token, "GET", prefix+"/settings", "", http.StatusOK, &settings)
	if settings.DefaultBinaryMirrorURL != "" || settings.EffectiveBinaryMirrorURL != cfg.SSHBinaryMirrorURL || settings.SecretBackend == "" {
		t.Fatalf("unexpected initial settings: %+v", settings)
	}
	call(cfg.Token, "PUT", prefix+"/settings", `{"default_binary_mirror_url":"file:///binary"}`, http.StatusBadRequest, nil)
	call(cfg.Token, "PUT", prefix+"/settings", `{"default_binary_mirror_url":"https://mirror.example/banyan"}`, http.StatusOK, &settings)
	if settings.DefaultBinaryMirrorURL != "https://mirror.example/banyan" || settings.EffectiveBinaryMirrorURL != settings.DefaultBinaryMirrorURL {
		t.Fatalf("unexpected updated settings: %+v", settings)
	}

	var host sshhost.HostView
	create := `{"id":"cloud","name":"Cloud worker","host":"cloud.example","auth_type":"password","password":"` + password + `","passphrase":"` + passphrase + `"}`
	call(cfg.Token, "POST", prefix, create, http.StatusCreated, &host)
	if !host.HasSecret || host.Source != "managed" || host.Config.Mode != "stdio" || host.State != sshhost.Disconnected {
		t.Fatalf("unexpected created host: %+v", host)
	}
	call(cfg.Token, "POST", prefix, create, http.StatusConflict, nil)
	call(cfg.Token, "POST", prefix, `{"id":"../bad","host":"cloud.example"}`, http.StatusBadRequest, nil)
	call(cfg.Token, "PUT", prefix+"/declared", `{"host":"other.example"}`, http.StatusConflict, nil)
	call(cfg.Token, "DELETE", prefix+"/declared", "", http.StatusConflict, nil)
	call(cfg.Token, "PUT", prefix+"/cloud", `{"id":"cloud","name":"Renamed","host":"cloud.example","auth_type":"password"}`, http.StatusOK, &host)
	if host.Config.Name != "Renamed" || !host.HasSecret {
		t.Fatalf("update lost name or credentials: %+v", host)
	}

	var list struct {
		Hosts    []sshhost.HostView `json:"hosts"`
		Settings sshhost.Settings   `json:"settings"`
	}
	call(cfg.Token, "GET", prefix, "", http.StatusOK, &list)
	if len(list.Hosts) != 2 || list.Hosts[0].Config.ID != "cloud" || list.Hosts[1].Source != "config" || list.Settings != settings {
		t.Fatalf("unexpected host list: %+v", list)
	}
	var probe sshhost.TestResult
	call(cfg.Token, "POST", prefix+"/test", `{"host_id":"missing","password":"`+password+`"}`, http.StatusOK, &probe)
	if probe.OK || probe.Error != sshhost.ErrNotFound.Error() {
		t.Fatalf("unexpected test result: %+v", probe)
	}
	call(cfg.Token, "POST", prefix+"/test", `{"auth_type":"password","password":"`+password+`"}`, http.StatusOK, &probe)
	if probe.OK || !strings.Contains(probe.Error, "host or ssh_config_alias is required") {
		t.Fatalf("unexpected inline test result: %+v", probe)
	}
	call(cfg.Token, "POST", prefix+"/test", `{`, http.StatusBadRequest, nil)
	raw, err := os.ReadFile(filepath.Join(cfg.DataDir, "ssh_hosts.json"))
	if err != nil || strings.Contains(string(raw), password) || strings.Contains(string(raw), passphrase) {
		t.Fatalf("SSH host file contains credentials or could not be read: %v", err)
	}

	mesh.Close()
	reopened, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mesh = reopened
	defer reopened.Close()
	call(cfg.Token, "GET", prefix, "", http.StatusOK, &list)
	if len(list.Hosts) != 2 || list.Hosts[0].Config.Name != "Renamed" || !list.Hosts[0].HasSecret || list.Settings != settings {
		t.Fatalf("SSH host store did not survive restart: %+v", list)
	}

	host = sshhost.HostView{}
	call(cfg.Token, "PUT", prefix+"/cloud", `{"host":"cloud.example","auth_type":"password","clear_secret":true}`, http.StatusOK, &host)
	if host.HasSecret || host.Config.SecretRef != "" {
		t.Fatalf("clear_secret did not clear the secret: %+v", host)
	}
	call(cfg.Token, "DELETE", prefix+"/cloud?cleanup_remote=false", "", http.StatusNoContent, nil)
	call(cfg.Token, "POST", prefix+"/cloud/connect", "", http.StatusNotFound, nil)
	call(cfg.Token, "PUT", prefix+"/settings", `{"default_binary_mirror_url":""}`, http.StatusOK, &settings)
	if settings.DefaultBinaryMirrorURL != "" || settings.EffectiveBinaryMirrorURL != cfg.SSHBinaryMirrorURL {
		t.Fatalf("clear mirror did not restore config default: %+v", settings)
	}
}
