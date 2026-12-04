package state

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"banyan/desktop/internal/client"
	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	"banyan/internal/sshconn"
	"banyan/internal/sshhost"
)

func newSSHTestStore(t *testing.T, mux http.Handler) *AppStore {
	t.Helper()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	api, err := client.New(server.URL, "admin")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	store := &AppStore{api: api, ctx: ctx, cancel: cancel, changes: make(chan struct{}, 1), wake: make(chan struct{}, 1)}
	t.Cleanup(store.Close)
	return store
}

func TestSSHPollWithOlderHubFallback(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(hub.Status{Nodes: []protocol.NodeInfo{{NodeID: "worker", Online: true}}})
	})
	mux.HandleFunc("GET /api/jobs", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]protocol.JobRecord{})
	})
	var supported atomic.Bool
	mux.HandleFunc("GET /api/ssh-hosts", func(w http.ResponseWriter, r *http.Request) {
		if !supported.Load() {
			http.NotFound(w, r)
			return
		}
		host := sshhost.HostView{Config: config.SSHHostConfig{ID: "cloud", Capabilities: []string{"build"}}}
		_ = json.NewEncoder(w).Encode(client.SSHHostsResponse{
			Hosts: []sshhost.HostView{host}, Settings: sshhost.Settings{SecretBackend: "test"},
		})
	})
	store := newSSHTestStore(t, mux)
	store.poll()
	if snap := store.Snapshot(); snap.Connection != Connected || len(snap.Nodes) != 1 || len(snap.SSHHosts) != 0 || snap.Notice.Error {
		t.Fatalf("old Hub poll: %+v", snap)
	}
	supported.Store(true)
	store.poll()
	snap := store.Snapshot()
	if len(snap.SSHHosts) != 1 || snap.SSHHosts[0].Config.ID != "cloud" || snap.SSHSettings.SecretBackend != "test" {
		t.Fatalf("SSH poll result: %+v, %+v", snap.SSHHosts, snap.SSHSettings)
	}
	snap.SSHHosts[0].Config.Capabilities[0] = "modified"
	if got := store.Snapshot().SSHHosts[0].Config.Capabilities[0]; got != "build" {
		t.Fatalf("snapshot shares mutable configuration: %q", got)
	}
}

func TestSSHStoreOperations(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/ssh-hosts/ssh-config", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"entries": []sshconn.SSHConfigEntry{{Alias: "cloud"}}})
	})
	mux.HandleFunc("POST /api/ssh-hosts/test", func(w http.ResponseWriter, r *http.Request) {
		var req sshhost.TestRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Host != "example.test" {
			t.Errorf("unexpected test request: %+v, %v", req, err)
		}
		_ = json.NewEncoder(w).Encode(sshhost.TestResult{HostKeyStatus: "untrusted", Error: "unknown host key"})
	})
	save := func(w http.ResponseWriter, r *http.Request) {
		var req sshhost.HostMutationRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID != "cloud" {
			t.Errorf("unexpected mutation: %+v, %v", req, err)
		}
		_ = json.NewEncoder(w).Encode(sshhost.HostView{Config: req.SSHHostConfig, State: sshhost.Disconnected})
	}
	mux.HandleFunc("POST /api/ssh-hosts", save)
	mux.HandleFunc("PUT /api/ssh-hosts/cloud", save)
	mux.HandleFunc("DELETE /api/ssh-hosts/cloud", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cleanup_remote") != "true" {
			t.Error("remote cleanup option was not forwarded")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	actions := make(chan string, 3)
	mux.HandleFunc("POST /api/ssh-hosts/cloud/{action}", func(w http.ResponseWriter, r *http.Request) {
		actions <- r.PathValue("action")
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("PUT /api/ssh-hosts/settings", func(w http.ResponseWriter, r *http.Request) {
		var settings sshhost.Settings
		_ = json.NewDecoder(r.Body).Decode(&settings)
		settings.EffectiveBinaryMirrorURL = settings.DefaultBinaryMirrorURL
		_ = json.NewEncoder(w).Encode(settings)
	})

	store := newSSHTestStore(t, mux)
	store.snap.Connection = Connected
	store.LoadSSHConfig()
	waitSnapshot(t, store, func(s AppSnapshot) bool { return len(s.SSHConfigEntries) == 1 })
	cfg := config.SSHHostConfig{ID: "cloud", Host: "example.test"}
	store.TestSSHHost(sshhost.TestRequest{SSHHostConfig: cfg})
	tested := waitSnapshot(t, store, func(s AppSnapshot) bool { return !s.SSHTestBusy && s.SSHTestResult != nil })
	if tested.SSHTestResult.HostKeyStatus != "untrusted" || tested.SSHTestError != "unknown host key" {
		t.Fatalf("test result = %+v, %q", tested.SSHTestResult, tested.SSHTestError)
	}
	store.ClearSSHTest()
	if snap := store.Snapshot(); snap.SSHTestResult != nil || snap.SSHTestError != "" {
		t.Fatal("test result was not cleared")
	}
	saved := make(chan struct{})
	store.SaveSSHHost("", sshhost.HostMutationRequest{SSHHostConfig: cfg}, func() { close(saved) })
	waitSnapshot(t, store, func(s AppSnapshot) bool { return !s.SSHBusy && len(s.SSHHosts) == 1 })
	select {
	case <-saved:
	case <-time.After(5 * time.Second):
		t.Fatal("save callback was not called")
	}
	cfg.Name = "Builder"
	store.SaveSSHHost(cfg.ID, sshhost.HostMutationRequest{SSHHostConfig: cfg}, nil)
	waitSnapshot(t, store, func(s AppSnapshot) bool {
		return !s.SSHBusy && len(s.SSHHosts) == 1 && s.SSHHosts[0].Config.Name == cfg.Name
	})
	for _, action := range []struct {
		name string
		run  func(string)
	}{
		{"connect", store.ConnectSSHHost},
		{"disconnect", store.DisconnectSSHHost},
		{"redeploy", store.RedeploySSHHost},
	} {
		action.run(cfg.ID)
		waitSnapshot(t, store, func(s AppSnapshot) bool { return !s.SSHBusy })
		select {
		case got := <-actions:
			if got != action.name {
				t.Errorf("action = %q, want %q", got, action.name)
			}
		default:
			t.Fatalf("%q did not reach the Hub", action.name)
		}
	}
	const mirror = "https://mirror.example/banyan"
	store.SaveSSHDefaultMirror(" " + mirror + " ")
	waitSnapshot(t, store, func(s AppSnapshot) bool { return !s.SSHBusy && s.SSHSettings.EffectiveBinaryMirrorURL == mirror })
	store.SaveSSHDefaultMirror("")
	waitSnapshot(t, store, func(s AppSnapshot) bool { return !s.SSHBusy && s.SSHSettings.DefaultBinaryMirrorURL == "" })
	store.DeleteSSHHost(cfg.ID, true)
	waitSnapshot(t, store, func(s AppSnapshot) bool { return !s.SSHBusy && len(s.SSHHosts) == 0 })
}
