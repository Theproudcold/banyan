package web_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"banyan/internal/config"
	"banyan/internal/hub"
	"banyan/internal/web"
)

func TestEmbeddedDashboard(t *testing.T) {
	handler := web.Handler()
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/?token=must-not-be-embedded", nil))
	html := rr.Body.String()
	if rr.Code != http.StatusOK || !strings.Contains(rr.Header().Get("Content-Type"), "text/html") ||
		rr.Header().Get("Referrer-Policy") != "no-referrer" || rr.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("dashboard headers: %d %+v", rr.Code, rr.Header())
	}
	for _, marker := range []string{
		"Banyan", "Hub bearer token", "Online nodes", "Output bytes saved", "Global kill switch", "Recent jobs", "Artifact log",
		"mcp_config.json", "config.toml", "Secondary Windows runner", "Linux server node", "sessionStorage",
		"/api/status", "/api/jobs", "/api/kill-switch", "/api/artifacts/",
	} {
		if !strings.Contains(html, marker) {
			t.Errorf("dashboard missing %q", marker)
		}
	}
	for _, forbidden := range []string{"must-not-be-embedded", "<script src=", "<link href="} {
		if strings.Contains(html, forbidden) {
			t.Errorf("dashboard contains %q", forbidden)
		}
	}
	head := httptest.NewRecorder()
	handler.ServeHTTP(head, httptest.NewRequest(http.MethodHead, "/", nil))
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") != rr.Header().Get("Content-Length") {
		t.Fatalf("dashboard HEAD returned %d, %d bytes", head.Code, head.Body.Len())
	}
}

func TestHubMountsPublicDashboardWithBearerAPIs(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = "test-token", t.TempDir()
	server, err := hub.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	for _, tt := range []struct {
		method, path, token string
		status              int
	}{
		{http.MethodGet, "/", "", http.StatusOK},
		{http.MethodGet, "/api/status?token=test-token", "", http.StatusUnauthorized},
		{http.MethodGet, "/api/status", cfg.Token, http.StatusOK},
		{http.MethodGet, "/ws/worker?token=test-token", "", http.StatusUnauthorized},
		{http.MethodPost, "/api/plugins/discover", "", http.StatusUnauthorized},
		{http.MethodPost, "/api/plugins/call", "", http.StatusUnauthorized},
	} {
		t.Run(tt.path, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, nil)
			if tt.token != "" {
				req.Header.Set("Authorization", "Bearer "+tt.token)
			}
			rr := httptest.NewRecorder()
			server.ServeHTTP(rr, req)
			if rr.Code != tt.status {
				t.Fatalf("%s %s returned %d, want %d", tt.method, tt.path, rr.Code, tt.status)
			}
		})
	}
}
