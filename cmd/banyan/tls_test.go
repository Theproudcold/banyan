package main

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	"banyan/internal/ws"
)

func TestTLSHubClients(t *testing.T) {
	const nodeID = "tls-runner"
	const workerToken = "tls-worker-fixture"
	mesh, err := hub.New(config.Config{
		Token: "tls-admin-fixture", DataDir: t.TempDir(), WorkerTokens: map[string]string{nodeID: workerToken},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(mesh)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.HubURL, cfg.Token = server.URL, "tls-admin-fixture"
	cfg.NodeID, cfg.Role, cfg.HeartbeatIntervalMS = nodeID, protocol.Runner, 50
	cfg.DataDir, cfg.WorkspaceRoot = t.TempDir(), t.TempDir()
	plainPath := filepath.Join(t.TempDir(), "no-ca.json")
	if err := cfg.SaveNew(plainPath); err != nil {
		t.Fatal(err)
	}

	var unknownCA x509.UnknownAuthorityError
	if err := showStatus(t.Context(), cfg); !errors.As(err, &unknownCA) {
		t.Fatalf("status without CA: %v", err)
	}
	workerURL := "wss" + strings.TrimPrefix(server.URL, "https") + "/ws/worker"
	conn, err := ws.Dial(t.Context(), workerURL, http.Header{"Authorization": {"Bearer " + workerToken}})
	if conn != nil {
		_ = conn.Close()
	}
	if !errors.As(err, &unknownCA) {
		t.Fatalf("WebSocket without CA: %v", err)
	}

	workerCmd := cliProcess(t, []string{"worker", "--config", plainPath, "--token", workerToken, "--tls-ca", caPath})
	workerCmd.Env = append(workerCmd.Env, "BANYAN_TLS_CA="+caPath+".missing")
	input, err := workerCmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	var workerLog bytes.Buffer
	workerCmd.Stderr = &workerLog
	if err := workerCmd.Start(); err != nil {
		t.Fatal(err)
	}
	workerDone := make(chan error, 1)
	go func() { workerDone <- workerCmd.Wait() }()
	defer func() {
		_ = input.Close()
		if err := <-workerDone; err != nil {
			t.Errorf("TLS worker exited with %v: %s", err, &workerLog)
		}
	}()
	deadline := time.Now().Add(8 * time.Second)
	for mesh.OnlineNodeCount() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("worker did not register over wss")
		}
		time.Sleep(10 * time.Millisecond)
	}

	statusCmd := cliProcess(t, []string{"status", "--config", plainPath})
	statusCmd.Env = append(statusCmd.Env, "BANYAN_TLS_CA="+caPath)
	statusJSON, err := statusCmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	assertTLSWorkerOnline(t, statusJSON, nodeID)

	cfg.TLSCA = caPath
	trustedPath := filepath.Join(t.TempDir(), "trusted.json")
	if err := cfg.SaveNew(trustedPath); err != nil {
		t.Fatal(err)
	}
	callStatus := func(path string) (bool, string) {
		t.Helper()
		cmd := cliProcess(t, []string{"mcp", "--config", path})
		cmd.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cluster_status"}}` + "\n")
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		decoder := json.NewDecoder(bytes.NewReader(out))
		for {
			var reply protocol.RPCMessage
			if err := decoder.Decode(&reply); err != nil {
				t.Fatalf("missing MCP status reply: %v (%s)", err, out)
			}
			if string(reply.ID) != "2" {
				continue
			}
			var result struct {
				IsError bool                  `json:"isError"`
				Content []protocol.MCPContent `json:"content"`
			}
			if err := json.Unmarshal(reply.Result, &result); err != nil || len(result.Content) != 1 {
				t.Fatalf("unexpected MCP status reply: %s (%v)", out, err)
			}
			return result.IsError, result.Content[0].Text
		}
	}
	if isError, result := callStatus(trustedPath); isError {
		t.Fatalf("MCP with custom CA: %s", result)
	} else {
		assertTLSWorkerOnline(t, []byte(result), nodeID)
	}
	if isError, result := callStatus(plainPath); !isError || !strings.Contains(result, "certificate signed by unknown authority") {
		t.Fatalf("MCP without CA: %q", result)
	}
}

func TestHubTLSFlagsRequirePair(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.json")
	if err := config.Defaults().SaveNew(path); err != nil {
		t.Fatal(err)
	}
	err := run(t.Context(), []string{"hub", "--config", path, "--tls-cert", "cert.pem", "--token", "fixture"})
	if err == nil || err.Error() != "both tls_cert and tls_key must be set together" {
		t.Fatalf("incomplete TLS flags: %v", err)
	}
}

func assertTLSWorkerOnline(t *testing.T, data []byte, nodeID string) {
	t.Helper()
	var status hub.Status
	if err := json.Unmarshal(data, &status); err != nil || len(status.Nodes) != 1 || status.Nodes[0].NodeID != nodeID || !status.Nodes[0].Online {
		t.Fatalf("unexpected Hub status: %s (%v)", data, err)
	}
}
