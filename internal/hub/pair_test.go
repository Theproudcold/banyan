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
		result != (ClaimResult{Token: pairingTestToken, HubName: "工作室", Version: "1.0.0"}) || claimed.Header().Get("Cache-Control") != "no-store" {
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
