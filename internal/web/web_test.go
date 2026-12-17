package web_test

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"slices"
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
		"remote_agent: '远程 Agent'", "remote_codex: '远程 Codex'", "job.agent, job.model", "node.agents",
		"node.env?.devices", "'GPU'", "'Docker'", "'ADB · '", "刷新能力", "refreshingNodes.has(id)",
		"'/api/nodes/' + encodeURIComponent(id) + '/refresh'", "JSON.stringify({deep: true})",
		"request('/api/events', {signal, stream: true})", "node.capabilities_changed", "node.online", "node.offline",
		"job.updated", "scheduleEventRefresh(signal)", "session.abort()", "setInterval(refresh, 3500)",
		"/api/status", "/api/jobs?limit=50", "/api/jobs/", "/api/kill-switch", "/api/artifacts/", "/stream", "/cancel", "/raw",
		"sessionStorage", "history.replaceState", "searchParams.delete('token')", "Authorization: 'Bearer ' + token",
		"prefers-reduced-motion", "150ms cubic-bezier(.2,.8,.2,1)",
		`id="open-ssh-host"`, `id="open-ssh-settings"`, `id="ssh-host-modal"`, `id="ssh-settings-modal"`,
		`id="ssh-remove-modal"`, `id="ssh-log-modal"`, "添加 SSH 云主机", "默认远端下载镜像", "从 Hub 的 SSH 配置导入",
		"已保存凭据，留空保持不变", "清除已保存凭据", "测试连接", "保存并连接", "保存配置", "高级设置",
		"确认并信任此主机指纹", "主机指纹与已信任的记录不符", "SSH 穿透", "SSH 直连", "重新部署", "SSH 日志",
		"来自 banyan.json", "同时卸载远端服务并清理远端配置和二进制",
		"'/api/ssh-hosts'", "sshPath + '/ssh-config'", "sshPath + '/settings'", "sshPath + '/test'", "'?cleanup_remote='",
		"effective_binary_mirror_url", "default_binary_mirror_url", "secret_backend", "recent_stderr", "deploy_note",
		"host_key_authorized", "host_key_fingerprint", "systemd_user_ok", "hosts.get(node.node_id)",
		"deviceSummary({node_id: host.config.id}, host)", "offlineSSHCard(host, node.remote_addr)",
		"id=\"device-search\"", "id=\"device-filters\"", "id=\"node-detail\"", "id=\"confirm-pause\"",
		"id=\"list-view\"", "id=\"nav-jobs\"", "id=\"pair-role\"", "api('/api/pair/create', postJSON({scope}))",
		"status.hub_name", "appendNodeIdentity(identity, name, id, node.remote_addr)",
	} {
		if !strings.Contains(html, marker) {
			t.Errorf("dashboard missing %q", marker)
		}
	}
	_, options, found := strings.Cut(html, `id="connect-options"`)
	if !found {
		t.Fatal("missing connect options")
	}
	options, _, _ = strings.Cut(options, "</div>")
	var labels []string
	for _, match := range regexp.MustCompile(`<button[^>]*>([^<]+)</button>`).FindAllStringSubmatch(options, -1) {
		labels = append(labels, match[1])
	}
	if want := []string{"Antigravity (mcp_config.json)", "Codex (config.toml)", "Claude Code (~/.claude.json)",
		"Gemini CLI (~/.gemini/settings.json)", "Cursor (~/.cursor/mcp.json)", "Windows 副机", "Linux 服务器"}; !slices.Equal(labels, want) {
		t.Fatalf("connect options = %q, want %q", labels, want)
	}
	for _, forbidden := range []string{"must-not-be-embedded", "<script src=", "<link href=", "innerHTML", "outerHTML"} {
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
	for _, panel := range []struct {
		name    string
		markers []string
	}{
		{"watchdog", []string{
			`id="open-watchdog"`, `id="watchdog-count"`, `id="watchdog-drawer"`, `id="watchdog-jobs"`, `id="watchdog-alerts"`,
			"立即扫描", "确认告警", "取消任务", "重试任务", "卡死", "派发超时", "循环报错", "节点掉线",
			"'/api/watchdog'", "watchdogPath + '/scan'", "watchdogPath + '/alerts/' + encodeURIComponent(id) + '/ack'",
			"postJSON({action})", "watchdog.alert", "alert.sample_line", "alert.acknowledged", "snapshot.last_scan_at",
		}},
		{"workflows", []string{
			`id="job-views"`, "单次任务", `id="workflow-box"`, `id="workflow-drawer"`, `id="workflow-stages"`,
			"顺序接力 (relay)", "并行对比 (fanout)", "取消工作流", `id="file-overlaps"`, "workflow.file_overlaps",
			"workflow.updated", "'/api/workflows'", "workflowPath + '/' + encodeURIComponent(id)",
			"workflowPath + '/' + encodeURIComponent(id) + '/cancel'", "jobLink(stage.job_id", "stage.changed_files",
		}},
		{"router", []string{
			`id="open-router"`, `id="router-drawer"`, `id="router-threads"`, `id="router-thread"`, `id="router-triggers"`,
			"活跃线程", "触发历史", "发送测试触发", `name="source"`, `name="event_type"`, `name="repo"`,
			`name="thread_ref"`, `name="title"`, `name="body"`, `id="trigger-result"`,
			"'/api/router'", "routerPath + '/threads'", "routerPath + '/thread?'", "new URLSearchParams({ref: threadRef})",
			"routerPath + '/thread/state'", "postJSON({thread_ref: ref, status})", "subject: fields.get('title')",
			"'/api/triggers'", "api(triggerPath, {...postJSON(input)", "thread.updated", "event.startsWith('router.')", "event.startsWith('trigger.')",
		}},
		{"tokens", []string{
			`id="open-tokens"`, `id="token-modal"`, `id="token-list"`, `name="node_id"`, `id="token-issued"`, `id="token-value"`,
			"来自配置文件", "动态签发", "明文仅展示本次", "复制 Token", "复制初始化命令", "吊销并断开",
			"'/api/tokens'", "postJSON({node_id: nodeID})", "tokenPath + '/' + encodeURIComponent(nodeID)", "method: 'DELETE'",
			"info.source === 'config'", "info.source === 'store'", "info.created_at", "window.confirm(", " --node-id ",
		}},
	} {
		t.Run(panel.name, func(t *testing.T) {
			for _, marker := range panel.markers {
				if !strings.Contains(html, marker) {
					t.Errorf("dashboard missing %q", marker)
				}
			}
		})
	}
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
	source, err := os.ReadFile("static/js/nodes.js")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), node, "-")
	cmd.Stdin = strings.NewReader(string(source) + `
const assert = require('node:assert/strict');
const status = {global_paused: false};
const sshTarget = host => host.config.host;
const worker = {node_id:'build', os:'darwin', online:true, paused:true, metrics:{active_jobs:1},
  env:{devices:{docker_ready:true}}, agents:[{name:'Codex',status:'ready'}]};
const active = deviceSummary(worker, null, [{job_id:'build-1'}]);
assert.equal(active.running, 1);
assert.equal(active.paused, true);
assert.equal(active.idle, false);
for (const term of ['macos','build','docker','codex']) assert.ok(active.search.includes(term));
const offline = deviceSummary({...worker, online:false}, null, [{job_id:'build-1'}]);
assert.equal(offline.offline, true);
assert.equal(offline.running, 0);
assert.equal(offline.active.length, 0);
const ssh = deviceSummary({node_id:'cloud'}, {config:{id:'cloud',host:'example.test',name:'Runner'}});
assert.ok(ssh.offline && ssh.search.includes('example.test'));
assert.equal(ssh.name,'Runner');
status.global_paused = true;
assert.equal(deviceSummary({online:true}).idle, false);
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
