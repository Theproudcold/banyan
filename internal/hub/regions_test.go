package hub

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/worker"
)

type regionsFixture struct {
	cfg  config.Config
	cert tls.Certificate
}

func newRegionsFixture(t *testing.T) *regionsFixture {
	t.Helper()
	cfg := config.Defaults()
	cfg.Token = "admin"
	cfg.DataDir = t.TempDir()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	cert := server.TLS.Certificates[0]
	server.Close()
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
	return &regionsFixture{cfg: cfg, cert: cert}
}

func (f *regionsFixture) region(t *testing.T, name string, priority int) context.CancelFunc {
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
	done := make(chan error, 1)
	go func() {
		done <- relay.Serve(ctx, listener, &tls.Config{Certificates: []tls.Certificate{f.cert}, MinVersion: tls.VersionTLS13})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("region failed to stop")
		}
	})
	return cancel
}

func TestWorkerFailsOverRegions(t *testing.T) {
	f := newRegionsFixture(t)
	stopEast := f.region(t, "east", 0)
	f.region(t, "west", 1)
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
