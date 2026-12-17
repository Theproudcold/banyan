package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
)

const pairingTestToken = "pair-test-private-token"

func newPairingTestHub(t *testing.T) *Hub {
	t.Helper()
	mesh, err := New(config.Config{Token: pairingTestToken, NodeName: "工作室", NodeID: "studio", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mesh.Close)
	return mesh
}

func TestPairHTTP(t *testing.T) {
	mesh := newPairingTestHub(t)
	request := func(method, path, body string, authenticated bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if authenticated {
			r.Header.Set("Authorization", "Bearer "+pairingTestToken)
		}
		w := httptest.NewRecorder()
		mesh.ServeHTTP(w, r)
		return w
	}
	if got := request(http.MethodPost, "/api/pair/create", "", false); got.Code != http.StatusUnauthorized || got.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("unauthenticated creation: %d %s", got.Code, got.Body)
	}
	before := time.Now()
	created := request(http.MethodPost, "/api/pair/create", "", true)
	var pair PairCode
	if err := json.Unmarshal(created.Body.Bytes(), &pair); err != nil || created.Code != http.StatusOK || !regexp.MustCompile(`^[0-9]{6}$`).MatchString(pair.Code) {
		t.Fatalf("creation: %d %s (%v)", created.Code, created.Body, err)
	}
	if pair.ExpiresAt.Before(before.Add(180*time.Second)) || pair.ExpiresAt.After(time.Now().Add(180*time.Second)) {
		t.Fatalf("unexpected default expiry: %v", pair.ExpiresAt)
	}
	if got := request(http.MethodPost, "/api/pair/create", `{"ttl_sec":9223372036854775807}`, true); got.Code != http.StatusBadRequest {
		t.Fatalf("oversized TTL: %d %s", got.Code, got.Body)
	}
	claimBody := fmt.Sprintf(`{"code":%q}`, pair.Code)
	claimed := request(http.MethodPost, "/api/pair/claim", claimBody, false)
	var result ClaimResult
	if err := json.Unmarshal(claimed.Body.Bytes(), &result); err != nil || claimed.Code != http.StatusOK ||
		result.Token == "" || result.Token == pairingTestToken || result != (ClaimResult{Token: result.Token, HubName: "工作室", Version: "1.0.0", Scope: PairScopeAdmin}) || claimed.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("public claim: %d %s (%v)", claimed.Code, claimed.Body, err)
	}
	if got := request(http.MethodPost, "/api/pair/claim", claimBody, false); got.Code != http.StatusUnauthorized || got.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("repeated claim: %d %s", got.Code, got.Body)
	}
	if got := request(http.MethodGet, "/api/status", "", true); got.Code != http.StatusOK || strings.Contains(got.Body.String(), pairingTestToken) {
		t.Fatalf("status: %d %s", got.Code, got.Body)
	}
	if got := request(http.MethodPost, "/api/pair/create", `{"ttl_sec":30}`, true); got.Code != http.StatusOK {
		t.Fatalf("creation with TTL: %d %s", got.Code, got.Body)
	}
}

func TestScopedPairingAndWorkerSelf(t *testing.T) {
	cfg := config.Config{
		Token: pairingTestToken, DataDir: t.TempDir(), NodeName: "工作室", GlobalPaused: true,
		WorkerTokens: map[string]string{"static": "static-token"},
	}
	mesh, server := startTokenTestHub(t, cfg)
	create := func(scope string, want int) PairCode {
		t.Helper()
		response := tokenRequest(t, mesh, http.MethodPost, "/api/pair/create", cfg.Token, fmt.Sprintf(`{"scope":%q}`, scope), want)
		var pair PairCode
		if want == http.StatusOK {
			if err := json.Unmarshal(response.Body.Bytes(), &pair); err != nil || pair.Code == "" {
				t.Fatalf("invalid pairing code: %v", err)
			}
		}
		return pair
	}
	claim := func(pair PairCode, scope, nodeID string, want int) ClaimResult {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/pair/claim", strings.NewReader(fmt.Sprintf(
			`{"code":%q,"scope":%q,"node_id":%q}`, pair.Code, scope, nodeID)))
		w := httptest.NewRecorder()
		mesh.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("claim status = %d, want %d", w.Code, want)
		}
		var result ClaimResult
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if want != http.StatusOK && result.Token != "" {
			t.Fatal("failed claim leaked a token")
		}
		if want == http.StatusForbidden && !strings.Contains(w.Body.String(), "only permits worker access") {
			t.Fatal("worker code refusal did not explain the scope")
		}
		return result
	}
	create("invalid", http.StatusBadRequest)
	if pair := create("", http.StatusOK); pair.Scope != PairScopeAdmin {
		t.Fatalf("blank scope = %q, want admin", pair.Scope)
	}
	pair := create(PairScopeWorker, http.StatusOK)
	if pair.Scope != PairScopeWorker {
		t.Fatalf("scope = %q, want worker", pair.Scope)
	}
	claim(pair, PairScopeAdmin, "worker", http.StatusForbidden)
	claim(pair, "invalid", "", http.StatusBadRequest)
	claim(pair, PairScopeWorker, "bad/id", http.StatusBadRequest)
	claim(pair, PairScopeWorker, "static", http.StatusConflict)
	// The earlier refusals leave the same code available to a legacy claimant.
	issued := claim(pair, "", "", http.StatusOK)
	if issued.Scope != PairScopeWorker || !regexp.MustCompile(`^node-[0-9a-f]{8}$`).MatchString(issued.NodeID) ||
		issued.Token == "" || issued.Token == cfg.Token || issued.HubName != cfg.NodeName || issued.Version == "" {
		t.Fatal("worker code did not produce a scoped credential and generated node ID")
	}
	claim(pair, PairScopeWorker, "", http.StatusUnauthorized)
	explicit := claim(create(PairScopeAdmin, http.StatusOK), PairScopeWorker, "worker-b", http.StatusOK)
	if explicit.NodeID != "worker-b" || explicit.Scope != PairScopeWorker || explicit.Token == cfg.Token {
		t.Fatal("admin code did not honor the worker scope")
	}
	for _, endpoint := range []struct{ method, path string }{
		{http.MethodGet, "/api/status"}, {http.MethodGet, "/api/jobs"}, {http.MethodGet, "/api/workflows"},
		{http.MethodGet, "/api/watchdog"}, {http.MethodGet, "/api/events"}, {http.MethodGet, "/api/ssh-hosts"},
		{http.MethodPost, "/api/kill-switch"}, {http.MethodPost, "/api/pair/create"},
		{http.MethodPost, "/api/pair/claim"}, {http.MethodGet, "/api/tokens"},
	} {
		tokenRequest(t, mesh, endpoint.method, endpoint.path, issued.Token, "", http.StatusUnauthorized)
	}
	readSelf := func(token, nodeID string, online bool) {
		t.Helper()
		response := tokenRequest(t, mesh, http.MethodGet, "/api/worker/self?node_id=worker-b", token, "", http.StatusOK)
		var self WorkerSelf
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(response.Body.Bytes(), &self); err != nil || self.NodeID != nodeID ||
			self.HubName != cfg.NodeName || !self.GlobalPaused ||
			json.Unmarshal(response.Body.Bytes(), &fields) != nil || len(fields) != 4 {
			t.Fatalf("unexpected worker summary: %s (%v)", response.Body, err)
		}
		if online {
			if self.Node == nil || self.Node.NodeID != nodeID || !self.Node.Online || !self.Node.Paused {
				t.Fatalf("unexpected worker node: %+v", self.Node)
			}
		} else if self.Node != nil {
			t.Fatalf("summary leaked a node: %+v", self.Node)
		}
	}
	readSelf(issued.Token, issued.NodeID, false)
	readSelf(cfg.Token, "", false)
	registerTestWorker(t, server, explicit.Token, protocol.NodeInfo{NodeID: explicit.NodeID, Role: protocol.Runner})
	active, _ := registerTestWorker(t, server, issued.Token, protocol.NodeInfo{NodeID: issued.NodeID, Role: protocol.Runner})
	readSelf(issued.Token, issued.NodeID, true)
	tokenRequest(t, mesh, http.MethodDelete, "/api/tokens/"+issued.NodeID, cfg.Token, "", http.StatusNoContent)
	assertWorkerClosed(t, active)
	tokenRequest(t, mesh, http.MethodGet, "/api/worker/self", issued.Token, "", http.StatusUnauthorized)
	readSelf(explicit.Token, explicit.NodeID, true)
	mesh.Close()
	server.Close()
	mesh, _ = startTokenTestHub(t, cfg)
	readSelf(explicit.Token, explicit.NodeID, false)
	tokenRequest(t, mesh, http.MethodGet, "/api/worker/self", issued.Token, "", http.StatusUnauthorized)
}

func TestPairReplacementAndExpiry(t *testing.T) {
	mesh := newPairingTestHub(t)
	first := createTestPair(t, mesh)
	second := createTestPair(t, mesh)
	if first.Code == second.Code {
		t.Fatal("replacement reused the active code")
	}
	checkPairClaim(t, mesh, "192.0.2.10:45123", first.Code, http.StatusUnauthorized)
	mesh.mu.Lock()
	mesh.pairing.active.ExpiresAt = time.Now().Add(-time.Second)
	mesh.mu.Unlock()
	checkPairClaim(t, mesh, "192.0.2.10:45124", second.Code, http.StatusUnauthorized)
}

func TestPairIPLockout(t *testing.T) {
	mesh := newPairingTestHub(t)
	pair := createTestPair(t, mesh)
	for i := range 4 {
		checkPairClaim(t, mesh, fmt.Sprintf("192.0.2.10:%d", 40000+i), wrongPairCode(pair.Code), http.StatusUnauthorized)
	}
	checkPairClaim(t, mesh, "[::ffff:192.0.2.10]:45200", wrongPairCode(pair.Code), http.StatusTooManyRequests)
	checkPairClaim(t, mesh, "192.0.2.10:45201", pair.Code, http.StatusTooManyRequests)
	checkPairClaim(t, mesh, "192.0.2.20:45202", pair.Code, http.StatusOK)
	newPair := createTestPair(t, mesh)
	checkPairClaim(t, mesh, "192.0.2.10:45203", newPair.Code, http.StatusTooManyRequests)
	mesh.mu.Lock()
	mesh.pairing.failures["192.0.2.10"] = pairAttempt{lockedUntil: time.Now().Add(-time.Second)}
	mesh.mu.Unlock()
	checkPairClaim(t, mesh, "192.0.2.10:45204", newPair.Code, http.StatusOK)
}

func TestPairGlobalLimit(t *testing.T) {
	mesh := newPairingTestHub(t)
	pair := createTestPair(t, mesh)
	for i := range 10 {
		checkPairClaim(t, mesh, fmt.Sprintf("[2001:db8::%x]:49300", i+1), wrongPairCode(pair.Code), http.StatusUnauthorized)
	}
	checkPairClaim(t, mesh, "[2001:db8::11]:49300", pair.Code, http.StatusUnauthorized)
	newPair := createTestPair(t, mesh)
	checkPairClaim(t, mesh, "[2001:db8::11]:49301", wrongPairCode(newPair.Code), http.StatusUnauthorized)
	checkPairClaim(t, mesh, "[2001:db8::11]:49301", newPair.Code, http.StatusOK)
}

func createTestPair(t *testing.T, mesh *Hub) PairCode {
	t.Helper()
	pair, err := mesh.CreatePairCode(0)
	if err != nil {
		t.Fatal(err)
	}
	return pair
}

func wrongPairCode(code string) string {
	if code == "000000" {
		return "000001"
	}
	return "000000"
}

func checkPairClaim(t *testing.T, mesh *Hub, addr, code string, wantStatus int) {
	t.Helper()
	result, status, err := mesh.ClaimPairCode(addr, code)
	if status != wantStatus || (err == nil) != (wantStatus == http.StatusOK) {
		t.Fatalf("claim from %s: status %d, error %v, want status %d", addr, status, err, wantStatus)
	}
	if wantStatus != http.StatusOK && result != (ClaimResult{}) {
		t.Fatal("failed claim returned credential data")
	}
}
