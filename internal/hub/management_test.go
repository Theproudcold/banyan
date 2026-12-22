package hub

import (
	"banyan/internal/config"
	"banyan/internal/protocol"
	"net/http/httptest"
	"testing"
)

func TestRemoveNodeManagement(t *testing.T) {
	h, err := New(config.Config{DataDir: t.TempDir(), Token: "admin", WorkerTokens: map[string]string{"fixed": "fixed-token"}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err := h.IssueWorkerToken("paired"); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.nodes["paired"] = protocol.NodeInfo{NodeID: "paired"}
	h.inflight["paired"] = map[string]bool{"running": true}
	h.mu.Unlock()
	remove := func(id, token string, code int) {
		t.Helper()
		req := httptest.NewRequest("DELETE", "/api/nodes/"+id, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatalf("remove %s: %d %s", id, w.Code, w.Body)
		}
	}
	remove("paired", "wrong", 401)
	remove("fixed", "admin", 409)
	remove("paired", "admin", 409)
	h.mu.Lock()
	delete(h.inflight, "paired")
	h.mu.Unlock()
	remove("paired", "admin", 204)
	remove("paired", "admin", 404)
	if len(h.Status().Nodes) != 0 {
		t.Fatal("removed node still visible")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.tokens.issued["paired"]; ok {
		t.Fatal("credential survived removal")
	}
}
