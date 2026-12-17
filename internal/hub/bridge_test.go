package hub

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/worker"
)

func relayConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Defaults()
	cfg.Token = "admin"
	cfg.DataDir = t.TempDir()
	identity, err := bridge.LoadIdentity(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	cert := fixture.TLS.Certificates[0]
	fixture.Close()
	cfg.BridgeCA = filepath.Join(cfg.DataDir, "relay.pem")
	if err = os.WriteFile(cfg.BridgeCA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.BridgeAddr = ln.Addr().String()
	r, err := bridge.NewRelay([]string{identity.Pin}, 20, 12, 4)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- r.Serve(ctx, ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13})
	}()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(4 * time.Second):
			t.Error("relay leaked connections")
		}
	})
	return cfg
}
func makeInvite(t *testing.T, h *Hub, address, role, target string) string {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"hub": address, "scope": role, "target": target})
	w := tokenRequest(t, h, "POST", "/api/invites", "admin", string(raw), 201)
	var result InviteResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	png, err := base64.StdEncoding.DecodeString(result.QR)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "invite.png")
	if err = os.WriteFile(path, png, 0600); err != nil {
		t.Fatal(err)
	}
	link, err := bridge.Scan(path)
	if err != nil || link != result.Link {
		t.Fatalf("QR round trip failed: %v", err)
	}
	return link
}
func deviceRequest(t *testing.T, cfg config.Config, method, path, body string, want int) []byte {
	t.Helper()
	c, err := bridge.HTTPClient(cfg, 8*time.Second, true)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseIdleConnections()
	req, _ := http.NewRequestWithContext(t.Context(), method, cfg.HubURL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode != want {
		t.Fatalf("%s %s got %d want %d", method, path, res.StatusCode, want)
	}
	return data
}
func TestBridgeWorkerAndScopedDevices(t *testing.T) {
	cfg := relayConfig(t)
	h, s := startTokenTestHub(t, cfg)
	join := func(role, target string) config.Config {
		d := config.Defaults()
		d.DataDir, d.WorkspaceRoot, d.BridgeCA = t.TempDir(), t.TempDir(), cfg.BridgeCA
		// Direct route is deliberately unavailable.
		link := makeInvite(t, h, "http://127.0.0.1:1", role, target)
		if scope, err := bridge.Redeem(t.Context(), &d, link); err != nil || scope != role {
			t.Fatalf("redeem %s: %v", role, err)
		}
		if _, err := bridge.Redeem(t.Context(), &d, link); err == nil {
			t.Fatal("invitation reused")
		}
		return d
	}
	wc := join("worker", "")
	viewer := join("viewer", "")
	operator := join("operator", wc.NodeID)
	admin := join("admin", "")
	w, err := worker.New(wc, worker.WithCapabilityProbes(func(context.Context, string, []string, map[string]string) (string, error) { return "test", nil }, func(context.Context) protocol.DeviceCapabilities { return protocol.DeviceCapabilities{} }))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	defer func() { cancel(); <-done }()
	waitUntil(t, "outbound Worker through relay", func() bool { return h.IsNodeOnline(wc.NodeID) })
	deviceRequest(t, wc, "GET", "/api/worker/self", "", 200)
	deviceRequest(t, viewer, "GET", "/api/status", "", 200)
	deviceRequest(t, viewer, "POST", "/api/jobs/run", "{}", 403)
	deviceRequest(t, operator, "POST", "/api/jobs/run", `{"command":"go","selector":{"target_node":"other"}}`, 403)
	deviceRequest(t, operator, "POST", "/api/jobs/run", `{"command":"go","args":["version"]}`, 202)
	deviceRequest(t, operator, "GET", "/api/tokens", "", 403)
	raw := deviceRequest(t, admin, "GET", "/api/tokens", "", 200)
	var entries []TokenInfo
	if json.Unmarshal(raw, &entries) != nil || len(entries) != 4 {
		t.Fatal("device list")
	}
	for _, e := range entries {
		if e.Scope == "viewer" {
			deviceRequest(t, admin, "DELETE", "/api/tokens/"+e.NodeID, "", 204)
		}
	}
	deviceRequest(t, viewer, "GET", "/api/status", "", 401)
	forged := admin
	forged.DataDir = t.TempDir()
	deviceRequest(t, forged, "GET", "/api/status", "", 401)
	tokenRequest(t, h, "GET", "/api/status", admin.Token, "", 401)
	admin.HubURL = s.URL
	admin.BridgeAddr = ""
	if !bytes.Contains(deviceRequest(t, admin, "GET", "/api/status", "", 200), []byte(wc.NodeID)) {
		t.Fatal("direct reconnect")
	}
	admin.HubPin = strings.Repeat("0", 64)
	if c, err := bridge.Dial(t.Context(), admin); err == nil {
		c.Close()
		t.Fatal("wrong fingerprint accepted")
	}
}
