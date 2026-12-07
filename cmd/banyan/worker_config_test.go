package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
)

func TestCLIWorkerPersistsRemoteNodeConfig(t *testing.T) {
	t.Setenv("BANYAN_TLS_CA", "")
	cfg := config.Defaults()
	cfg.NodeID, cfg.NodeName, cfg.Role = "cli-worker", "Original worker", protocol.Runner
	cfg.Token, cfg.HubURL = "stored-token", "http://stored-hub.invalid"
	cfg.DataDir, cfg.WorkspaceRoot = t.TempDir(), t.TempDir()
	cfg.TLSCert, cfg.TLSKey, cfg.ListenAddr = "stored-cert.pem", "stored-key.pem", "127.0.0.1:7654"
	cfg.Offload = config.OffloadConfig{Mode: config.OffloadManual, CustomRules: "stored offload rules"}
	path := filepath.Join(t.TempDir(), "banyan.json")
	if err := cfg.SaveNew(path); err != nil {
		t.Fatal(err)
	}
	readDocument := func() map[string]json.RawMessage {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var document map[string]json.RawMessage
		if err := json.Unmarshal(raw, &document); err != nil {
			t.Fatal(err)
		}
		return document
	}
	before := readDocument()
	before["future_setting"] = json.RawMessage(`{"unmanaged": true}`)
	raw, err := json.MarshalIndent(before, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	before = readDocument()

	mesh, err := hub.New(config.Config{Token: "live-hub-token", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	server := httptest.NewServer(mesh)
	defer server.Close()
	ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"worker", "--config", path, "--hub-url", server.URL,
			"--token", "live-hub-token"})
	}()
	defer func() {
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("worker stopped with error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("worker shutdown timed out")
		}
	}()
	for !mesh.IsNodeOnline(cfg.NodeID) && ctx.Err() == nil {
		time.Sleep(15 * time.Millisecond)
	}
	if ctx.Err() != nil {
		t.Fatal("worker did not register")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, server.URL+"/api/nodes/"+cfg.NodeID+"/config",
		bytes.NewBufferString(`{"node_name":"Renamed worker","codex_args":[],"agents":{"codex":{"enabled":false,"args":[]}},"plugins":{"docker":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer live-hub-token")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("PUT returned %d: %s", response.StatusCode, body)
	}
	var update protocol.UpdateNodeConfigResponse
	if err := json.NewDecoder(response.Body).Decode(&update); err != nil || update.Config == nil || !update.Config.Writable || !update.Reloaded {
		t.Fatalf("update = %+v (%v)", update, err)
	}
	loaded, err := config.Load(path)
	if err != nil || loaded.NodeName != "Renamed worker" || loaded.CodexArgs == nil || len(loaded.CodexArgs) != 0 ||
		loaded.Agents["codex"].Args == nil || len(loaded.Plugins) != 1 || loaded.Plugins[0].Name != "docker" || !loaded.Plugins[0].Enabled {
		t.Fatalf("saved Worker settings invalid: %v", err)
	}
	after := readDocument()
	for _, key := range []string{"token", "hub_url", "listen_addr", "tls_cert", "tls_key", "offload", "future_setting"} {
		if !bytes.Equal(before[key], after[key]) {
			t.Errorf("unmanaged field %s was changed", key)
		}
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("saved config permissions: %v (%v)", info, err)
		}
	}
}

func TestSaveWorkerNodeConfigUsesFallbackWhenMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "banyan.json")
	base := config.Defaults()
	base.Token, base.HubURL = "fallback-token", "http://fallback-hub.invalid"
	next := base
	next.NodeName = "Updated"
	if err := saveWorkerNodeConfig(path, base, next); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(path)
	if err != nil || loaded.NodeName != next.NodeName || loaded.Token != base.Token || loaded.HubURL != base.HubURL {
		t.Fatalf("missing config was not initialized from fallback: %v", err)
	}
}
