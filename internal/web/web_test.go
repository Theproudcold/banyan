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
		rr.Header().Get("Referrer-Policy") != "no-referrer" || rr.Header().Get("Cache-Control") != "no-store" ||
		rr.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("dashboard headers: %d %+v", rr.Code, rr.Header())
	}
	if csp := rr.Header().Get("Content-Security-Policy"); csp != "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src blob:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'" {
		t.Fatalf("unexpected dashboard CSP %q", csp)
	}
	for _, marker := range []string{
		`lang="zh-CN"`, `id="gate"`, "连接 Banyan 主机", "访问密钥", "显示密钥", "隐藏密钥",
		`id="workbench" hidden`, "已连接", "连接中断", "锁定", "全部暂停", "恢复分派",
		"在线设备", "运行中任务", "正常接单", "已全局暂停", "日志节省", "桌面就绪", "查看任务", "暂停接单", "恢复接单",
		"任务记录", `id="job-status-filter"`, `id="job-node-filter"`, `id="job-search"`, "scrollIntoView", "event.key === 'Enter'",
		`<dialog class="drawer"`, `role="tablist"`, "任务详情", "摘要", "实时输出", "完整日志", "变更 Diff", "截图", "取消任务",
		`id="job-details"`, "执行步骤", "error_highlights", "changed_files", "diff_artifact_id", "diff_patch_encoding", "atob(",
		`id="auto-scroll"`, `id="stop-live"`, "自动滚动", "AbortController", "getReader()", "event:", "data:",
		"'grep'", "'offset'", "'limit'", "上一页", "下一页", "复制当前页", "image_artifacts",
		`id="image-preview"`, `id="image-download"`, "URL.createObjectURL", "URL.revokeObjectURL",
		`<dialog class="modal"`, "添加设备 / 客户端接入", "主机地址", "mcp_config.json", "config.toml", "Windows 副机", "Linux 服务器",
		"一键复制配置", "已复制 ✓", "YOUR_TOKEN", "snippet(templateIndex, token)",
		"/api/status", "/api/jobs?limit=50", "/api/jobs/", "/api/kill-switch", "/api/artifacts/", "/stream", "/cancel", "/raw",
		"sessionStorage", "history.replaceState", "searchParams.delete('token')", "Authorization: 'Bearer ' + token",
		"prefers-reduced-motion", "150ms cubic-bezier(.2,.8,.2,1)",
	} {
		if !strings.Contains(html, marker) {
			t.Errorf("dashboard missing %q", marker)
		}
	}
	for _, forbidden := range []string{"must-not-be-embedded", "<script src=", "<link href=", "innerHTML"} {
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
		{http.MethodGet, "/api/jobs/missing/stream", "", http.StatusUnauthorized},
		{http.MethodPost, "/api/jobs/missing/cancel", "", http.StatusUnauthorized},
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
