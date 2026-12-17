package main

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/hub"
)

// Exercise process boundaries, TLS on both hops, and credentials reloaded
// from disk. All listeners, keys and config files belong to this test.
func TestBridgeCLIProcesses(t *testing.T) {
	dir := t.TempDir()
	file := func(name string) string { return filepath.Join(dir, name) }
	addr := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().String()
	}
	run := func(args ...string) []byte {
		t.Helper()
		result, err := cliProcess(t, args).Output()
		if err != nil {
			t.Fatalf("command %s: %v", args[0], err)
		}
		return result
	}
	start := func(address string, args ...string) {
		t.Helper()
		proc := cliProcess(t, args)
		pipe, err := proc.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err = proc.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pipe.Close(); _ = proc.Process.Kill(); _ = proc.Wait() })
		if address == "" {
			return
		}
		until := time.Now().Add(5 * time.Second)
		for time.Now().Before(until) {
			conn, e := net.DialTimeout("tcp", address, 50*time.Millisecond)
			if e == nil {
				conn.Close()
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("%s did not listen", args[0])
	}
	testServer := httptest.NewTLSServer(http.NotFoundHandler())
	client := testServer.Client()
	client.Timeout = 5 * time.Second
	defer client.CloseIdleConnections()
	pair := testServer.TLS.Certificates[0]
	testServer.Close()
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	writePEM := func(name, typ string, data []byte) {
		if err := os.WriteFile(file(name), pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: data}), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writePEM("ca.pem", "CERTIFICATE", pair.Certificate[0])
	writePEM("key.pem", "PRIVATE KEY", key)
	cfg := config.Defaults()
	cfg.Token = config.GenerateToken()
	cfg.ListenAddr = addr()
	cfg.HubURL = "http://" + cfg.ListenAddr
	cfg.DataDir = file("hub-data")
	cfg.BridgeAddr, cfg.BridgeCA = addr(), file("ca.pem")
	if err := cfg.SaveNew(file("hub.json")); err != nil {
		t.Fatal(err)
	}
	pin := strings.TrimSpace(string(run("identity", "--config", file("hub.json"))))
	phone := addr()
	start(cfg.BridgeAddr, "bridge", "--listen", cfg.BridgeAddr, "--allow-hub", pin, "--tls-cert", file("ca.pem"), "--tls-key", file("key.pem"), "--mobile-listen", phone, "--mobile-hub", pin)
	start(cfg.ListenAddr, "hub", "--config", file("hub.json"), "--regions", "near="+cfg.BridgeAddr, "--mobile-url", "https://"+phone, "--mobile-cert", file("ca.pem"), "--mobile-key", file("key.pem"))
	link := strings.TrimSpace(string(run("invite", "--mobile", "--config", file("hub.json"))))
	if !strings.HasPrefix(link, "https://"+phone+"/mobile/#join=") {
		t.Fatal("wrong mobile invite")
	}
	response, err := client.Get("https://" + phone + "/mobile/")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("mobile endpoint: %d", response.StatusCode)
	}
	run("invite", "--config", file("hub.json"), "--direct", "http://127.0.0.1:1", "--qr", file("invite.png"))
	run("join", "--out", file("worker.json"), "--qr", file("invite.png"), "--bridge-ca", file("ca.pem"))
	start("", "worker", "--config", file("worker.json"))
	deadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(deadline) {
		var st hub.Status
		raw := run("status", "--config", file("hub.json"))
		if json.Unmarshal(raw, &st) != nil {
			t.Fatal("invalid status")
		}
		if len(st.Nodes) == 1 && st.Nodes[0].Online {
			if st.Nodes[0].Network.Path != "bridge" || st.Nodes[0].Network.Region != "near" {
				t.Fatal("missing bridge path")
			}
			data := run("maintenance", "--config", file("hub.json"), "--action", "drain")
			var state hub.Status
			if json.Unmarshal(data, &state) != nil || !state.Drained {
				t.Fatal("expected drained Hub")
			}
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatal("worker did not connect")
}
