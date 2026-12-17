package hub

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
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

type regionsFixture struct {
	cfg    config.Config
	cert   tls.Certificate
	mobile net.Listener
	client *http.Client
}

func newRegionsFixture(t *testing.T) *regionsFixture {
	t.Helper()
	cfg := config.Defaults()
	cfg.Token = "admin"
	cfg.DataDir = t.TempDir()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	cert := server.TLS.Certificates[0]
	client := server.Client()
	client.Jar, _ = cookiejar.New(nil)
	client.Timeout = 8 * time.Second
	server.Close()
	t.Cleanup(client.CloseIdleConnections)
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	save := func(name, kind string, raw []byte) string {
		path := filepath.Join(cfg.DataDir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: raw}), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cfg.TLSCert = save("cert.pem", "CERTIFICATE", cert.Certificate[0])
	cfg.TLSKey = save("key.pem", "PRIVATE KEY", key)
	cfg.BridgeCA = cfg.TLSCert
	mobile, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mobile.Close() })
	cfg.MobileURL = "https://" + mobile.Addr().String()
	return &regionsFixture{cfg: cfg, cert: cert, mobile: mobile, client: client}
}

func (f *regionsFixture) region(t *testing.T, name string, priority int, serveMobile bool) context.CancelFunc {
	t.Helper()
	id, err := bridge.LoadIdentity(f.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	relay, err := bridge.NewRelay([]string{id.Pin}, 64, 64, 24)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.cfg.BridgeRegions = append(f.cfg.BridgeRegions, config.BridgeRegion{Name: name, Addr: listener.Addr().String(), Priority: priority})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 2)
	go func() {
		done <- relay.Serve(ctx, listener, &tls.Config{Certificates: []tls.Certificate{f.cert}, MinVersion: tls.VersionTLS13})
	}()
	count := 1
	if serveMobile {
		count++
		go func() { done <- relay.ServeMobile(ctx, f.mobile, id.Pin) }()
	}
	t.Cleanup(func() {
		cancel()
		for range count {
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("region failed to stop")
			}
		}
	})
	return cancel
}

func TestWorkerFailsOverRegions(t *testing.T) {
	f := newRegionsFixture(t)
	stopEast := f.region(t, "east", 0, false)
	f.region(t, "west", 1, false)
	h, _ := startTokenTestHub(t, f.cfg)
	waitUntil(t, "two available regions", func() bool { r := h.Status().BridgeRegions; return len(r) == 2 && r[0].Ready && r[1].Ready })
	link := makeInvite(t, h, "http://127.0.0.1:1", "worker", "")
	cfg := config.Defaults()
	cfg.DataDir, cfg.WorkspaceRoot, cfg.BridgeCA = t.TempDir(), t.TempDir(), f.cfg.BridgeCA
	if _, err := bridge.Redeem(t.Context(), &cfg, link); err != nil || len(cfg.BridgeRegions) != 2 {
		t.Fatalf("region invitation: %v", err)
	}
	cfg.HeartbeatIntervalMS = 100
	w, err := worker.New(cfg, worker.WithCapabilityProbes(func(context.Context, string, []string, map[string]string) (string, error) { return "test", nil }, func(context.Context) protocol.DeviceCapabilities { return protocol.DeviceCapabilities{} }))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	defer func() { cancel(); <-done }()
	active := func(name string) bool {
		nodes := h.Status().Nodes
		return len(nodes) == 1 && nodes[0].Online && nodes[0].NodeID == cfg.NodeID && nodes[0].Network.Region == name
	}
	waitUntil(t, "preferred region", func() bool { return active("east") })
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(cfg.DataDir, "finish")
	job, _, err := h.dispatch(protocol.JobRequest{Command: executable, Args: []string{"-test.run=^TestReconnectJobProcess$"}, Env: map[string]string{"BANYAN_TEST_GATE": gate}}, cfg.NodeID, sessionInput{})
	if err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(cfg.DataDir, "artifacts", job.JobID+".log")
	waitUntil(t, "job began on east", func() bool {
		record, _ := h.store.Get(job.JobID)
		body, _ := os.ReadFile(artifact)
		return record.Status == protocol.Running && bytes.Contains(body, []byte("job started"))
	})
	stopEast()
	waitUntil(t, "worker reconnect over alternate region", func() bool { return active("west") })
	if err = os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "result on west", func() bool { record, _ := h.store.Get(job.JobID); return record.Status == protocol.Succeeded })
	if log, err := os.ReadFile(artifact); err != nil || bytes.Count(log, []byte("job started")) != 1 || !bytes.Contains(log, []byte("job finished")) {
		t.Fatal("interrupted or duplicated job after region switch")
	}
	if w.ConnectionStatus().Retries == 0 || !h.Status().BridgeReady {
		t.Fatal("no reconnect or no remaining relay")
	}
	deviceRequest(t, cfg, "GET", "/api/worker/self", "", 200)
}

func TestMobileRelaySession(t *testing.T) {
	f := newRegionsFixture(t)
	f.region(t, "coast", 0, true)
	h, s := startTokenTestHub(t, f.cfg)
	waitUntil(t, "mobile relay ready", func() bool { return h.Status().BridgeRegions[0].MobileReady })
	base := f.cfg.MobileURL
	request := func(method, path, body, origin string, want int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
			req.Header.Set("X-Banyan-Mobile", "1")
		}
		res, err := f.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		if res.StatusCode != want {
			t.Fatalf("%s %s: %d, want %d", method, path, res.StatusCode, want)
		}
		if path == "/mobile/api/claim" && want == 200 {
			cookies := res.Cookies()
			if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode || cookies[0].MaxAge <= 0 || bytes.Contains(data, []byte(cookies[0].Value)) {
				t.Fatal("unsafe session")
			}
			tokenRequest(t, h, "GET", "/api/status", cookies[0].Value, "", 401)
		}
		return data
	}
	invite := func(scope, target string) string {
		raw, _ := json.Marshal(map[string]any{"mobile": true, "scope": scope, "target": target})
		rec := tokenRequest(t, h, "POST", "/api/invites", f.cfg.Token, string(raw), 201)
		var i InviteResult
		if err := json.Unmarshal(rec.Body.Bytes(), &i); err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(i.Link)
		if err != nil || !strings.HasPrefix(i.Link, base+"/mobile/#join=") || u.RawQuery != "" {
			t.Fatal("unsafe mobile invite")
		}
		body, _ := json.Marshal(map[string]string{"invite": strings.TrimPrefix(u.Fragment, "join=")})
		return string(body)
	}
	request("GET", "/api/status", "", "", 404)
	for _, asset := range []string{"", "app.css", "app.js", "sw.js", "manifest.webmanifest", "icon.png"} {
		if len(request("GET", "/mobile/"+asset, "", "", 200)) == 0 {
			t.Fatalf("missing mobile asset %s", asset)
		}
	}
	request("GET", "/mobile/api/status", "", "", 401)
	claim := invite("viewer", "")
	request("POST", "/mobile/api/claim", claim, "https://invalid.example", 403)
	request("POST", "/mobile/api/claim", claim, base, 200)
	if len(request("GET", "/mobile/api/status", "", "", 200)) == 0 {
		t.Fatal("missing status")
	}
	request("POST", "/mobile/api/claim", claim, base, 401)
	request("GET", "/mobile/api/status", "", "", 200)
	request("POST", "/mobile/api/jobs/run", "{}", base, 403)
	request("POST", "/mobile/api/logout", "", "", 403)
	request("POST", "/mobile/api/logout", "", base, 204)
	request("GET", "/mobile/api/status", "", "", 401)
	registerTestWorker(t, s, f.cfg.Token, protocol.NodeInfo{NodeID: "runner", Role: protocol.Runner})
	request("POST", "/mobile/api/claim", invite("operator", "runner"), base, 200)
	request("POST", "/mobile/api/jobs/run", `{"command":"go","selector":{"target_node":"other"}}`, base, 403)
	request("POST", "/mobile/api/jobs/run", `{"command":"go","args":["version"],"env":{"PRIVATE":"secret123"}}`, base, 202)
	if bytes.Contains(request("GET", "/mobile/api/jobs", "", "", 200), []byte("secret123")) {
		t.Fatal("environment leaked")
	}
	request("POST", "/mobile/api/maintenance", `{"action":"drain"}`, base, 403)
	request("POST", "/mobile/api/logout", "", base, 204)
	request("POST", "/mobile/api/claim", invite("admin", ""), base, 200)
	request("GET", "/mobile/api/tokens", "", "", 404)
	request("POST", "/mobile/api/maintenance", `{"action":"drain"}`, base, 200)
	var records []TokenInfo
	if err := json.Unmarshal(tokenRequest(t, h, "GET", "/api/tokens", "admin", "", 200).Body.Bytes(), &records); err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].MobileUntil == 0 {
		t.Fatal("missing phone session")
	}
	if err := h.RevokeWorkerToken(records[0].NodeID); err != nil {
		t.Fatal(err)
	}
	request("GET", "/mobile/api/status", "", "", 401)
}
