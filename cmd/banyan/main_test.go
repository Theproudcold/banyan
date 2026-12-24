package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/protocol"
	"banyan/internal/ws"
)

func TestInitWorkerPairCode(t *testing.T) {
	t.Chdir(t.TempDir())
	h, err := hub.New(config.Config{DataDir: t.TempDir(), Token: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	server := httptest.NewServer(h)
	defer server.Close()
	code, err := h.CreatePairCode(0)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"init", "--preset", "linux-server", "--hub-url", server.URL, "--pair-code", code.Code}
	if err := run(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(defaultConfig)
	if err != nil || cfg.HubPin != h.Status().HubPin || !strings.HasPrefix(cfg.NodeID, "worker-") || cfg.Token == "" || cfg.Token == "admin" {
		t.Fatalf("missing bound worker config: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "device.ed25519")); err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(cfg.DataDir) {
		t.Fatalf("paired DataDir must be absolute, got %q", cfg.DataDir)
	}
	// Pairing with --out in another directory must bind device.ed25519 to that config, not CWD.
	code2, err := h.CreatePairCode(0)
	if err != nil {
		t.Fatal(err)
	}
	subDir := t.TempDir()
	outPath := filepath.Join(subDir, "worker.json")
	if err := run(t.Context(), []string{"init", "--preset", "linux-server", "--out", outPath, "--hub-url", server.URL, "--pair-code", code2.Code}); err != nil {
		t.Fatal(err)
	}
	cfg2, err := config.Load(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(cfg2.DataDir) || cfg2.DataDir == cfg.DataDir || cfg2.NodeID == cfg.NodeID {
		t.Fatalf("second paired worker collided or used relative DataDir: %+v vs %+v", cfg2.DataDir, cfg.DataDir)
	}
	if _, err := os.Stat(filepath.Join(cfg2.DataDir, "device.ed25519")); err != nil {
		t.Fatalf("missing scoped device.ed25519: %v", err)
	}
}

func TestInitAcceptsNodeIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.json")
	if err := run(t.Context(), []string{"init", "--preset", "win-runner", "--out", path,
		"--node-id", "lab-win", "--node-name", "Windows build desk"}); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.NodeID != "lab-win" || cfg.NodeName != "Windows build desk" {
		t.Fatalf("node identity = %q / %q (%v)", cfg.NodeID, cfg.NodeName, err)
	}
}

func TestClientConnectionPrecedence(t *testing.T) {
	type visit struct{ source, auth, path string }
	requests := make(chan visit, 8)
	target := func(source string) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			if auth != "Bearer "+source+"-fixture" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				requests <- visit{source, auth, r.URL.Path}
				return
			}
			if r.URL.Path == "/ws/worker" {
				conn, err := ws.Upgrade(w, r)
				if err != nil {
					return
				}
				defer conn.Close()
				_ = conn.SetReadDeadline(time.Now().Add(6 * time.Second))
				raw, err := conn.ReadText()
				var register protocol.Envelope
				if err != nil || json.Unmarshal(raw, &register) != nil || register.Type != protocol.Register {
					return
				}
				ack, _ := protocol.NewEnvelope(protocol.RegisterAck, "", register.NodeID, protocol.PauseState{})
				data, _ := json.Marshal(ack)
				if conn.WriteText(data) != nil {
					return
				}
				heartbeat, err := conn.ReadText()
				var frame protocol.Envelope
				if err != nil || json.Unmarshal(heartbeat, &frame) != nil || frame.Type != protocol.Heartbeat {
					return
				}
				requests <- visit{source, auth, r.URL.Path}
				_, _ = conn.ReadText()
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"source":%q,"nodes":[]}`, source)
			requests <- visit{source, auth, r.URL.Path}
		}))
		t.Cleanup(server.Close)
		return server
	}
	configHub, envHub, flagHub := target("config"), target("env"), target("flag")
	cfg := config.Defaults()
	cfg.HubURL, cfg.Token = configHub.URL, "config-fixture"
	cfg.Offload = config.OffloadConfig{Mode: config.OffloadManual, CustomRules: "CLI fixture policy"}
	cfg.HeartbeatIntervalMS = 30
	cfg.DataDir, cfg.WorkspaceRoot = t.TempDir(), t.TempDir()
	path := filepath.Join(t.TempDir(), "client.json")
	if err := cfg.SaveNew(path); err != nil {
		t.Fatal(err)
	}
	for _, subcommand := range []string{"worker", "status", "mcp"} {
		for _, source := range []string{"config", "env", "flag"} {
			t.Run(subcommand+"/"+source, func(t *testing.T) {
				args := []string{subcommand, "--config", path}
				if source == "flag" {
					args = append(args, "--hub-url", flagHub.URL, "--token", "flag-fixture")
				}
				cmd := cliProcess(t, args)
				if source != "config" {
					cmd.Env = append(cmd.Env, "BANYAN_HUB_URL="+envHub.URL, "BANYAN_TOKEN=env-fixture")
				}
				var stderr, stdout bytes.Buffer
				cmd.Stderr, cmd.Stdout = &stderr, &stdout
				var input io.WriteCloser
				if subcommand == "worker" {
					var err error
					input, err = cmd.StdinPipe()
					if err != nil {
						t.Fatal(err)
					}
					defer input.Close()
				} else if subcommand == "mcp" {
					cmd.Stdin = strings.NewReader(
						`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}` + "\n" +
							`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cluster_status"}}` + "\n")
				}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				wantPath, wantRequests := "/api/status", 1
				switch subcommand {
				case "worker":
					wantPath = "/ws/worker"
				case "mcp":
					wantRequests = 2 // initialize probe and cluster_status call
				}
				want := visit{source, "Bearer " + source + "-fixture", wantPath}
				deadline := time.After(8 * time.Second)
				for range wantRequests {
					select {
					case got := <-requests:
						if got != want {
							_ = cmd.Process.Kill()
							_ = cmd.Wait()
							t.Fatalf("unexpected connection: source=%s path=%s", got.source, got.path)
						}
					case <-deadline:
						_ = cmd.Process.Kill()
						_ = cmd.Wait()
						t.Fatalf("Hub did not receive the request: %s", &stderr)
					}
				}
				if input != nil {
					_ = input.Close()
				}
				if err := cmd.Wait(); err != nil {
					t.Fatalf("CLI exited: %v, stderr: %s", err, &stderr)
				}
				if subcommand == "worker" {
					if stdout.Len() != 0 || !strings.Contains(stderr.String(), "dialing") ||
						!strings.Contains(stderr.String(), "registered node") || strings.Contains(stderr.String(), source+"-fixture") {
						t.Fatalf("unexpected worker stdout or logs: %q / %q", &stdout, &stderr)
					}
				}
				if subcommand == "mcp" {
					var reply protocol.RPCMessage
					var initialized struct{ Instructions string }
					if json.NewDecoder(&stdout).Decode(&reply) != nil || reply.Error != nil || string(reply.ID) != "1" ||
						json.Unmarshal(reply.Result, &initialized) != nil ||
						!strings.Contains(initialized.Instructions, "`manual`") || !strings.Contains(initialized.Instructions, cfg.Offload.CustomRules) {
						t.Fatalf("MCP initialization missing configured policy: %+v", reply)
					}
				}
			})
		}
	}
}

func TestWorkerAuthFailureLogsRetryWithoutToken(t *testing.T) {
	requests := make(chan struct{}, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		requests <- struct{}{}
	}))
	defer server.Close()
	cfg := config.Defaults()
	cfg.DataDir, cfg.WorkspaceRoot = t.TempDir(), t.TempDir()
	path := filepath.Join(t.TempDir(), "client.json")
	if err := cfg.SaveNew(path); err != nil {
		t.Fatal(err)
	}
	const token = "audit-fixture-hidden"
	cmd := cliProcess(t, []string{"worker", "--config", path, "--hub-url", server.URL + "?token=" + token, "--token", token})
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	var stderr, stdout bytes.Buffer
	cmd.Stderr, cmd.Stdout = &stderr, &stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-requests:
	case <-time.After(8 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("worker did not connect: %s", &stderr)
	}
	select {
	case <-requests:
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal("worker retried a rejected credential at network retry speed")
	case <-time.After(1250 * time.Millisecond):
	}
	_ = input.Close()
	if err := cmd.Wait(); err != nil || stdout.Len() != 0 || strings.Contains(stderr.String(), token) ||
		!strings.Contains(stderr.String(), "401") || !strings.Contains(stderr.String(), "retrying in 1m") {
		t.Fatalf("worker diagnostics failed: %q, stdout=%q, err=%v", &stderr, &stdout, err)
	}
}

func cliProcess(t *testing.T, args []string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(args)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestCLIHelper$")
	cmd.Env = append(os.Environ(), "AUDIT_CLI_ARGS="+string(raw),
		"BANYAN_HUB_URL=", "BANYAN_TOKEN=", "BANYAN_TLS_CA=")
	return cmd
}

func TestCLIHelper(t *testing.T) {
	raw := os.Getenv("AUDIT_CLI_ARGS")
	if raw == "" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		os.Exit(2)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if args[0] == "worker" && !slices.Contains(args, "--stdio") {
		go func() { _, _ = io.Copy(io.Discard, os.Stdin); cancel() }()
	}
	if os.Getenv("AUDIT_CLI_CANCEL") == "1" {
		timer := time.AfterFunc(2*time.Second, cancel)
		defer timer.Stop()
	}
	err := run(ctx, args)
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}
