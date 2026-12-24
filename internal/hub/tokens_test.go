package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/ws"
)

func TestWorkerTokenLifecycle(t *testing.T) {
	cfg := config.Config{Token: "test-admin", DataDir: t.TempDir(), WorkerTokens: map[string]string{"z-static": "test-static"}}
	mesh, server := startTokenTestHub(t, cfg)
	issue := func(h *Hub, body string) IssuedToken {
		t.Helper()
		response := tokenRequest(t, h, http.MethodPost, "/api/tokens", cfg.Token, body, http.StatusCreated)
		var result IssuedToken
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		secret, err := hex.DecodeString(result.Token)
		if response.Header().Get("Cache-Control") != "no-store" || err != nil || len(secret) != 32 || result.NodeID != "runner east" || result.CreatedAt.IsZero() {
			t.Fatalf("invalid issuance response with status %d", response.Code)
		}
		return result
	}
	for _, id := range []string{"", "  ", "a/b", "a\x00b", "\trunner", strings.Repeat("x", 129)} {
		body, err := json.Marshal(map[string]string{"node_id": id})
		if err != nil {
			t.Fatal(err)
		}
		tokenRequest(t, mesh, http.MethodPost, "/api/tokens", cfg.Token, string(body), http.StatusBadRequest)
	}
	tokenRequest(t, mesh, http.MethodPost, "/api/tokens", cfg.Token, `{"node_id":"z-static"}`, http.StatusConflict)
	issued := issue(mesh, `{"node_id":" runner east "}`)
	for _, endpoint := range []struct{ method, path string }{
		{http.MethodGet, "/api/status"}, {http.MethodGet, "/api/jobs"}, {http.MethodGet, "/api/tokens"},
		{http.MethodPost, "/api/pair/claim"}, {http.MethodPost, "/api/tokens"},
		{http.MethodDelete, "/api/tokens/runner%20east"},
	} {
		tokenRequest(t, mesh, endpoint.method, endpoint.path, issued.Token, "", http.StatusUnauthorized)
	}
	listing := tokenRequest(t, mesh, http.MethodGet, "/api/tokens", cfg.Token, "", http.StatusOK)
	var infos []map[string]json.RawMessage
	if err := json.Unmarshal(listing.Body.Bytes(), &infos); err != nil || len(infos) != 2 ||
		len(infos[0]) != 3 || string(infos[0]["node_id"]) != `"runner east"` || string(infos[0]["source"]) != `"store"` || infos[0]["created_at"] == nil ||
		len(infos[1]) != 2 || string(infos[1]["node_id"]) != `"z-static"` || string(infos[1]["source"]) != `"config"` {
		t.Fatalf("unexpected token listing shape: %v", err)
	}
	path := filepath.Join(cfg.DataDir, "tokens.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(issued.Token))
	var records []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &records); err != nil || len(records) != 1 || len(records[0]) != 3 ||
		string(records[0]["node_id"]) != `"runner east"` || string(records[0]["hash"]) != `"`+hex.EncodeToString(digest[:])+`"` || records[0]["created_at"] == nil {
		t.Fatalf("unexpected persisted token record shape: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("token store permissions: %o", info.Mode().Perm())
		}
	}

	registerTestWorker(t, server, cfg.WorkerTokens["z-static"], protocol.NodeInfo{NodeID: "z-static", Role: protocol.Runner})
	tokenRequest(t, mesh, http.MethodDelete, "/api/tokens/z-static", cfg.Token, "", http.StatusConflict)
	wrongNode := dialTokenWorker(t, server, issued.Token)
	sendTestWorker(t, wrongNode, protocol.Register, "", "other", protocol.NodeInfo{NodeID: "other", Role: protocol.Runner})
	assertWorkerClosed(t, wrongNode)
	if online := mesh.OnlineNodeCount(); online != 1 {
		t.Fatalf("wrong node registered: %d workers online", online)
	}

	mesh.Close()
	server.Close()
	mesh, server = startTokenTestHub(t, cfg)
	node := protocol.NodeInfo{NodeID: issued.NodeID, Role: protocol.Runner}
	active, _ := registerTestWorker(t, server, issued.Token, node)
	pending := dialTokenWorker(t, server, issued.Token)
	rotated := issue(mesh, `{"node_id":"runner east"}`)
	assertWorkerClosed(t, active)
	assertWorkerClosed(t, pending)
	assertWorkerUnauthorized(t, server, issued.Token)

	active, _ = registerTestWorker(t, server, rotated.Token, node)
	tokenRequest(t, mesh, http.MethodDelete, "/api/tokens/runner%20east", cfg.Token, "", http.StatusNoContent)
	assertWorkerClosed(t, active)
	if online := mesh.OnlineNodeCount(); online != 0 {
		t.Fatalf("revoked worker still online: %d", online)
	}
	tokenRequest(t, mesh, http.MethodDelete, "/api/tokens/runner%20east", cfg.Token, "", http.StatusNotFound)
	assertWorkerUnauthorized(t, server, rotated.Token)

	issued = issue(mesh, `{"node_id":"runner east"}`)
	adminWorker, _ := registerTestWorker(t, server, cfg.Token, node)
	tokenRequest(t, mesh, http.MethodDelete, "/api/tokens/runner%20east", cfg.Token, "", http.StatusNoContent)
	assertWorkerUnauthorized(t, server, issued.Token)
	if err := adminWorker.WritePing([]byte("admin")); err != nil || mesh.OnlineNodeCount() != 1 {
		t.Fatalf("revocation disconnected the admin worker: %v", err)
	}
	mesh.Close()
	server.Close()
	_, server = startTokenTestHub(t, cfg)
	assertWorkerUnauthorized(t, server, issued.Token)
}

func TestWorkerTokenConfigurationValidation(t *testing.T) {
	for _, tokens := range []map[string]string{
		{" ": "worker"}, {"node": "\t"}, {"node": "admin"}, {"a": "shared", "b": "shared"},
	} {
		mesh, err := New(config.Config{Token: "admin", DataDir: t.TempDir(), WorkerTokens: tokens})
		if err == nil {
			mesh.Close()
			t.Fatal("invalid worker token configuration accepted")
		}
	}
}

func TestAuthLockoutAndReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mesh, err := New(config.Config{Token: "admin", DataDir: t.TempDir(), WorkerTokens: map[string]string{"node": "worker"}})
		if err != nil {
			t.Fatal(err)
		}
		defer mesh.Close()
		request := func(addr, path, token string, want int) {
			t.Helper()
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.RemoteAddr = addr
			r.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			mesh.ServeHTTP(w, r)
			if w.Code != want || (want == http.StatusTooManyRequests && w.Header().Get("Retry-After") != "60") {
				t.Fatalf("%s from %s: status %d, Retry-After %q, want status %d", path, addr, w.Code, w.Header().Get("Retry-After"), want)
			}
		}
		failures := func() {
			t.Helper()
			for i := range 19 {
				request(fmt.Sprintf("192.0.2.10:%d", 45000+i), "/api/status", "invalid", http.StatusUnauthorized)
			}
		}
		failures()
		request("192.0.2.10:56000", "/api/status", "admin", http.StatusOK)
		failures()
		// A valid worker bearer passes auth, then the missing upgrade headers cause 400.
		request("192.0.2.10:56001", "/ws/worker", "worker", http.StatusBadRequest)
		failures()
		request("[::ffff:192.0.2.10]:56002", "/ws/worker", "invalid", http.StatusTooManyRequests)
		request("192.0.2.20:56003", "/api/status", "admin", http.StatusOK)
		time.Sleep(59 * time.Second)
		request("192.0.2.10:56004", "/api/status", "admin", http.StatusTooManyRequests)
		time.Sleep(time.Second)
		request("192.0.2.10:56005", "/api/status", "invalid", http.StatusUnauthorized)
		request("192.0.2.10:56006", "/api/status", "admin", http.StatusOK)
	})
}

func startTokenTestHub(t *testing.T, cfg config.Config) (*Hub, *httptest.Server) {
	t.Helper()
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mesh)
	t.Cleanup(server.Close)
	t.Cleanup(mesh.Close)
	return mesh, server
}

func tokenRequest(t *testing.T, mesh *Hub, method, path, token, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	mesh.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s %s: status %d, want %d", method, path, w.Code, want)
	}
	return w
}

func dialTokenWorker(t *testing.T, server *httptest.Server, token string) *ws.Conn {
	t.Helper()
	conn, err := ws.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/worker", http.Header{"Authorization": {"Bearer " + token}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func assertWorkerClosed(t *testing.T, conn *ws.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.ReadText(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected closed worker connection, got %v", err)
	}
}

func assertWorkerUnauthorized(t *testing.T, server *httptest.Server, token string) {
	t.Helper()
	conn, err := ws.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http")+"/ws/worker", http.Header{"Authorization": {"Bearer " + token}})
	if conn != nil {
		_ = conn.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "401 Unauthorized") {
		t.Fatalf("worker handshake should be unauthorized, got %v", err)
	}
}

func TestStaticAndIssuedTokenIDConflictRejected(t *testing.T) {
	dir := t.TempDir()
	adminDigest := sha256.Sum256([]byte("admin-secret"))
	issuedDigest := sha256.Sum256([]byte("issued-secret"))
	staticDigest := sha256.Sum256([]byte("static-secret"))
	records := []tokenRecord{{
		Access: Access{Scope: PairScopeAdmin}, NodeID: "shared-id",
		Hash: hex.EncodeToString(issuedDigest[:]), CreatedAt: time.Now().UTC(),
	}}
	raw, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tokens.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openTokenStore(dir, map[string]string{"shared-id": "static-secret"}, adminDigest); err == nil {
		t.Fatal("openTokenStore accepted overlapping static and issued node_id")
	}
	// Verify match never leaks issued Access onto a static token even if constructed directly.
	store := &TokenStore{
		configured: map[string][sha256.Size]byte{"shared-id": staticDigest},
		issued:     map[string]storedToken{"shared-id": {Access: Access{Scope: PairScopeAdmin}, digest: issuedDigest}},
	}
	cred, ok := store.match(staticDigest)
	if !ok || cred.nodeID != "shared-id" || cred.Access != (Access{}) {
		t.Fatalf("static match inherited issued access: %+v ok=%v", cred, ok)
	}
}

func TestRemoveNodeCleansLinksAndTransitions(t *testing.T) {
	mesh, server := startTokenTestHub(t, config.Config{Token: "admin-secret", DataDir: t.TempDir()})
	const id = "paired-node-cleanup"
	if _, err := mesh.IssueWorkerToken(id); err != nil {
		t.Fatal(err)
	}
	mesh.mu.Lock()
	mesh.nodes[id] = protocol.NodeInfo{NodeID: id}
	mesh.links[id] = &linkHistory{}
	mesh.nodeOfflineAt[id] = time.Now().UTC()
	mesh.mu.Unlock()
	_ = mesh.nodeTransition(id)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, server.URL+"/api/nodes/"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer admin-secret")
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /api/nodes/%s = %d, want 204", id, resp.StatusCode)
	}
	mesh.mu.Lock()
	_, hasNode := mesh.nodes[id]
	_, hasLink := mesh.links[id]
	_, hasOffline := mesh.nodeOfflineAt[id]
	mesh.mu.Unlock()
	_, hasTransition := mesh.nodeTransitions.Load(id)
	if hasNode || hasLink || hasOffline || hasTransition {
		t.Fatalf("node state leaked after removal: node=%v link=%v offline=%v transition=%v", hasNode, hasLink, hasOffline, hasTransition)
	}
}
