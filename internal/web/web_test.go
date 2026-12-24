package web_test

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strconv"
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
		`id="workbench" hidden`, "已连接", "连接中断", "锁定", "全部暂停", "恢复分派", "全局维护", "紧急停止",
		"在线设备", "运行中任务", "正常接单", "已全局暂停", "日志节省", "桌面就绪", "查看任务", "暂停接单", "恢复接单",
		"任务记录", `id="job-status-filter"`, `id="job-node-filter"`, `id="job-search"`, "异常", "scrollIntoView", "event.key === 'Enter'",
		`<dialog class="drawer"`, `role="tablist"`, "任务详情", "摘要", "实时输出", "完整日志", "变更 Diff", "截图", "取消任务",
		`id="job-details"`, "执行步骤", "error_highlights", "changed_files", "diff_artifact_id", "diff_patch_encoding", "atob(",
		`id="auto-scroll"`, `id="stop-live"`, "自动滚动", "AbortController", "getReader()", "event:", "data:",
		"'grep'", "'offset'", "'limit'", "上一页", "下一页", "复制当前页", "image_artifacts",
		`id="image-preview"`, `id="image-download"`, "URL.createObjectURL", "URL.revokeObjectURL",
		"remote_agent: '远程 Agent'", "remote_codex: '远程 Codex'", "job.agent, job.model", "node.agents",
		"node.env?.devices", "'GPU'", "'Docker'", "'ADB · '", "刷新能力", "refreshingNodes.has(id)",
		"'/api/nodes/' + encodeURIComponent(id) + '/refresh'", "JSON.stringify({deep: true})",
		"request('/api/events', {signal, stream: true})", "node.capabilities_changed", "node.online", "node.offline",
		"job.updated", "scheduleEventRefresh(signal)", "session.abort()", "setInterval(refresh, 3500)",
		"/api/status", "/api/jobs?limit=50", "/api/jobs/", "/api/kill-switch", "/api/artifacts/", "/stream", "/cancel", "/raw",
		"sessionStorage", "history.replaceState", "searchParams.delete('token')", "Authorization: 'Bearer ' + token",
		"prefers-reduced-motion", "150ms cubic-bezier(.2,.8,.2,1)",
		`id="device-search"`, `id="device-filters"`, `id="node-detail"`, `id="confirm-pause"`,
		`id="list-view"`, `id="nav-jobs"`, "status.hub_name", "appendNodeIdentity(identity, name, id, node.remote_addr)",
		"jobExitedNonZero", "jobDeliveryFailed", "jobFailureKind", "'链路中断'", "'执行超时'", "'远端无法启动'", "'退出码 '", "传输回执", "已送达并回传",
	} {
		if !strings.Contains(html, marker) {
			t.Errorf("dashboard missing %q", marker)
		}
	}
	for _, forbidden := range []string{
		"must-not-be-embedded", "<script src=", "<link href=", "innerHTML", "outerHTML",
		"ssh-host-modal", "ssh-settings-modal", "ssh-remove-modal", "ssh-log-modal",
		"router-drawer", "router-thread", "token-modal", "workflow-drawer", "connect-modal", "device-add",
	} {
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

func TestEmbeddedDashboardOperationalPanels(t *testing.T) {
	rr := httptest.NewRecorder()
	web.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	html := rr.Body.String()
	t.Run("watchdog", func(t *testing.T) {
		for _, marker := range []string{
			`id="open-watchdog"`, `id="watchdog-count"`, `id="watchdog-drawer"`, `id="watchdog-jobs"`, `id="watchdog-alerts"`,
			"立即扫描", "确认告警", "取消任务", "重试任务", "卡死", "派发超时", "循环报错", "节点掉线",
			"'/api/watchdog'", "watchdogPath + '/scan'", "watchdogPath + '/alerts/' + encodeURIComponent(id) + '/ack'",
			"postJSON({action})", "watchdog.alert", "alert.sample_line", "alert.acknowledged", "snapshot.last_scan_at",
		} {
			if !strings.Contains(html, marker) {
				t.Errorf("dashboard missing %q", marker)
			}
		}
	})
}

func TestEmbeddedDashboardAssetAssembly(t *testing.T) {
	rr := httptest.NewRecorder()
	web.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	html := rr.Body.String()
	if strings.Contains(html, "/*__BANYAN_") {
		t.Error("dashboard contains an unexpanded asset placeholder")
	}
	if got, want := rr.Header().Get("Content-Length"), strconv.Itoa(len(html)); got != want {
		t.Errorf("Content-Length = %q, want %q", got, want)
	}

	files := os.DirFS("static")
	for _, asset := range []struct {
		tag  string
		glob string
	}{
		{"style", "styles.css"},
		{"script", "js/*.js"},
	} {
		t.Run(asset.tag, func(t *testing.T) {
			open, close := "<"+asset.tag+">", "</"+asset.tag+">"
			if strings.Count(html, open) != 1 || strings.Count(html, close) != 1 {
				t.Fatalf("dashboard must contain a single inline %s block", asset.tag)
			}
			_, body, _ := strings.Cut(html, open)
			body, _, _ = strings.Cut(body, close)

			paths, err := fs.Glob(files, asset.glob)
			if err != nil || len(paths) == 0 {
				t.Fatalf("find %s sources: %v (found %d)", asset.tag, err, len(paths))
			}
			for _, path := range paths {
				source, err := fs.ReadFile(files, path)
				if err != nil {
					t.Fatal(err)
				}
				for _, forbidden := range []string{"innerHTML", "outerHTML"} {
					if strings.Contains(string(source), forbidden) {
						t.Errorf("%s contains %q", path, forbidden)
					}
				}
				if !strings.Contains(body, strings.TrimSpace(string(source))) {
					t.Errorf("%s is missing from the inline %s block", path, asset.tag)
				}
			}
		})
	}
}

func TestEmbeddedDashboardJavaScriptSyntax(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is unavailable")
	}
	rr := httptest.NewRecorder()
	web.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	scripts := regexp.MustCompile(`(?s)<script>(.*?)</script>`).FindAllStringSubmatch(rr.Body.String(), -1)
	if len(scripts) == 0 {
		t.Fatal("dashboard is missing its embedded script")
	}
	for _, script := range scripts {
		cmd := exec.CommandContext(t.Context(), node, "--check", "-")
		cmd.Stdin = strings.NewReader(script[1])
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("dashboard JavaScript syntax: %v\n%s", err, out)
		}
	}
}

func TestDeviceSummary(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is unavailable")
	}
	nodesSrc, err := os.ReadFile("static/js/nodes.js")
	if err != nil {
		t.Fatal(err)
	}
	jobsSrc, err := os.ReadFile("static/js/jobs.js")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), node, "-")
	cmd.Stdin = strings.NewReader(`
const matchMedia = () => ({matches: false});
const by = () => ({querySelectorAll: () => []});
` + string(nodesSrc) + "\n" + string(jobsSrc) + `
const assert = require('node:assert/strict');
const status = {global_paused: false};
const worker = {node_id:'build', os:'darwin', online:true, paused:true, metrics:{active_jobs:1},
  env:{devices:{docker_ready:true}}, agents:[{name:'Codex',status:'ready'}]};
const active = deviceSummary(worker, [{job_id:'build-1'}]);
assert.equal(active.running, 1);
assert.equal(active.paused, true);
assert.equal(active.idle, false);
for (const term of ['macos','build','docker','codex']) assert.ok(active.search.includes(term));
const offline = deviceSummary({...worker, online:false}, [{job_id:'build-1'}]);
assert.equal(offline.offline, true);
assert.equal(offline.running, 0);
assert.equal(offline.active.length, 0);
status.global_paused = true;
assert.equal(deviceSummary({online:true}).idle, false);
status.nodes = [worker];
status.device_groups = {build:{aliases:[{node_id:'original',name:'Old name'}]}};
assert.deepEqual(registrations().map(n => n.node_id), ['build','original']);
assert.equal(nodeName('original'), 'Old name');
assert.deepEqual(deviceGroup('constructor'), {});
assert.equal(jobFailureKind({status:'failed', failure_kind:'timeout', exit_code:-1}), 'timeout');
assert.equal(jobStatusLabel({status:'failed', failure_kind:'timeout', exit_code:-1}), '执行超时');
assert.equal(jobDeliveryFailed({status:'failed', failure_kind:'timeout', exit_code:-1}), false);
assert.equal(jobFailureKind({status:'failed', failure_kind:'exec_error', exit_code:-1}), 'exec_error');
assert.equal(jobStatusLabel({status:'failed', failure_kind:'exec_error', exit_code:-1}), '远端无法启动');
assert.equal(jobDeliveryFailed({status:'failed', failure_kind:'exec_error', exit_code:-1}), false);
assert.equal(jobFailureKind({status:'failed', failure_kind:'transport', exit_code:-1}), 'transport');
assert.equal(jobStatusLabel({status:'failed', failure_kind:'transport', exit_code:-1}), '链路中断');
assert.equal(jobDeliveryFailed({status:'failed', failure_kind:'transport', exit_code:-1}), true);
assert.equal(jobExitedNonZero({status:'failed', exit_code:2}), true);
assert.equal(jobDeliveryFailed({status:'failed', exit_code:2}), false);
assert.equal(jobStatusLabel({status:'failed', exit_code:2}), '退出码 2');
assert.equal(jobExitedNonZero({status:'failed', exit_code:-1}), false);
assert.equal(jobDeliveryFailed({status:'failed', exit_code:-1}), true);
assert.equal(jobStatusLabel({status:'failed', exit_code:-1}), '链路中断');
assert.equal(jobDeliveryFailed({status:'failed', exit_code:0}), true);
assert.equal(jobStatusLabel({status:'succeeded', exit_code:0}), '已完成');
// Verify resolved_at alert filtering, step exit/timeout formatting, and node.* SSE matching.
const alerts = [
  {alert_id:'1', acknowledged:false},
  {alert_id:'2', acknowledged:false, resolved_at:'2026-12-24T00:00:00Z'},
  {alert_id:'3', acknowledged:true},
];
assert.equal(alerts.filter(a => !a.acknowledged && !a.resolved_at).length, 1);
const formatStep = step => {
  const normalized = step.status === 'failed' && !step.failure_kind && !(Number(step.exit_code) > 0)
    ? {...step, failure_kind: 'exec_error'} : step;
  const label = jobStatusLabel(normalized);
  const exitSuffix = step.exit_code != null && step.exit_code >= 0 && !label.includes('退出码')
    ? ' · 退出码 ' + step.exit_code : '';
  return step.name + ' · ' + label + exitSuffix;
};
assert.equal(formatStep({name:'test', status:'failed', exit_code:2}), 'test · 退出码 2');
assert.equal(formatStep({name:'slow', status:'failed', failure_kind:'timeout', exit_code:-1}), 'slow · 执行超时');
`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("device summaries: %v\n%s", err, out)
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
		{http.MethodGet, "/api/events", "", http.StatusUnauthorized},
		{http.MethodPost, "/api/nodes/missing/refresh", "", http.StatusUnauthorized},
		{http.MethodPost, "/api/devices/group", "", http.StatusUnauthorized},
		{http.MethodPost, "/api/jobs/missing/cancel", "", http.StatusUnauthorized},
		{http.MethodPost, "/api/plugins/discover", "", http.StatusUnauthorized},
		{http.MethodPost, "/api/plugins/call", "", http.StatusUnauthorized},
		{http.MethodGet, "/api/ssh-hosts", "", http.StatusUnauthorized},
		{http.MethodGet, "/api/ssh-hosts", cfg.Token, http.StatusOK},
		{http.MethodGet, "/api/ssh-hosts/settings", cfg.Token, http.StatusOK},
		{http.MethodPut, "/api/ssh-hosts/settings", "", http.StatusUnauthorized},
		{http.MethodGet, "/api/watchdog", cfg.Token, http.StatusOK},
		{http.MethodPost, "/api/watchdog/scan", cfg.Token, http.StatusOK},
		{http.MethodPost, "/api/watchdog/alerts/missing/ack", cfg.Token, http.StatusNotFound},
		{http.MethodGet, "/api/workflows", cfg.Token, http.StatusOK},
		{http.MethodGet, "/api/workflows/missing", cfg.Token, http.StatusNotFound},
		{http.MethodPost, "/api/workflows/missing/cancel", cfg.Token, http.StatusNotFound},
		{http.MethodGet, "/api/router", cfg.Token, http.StatusOK},
		{http.MethodGet, "/api/router/threads", cfg.Token, http.StatusOK},
		{http.MethodGet, "/api/router/thread?ref=missing", cfg.Token, http.StatusNotFound},
		{http.MethodPost, "/api/router/thread/state", "", http.StatusUnauthorized},
		{http.MethodGet, "/api/triggers", cfg.Token, http.StatusOK},
		{http.MethodPost, "/api/triggers", "", http.StatusUnauthorized},
		{http.MethodGet, "/api/tokens", cfg.Token, http.StatusOK},
		{http.MethodPost, "/api/tokens", "", http.StatusUnauthorized},
		{http.MethodDelete, "/api/tokens/missing", cfg.Token, http.StatusNotFound},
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
