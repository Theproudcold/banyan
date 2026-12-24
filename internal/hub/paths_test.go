package hub

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/worker"
	"banyan/internal/ws"
)

func TestWorkerPromotesLiveRelayWithoutReplayingJob(t *testing.T) {
	server := relayConfig(t)
	server.ListenAddr = "127.0.0.1:0"
	h, _ := startTokenTestHub(t, server)
	h.pathRetryInterval = 350 * time.Millisecond
	var available atomic.Bool
	var failed atomic.Int32
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !available.Load() {
			failed.Add(1)
			http.Error(w, "not ready", 503)
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer direct.Close()
	cfg := config.Defaults()
	cfg.DataDir, cfg.WorkspaceRoot, cfg.BridgeCA = t.TempDir(), t.TempDir(), server.BridgeCA
	if _, err := bridge.Redeem(t.Context(), &cfg, makeInvite(t, h, direct.URL, "worker", "")); err != nil {
		t.Fatal(err)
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
	online := func(path string) bool {
		n := h.Status().Nodes
		return len(n) == 1 && n[0].Online && n[0].Network.Path == path
	}
	waitUntil(t, "relayed registration with failed initial upgrade", func() bool { return online("bridge") && failed.Load() >= 3 })
	h.mu.Lock()
	original := h.workers[cfg.NodeID]
	h.mu.Unlock()
	if _, ok := original.conn.(*ws.PathConn); !ok {
		t.Fatal("registration didn't negotiate handover")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(cfg.DataDir, "finish")
	job, _, err := h.dispatch(protocol.JobRequest{Command: exe, Args: []string{"-test.run=^TestReconnectJobProcess$"}, Env: map[string]string{"BANYAN_TEST_GATE": gate}}, cfg.NodeID, sessionInput{})
	if err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(cfg.DataDir, "artifacts", job.JobID+".log")
	waitUntil(t, "job running on original connection", func() bool {
		record, _ := h.store.Get(job.JobID)
		body, _ := os.ReadFile(artifact)
		return record.Status == protocol.Running && bytes.Contains(body, []byte("job started"))
	})
	available.Store(true)
	// Even a fully authenticated connection must name the current registration.
	raw, err := bridge.Dial(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+cfg.Token)
	headers.Set(ws.PathHeader, "expired-registration")
	if bad, e := ws.DialSecure(t.Context(), raw, headers); e == nil {
		bad.Close()
		t.Fatal("accepted stale registration")
	}
	waitUntil(t, "promotion on later heartbeat", func() bool { return online("lan") })
	h.mu.Lock()
	same := original == h.workers[cfg.NodeID]
	h.mu.Unlock()
	if !same || w.ConnectionStatus().Retries != 0 {
		t.Fatal("promotion re-registered the worker")
	}
	if err = os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "job completed after promotion", func() bool { j, _ := h.store.Get(job.JobID); return j.Status == protocol.Succeeded })
	body, err := os.ReadFile(artifact)
	if err != nil || bytes.Count(body, []byte("job started")) != 1 || bytes.Count(body, []byte("job finished")) != 1 {
		t.Fatal("work was interrupted or repeated")
	}
	if n := h.Status().Nodes[0].Network; n.Region != "" || n.Reconnects != 0 || n.PunchFailure != "" || n.AutoRetry || !n.Promoted {
		t.Fatalf("stale route metadata: %+v", n)
	}
}

func TestIPv6PathClassification(t *testing.T) {
	for addr, want := range map[string]string{"::1": "lan", "fd01::1": "lan", "::ffff:192.168.1.9": "lan", "2001:db8::4": "ipv6", "192.0.2.1": "direct"} {
		if got := connectionPath(t.Context(), workerCredential{}, addr); got != want {
			t.Errorf("%s: %s", addr, got)
		}
	}
}
