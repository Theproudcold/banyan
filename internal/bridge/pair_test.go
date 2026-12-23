package bridge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"banyan/internal/config"
)

func TestPairWorkerLegacyFallback(t *testing.T) {
	var claims atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/pair/claim" {
			http.NotFound(w, r)
			return
		}
		claims.Add(1)
		var body map[string]string
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 2 || body["code"] != "001234" || body["scope"] != "worker" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected legacy request")
		}
		_, _ = w.Write([]byte(`{"scope":"worker","node_id":"node-12345678","token":"issued"}`))
	}))
	defer server.Close()
	cfg := config.Config{HubURL: server.URL, DataDir: t.TempDir(), Token: "do-not-forward"}
	if _, err := PairWorker(t.Context(), &cfg, "001234", "old", cfg.Token); err != nil || cfg.NodeID != "node-12345678" || cfg.HubPin != "" || cfg.Token != "issued" {
		t.Fatalf("legacy pair failed: %v", err)
	}
	cfg.HubPin = strings.Repeat("a", 64)
	if _, err := PairWorker(t.Context(), &cfg, "001234", "", ""); err == nil || claims.Load() != 1 || cfg.HubPin == "" {
		t.Fatal("pinned connection downgraded")
	}
}
