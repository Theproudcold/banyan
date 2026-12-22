package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"banyan/internal/config"
	"banyan/internal/hub"
)

func TestCLIManagement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.json")
	if err := os.WriteFile(path, []byte(`{"token":"on-disk","future":42,"offload":{"categories":{"docker":"local"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Token, cfg.DataDir = "runtime-token", t.TempDir()
	mesh, err := hub.New(cfg, cliManagement(path, cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	for _, tc := range []struct {
		path, method, body, token string
		code                      int
	}{
		{"config", "GET", "", "wrong", 401},
		{"config", "PATCH", `{"job_retention_days":7}`, "wrong", 401},
		{"config", "PATCH", `{"token":"bad"}`, cfg.Token, 400},
		{"config", "PATCH", `{"watchdog":{"action":"bad"}}`, cfg.Token, 400},
		{"config", "PATCH", `{"offload":{"mode":"manual"},"max_stored_jobs":33}`, cfg.Token, 200},
		{"system", "GET", "", cfg.Token, 200},
		{"system", "POST", `{"action":"service_render"}`, cfg.Token, 200},
		{"system", "POST", `{"action":"upgrade"}`, cfg.Token, 409},
	} {
		req := httptest.NewRequest(tc.method, "/api/management/"+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		mesh.ServeHTTP(w, req)
		if w.Code != tc.code || strings.Contains(w.Body.String(), "on-disk") || strings.Contains(w.Body.String(), cfg.Token) {
			t.Fatalf("%s %s: %d %s", tc.path, tc.body, w.Code, w.Body)
		}
	}
	data, _ := os.ReadFile(path)
	result, err := config.Load(path)
	if err != nil || !strings.Contains(string(data), "future") || result.Token != "on-disk" || result.Offload.Mode != "manual" || result.Offload.Categories.Docker != "local" || result.MaxStoredJobs != 33 || result.JobRetentionDays != 0 || result.Watchdog.Action != "" {
		t.Fatalf("incorrect saved settings: %v", err)
	}
}
