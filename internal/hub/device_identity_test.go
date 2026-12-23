package hub

import (
	"crypto/sha256"
	"net/http"
	"strings"
	"testing"

	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/protocol"
)

func newWorkerCode(t *testing.T, h *Hub) string {
	t.Helper()
	code, err := h.createPairCode(0, PairScopeWorker)
	if err != nil {
		t.Fatal(err)
	}
	return code.Code
}

func TestDevicePairingContinuity(t *testing.T) {
	h, server := startTokenTestHub(t, config.Config{Token: "admin", DataDir: t.TempDir()})
	cfg := config.Config{HubURL: server.URL, DataDir: t.TempDir(), NodeID: "same-host"}
	pair := func(c *config.Config) {
		t.Helper()
		if _, err := bridge.PairWorker(t.Context(), c, newWorkerCode(t, h), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	pair(&cfg)
	if cfg.HubPin != h.endpoint.Pin() || !strings.HasPrefix(cfg.NodeID, "worker-") {
		t.Fatal("missing Hub pin or assigned ID")
	}
	deviceRequest(t, cfg, "GET", "/api/worker/self", "", 200)
	tokenRequest(t, h, "GET", "/api/worker/self", cfg.Token, "", 401)
	other := cfg
	other.DataDir = t.TempDir()
	deviceRequest(t, other, "GET", "/api/worker/self", "", 401)
	other.NodeID = "same-host"
	pair(&other)
	if other.NodeID == cfg.NodeID {
		t.Fatal("different devices merged")
	}
	old := cfg
	pair(&cfg)
	if old.NodeID != cfg.NodeID || old.Token == cfg.Token {
		t.Fatal("pairing lost ID or failed to rotate token")
	}
	deviceRequest(t, old, "GET", "/api/worker/self", "", 401)
	link := makeInvite(t, h, server.URL, "worker", "")
	if _, err := bridge.Redeem(t.Context(), &cfg, link); err != nil || cfg.NodeID != old.NodeID {
		t.Fatalf("invitation lost ID: %v", err)
	}
	deviceRequest(t, cfg, "GET", "/api/worker/self", "", 200)
	deviceRequest(t, other, "GET", "/api/worker/self", "", 200)
}

func TestDeviceLegacyMigrationAndConflict(t *testing.T) {
	h, server := startTokenTestHub(t, config.Config{Token: "admin", DataDir: t.TempDir()})
	old, err := h.IssueWorkerToken("old-id")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{HubURL: server.URL, DataDir: t.TempDir()}
	code := newWorkerCode(t, h)
	if _, err := bridge.PairWorker(t.Context(), &cfg, code, "old-id", "invalid"); err == nil {
		t.Fatal("invalid migration accepted")
	}
	tokenRequest(t, h, "GET", "/api/worker/self", old, "", http.StatusOK)
	if _, err := bridge.PairWorker(t.Context(), &cfg, code, "old-id", old); err != nil || cfg.NodeID != "old-id" {
		t.Fatalf("legacy migration: %v", err)
	}
	tokenRequest(t, h, "GET", "/api/worker/self", old, "", http.StatusUnauthorized)
	other := cfg
	other.DataDir = t.TempDir()
	if _, err := bridge.PairWorker(t.Context(), &other, newWorkerCode(t, h), cfg.NodeID, cfg.Token); err == nil {
		t.Fatal("different key replaced a bound device")
	}
	deviceRequest(t, cfg, "GET", "/api/worker/self", "", 200)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.acceptsNodeLocked(cfg.NodeID, workerCredential{}) || h.acceptsNodeLocked(cfg.NodeID, workerCredential{trusted: true, nodeID: cfg.NodeID}) {
		t.Fatal("unbound registration accepted")
	}
}

func TestDeviceHardwareBaseline(t *testing.T) {
	dir := t.TempDir()
	h, server := startTokenTestHub(t, config.Config{Token: "admin", DataDir: dir})
	cfg := config.Config{HubURL: server.URL, DataDir: t.TempDir()}
	if _, err := bridge.PairWorker(t.Context(), &cfg, newWorkerCode(t, h), "", ""); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.tokens.match(sha256.Sum256([]byte(cfg.Token)))
	if !ok || c.DevicePin == "" {
		t.Fatal("missing binding")
	}
	base := strings.Repeat("a", 64)
	n := protocol.NodeInfo{NodeID: cfg.NodeID, DeviceFingerprint: "fake", HardwareFingerprint: base, HardwareChanged: true}
	h.recordIdentityLocked(&n, c)
	if n.DeviceFingerprint != c.DevicePin || n.HardwareChanged {
		t.Fatal("untrusted identity fields accepted")
	}
	store, err := openTokenStore(dir, nil, h.token)
	if err != nil || store.issued[cfg.NodeID].hardware != base {
		t.Fatalf("baseline not persisted: %v", err)
	}
	n.HardwareFingerprint = strings.Repeat("b", 64)
	h.recordIdentityLocked(&n, c)
	if !n.HardwareChanged || h.tokens.issued[cfg.NodeID].hardware != base {
		t.Fatal("hardware change not retained")
	}
	n.HardwareFingerprint = "unavailable"
	h.recordIdentityLocked(&n, c)
	if n.HardwareChanged || n.HardwareFingerprint != "" {
		t.Fatal("missing hardware triggered warning")
	}
	n.HardwareFingerprint = base
	h.recordIdentityLocked(&n, workerCredential{})
	if n.DeviceFingerprint != "" || n.HardwareFingerprint != "" {
		t.Fatal("legacy worker forged binding")
	}
}
