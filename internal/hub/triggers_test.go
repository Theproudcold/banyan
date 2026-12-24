package hub

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"banyan/internal/config"
	"banyan/internal/protocol"
)

func webhookSignature(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func postTriggerTest(t *testing.T, mesh *Hub, path, body string, headers http.Header, expected int, result any) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
	req.Header = headers.Clone()
	w := httptest.NewRecorder()
	mesh.ServeHTTP(w, req)
	if w.Code != expected || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("POST %s = %d (%s), want %d with JSON: %s", path, w.Code, w.Header().Get("Content-Type"), expected, w.Body)
	}
	if result != nil {
		if err := json.Unmarshal(w.Body.Bytes(), result); err != nil {
			t.Fatalf("decode POST %s: %v (%s)", path, err, w.Body)
		}
	}
}

func TestGenericTriggerHTTP(t *testing.T) {
	cfg := newRouterTestConfig(t)
	repo := agentFixtureRepo(t)
	cfg.Router.Rules = []config.RouterRule{
		{Name: "agent", EventTypes: []string{"start"}, RepoPath: repo, Agent: "fixture"},
		{Name: "semantic", EventTypes: []string{"semantic"}, SemanticFilter: true},
		{Name: "workflow", EventTypes: []string{"workflow"}, RepoPath: repo, WorkflowMode: protocol.WorkflowRelay,
			Stages: []protocol.WorkflowStageSpec{{Agent: "offline-agent"}}},
		{Name: "no worker", EventTypes: []string{"unavailable"}, RepoPath: repo, Agent: "offline-agent"},
	}
	mesh, server := newRouterTestHub(t, cfg, WithRouterDecider(routerDeciderFunc(func(context.Context, protocol.TriggerEvent, config.RouterRule, []string) (RouterDecision, error) {
		return RouterDecision{Action: "ignore", Reason: "outside scope"}, nil
	})))
	const path = "/api/triggers"
	auth := http.Header{"Authorization": {"Bearer " + cfg.Token}}
	body := `{"source":"custom","event_type":"start","thread_ref":"http-trigger","dedupe_key":"once"}`
	postTriggerTest(t, mesh, path, body, nil, http.StatusUnauthorized, nil)
	postTriggerTest(t, mesh, path, body, http.Header{"Authorization": {"Bearer wrong"}}, http.StatusUnauthorized, nil)
	postTriggerTest(t, mesh, path, "null", auth, http.StatusBadRequest, nil)
	postTriggerTest(t, mesh, path, body+"{}", auth, http.StatusBadRequest, nil)
	postTriggerTest(t, mesh, path, body+strings.Repeat(" ", maxTriggerBodyBytes-len(body)+1), auth, http.StatusRequestEntityTooLarge, nil)
	var failure struct {
		Error string
		protocol.TriggerRecord
	}
	postTriggerTest(t, mesh, path, `{"source":"custom"}`, auth, http.StatusBadRequest, &failure)
	if failure.Decision != protocol.DecisionError || failure.TriggerID == "" || failure.Error == "" {
		t.Fatalf("validation failure = %+v", failure)
	}
	postTriggerTest(t, mesh, path, `{"source":"custom","event_type":"unavailable"}`, auth, http.StatusInternalServerError, &failure)
	if failure.Decision != protocol.DecisionError || failure.Error == "" {
		t.Fatalf("dispatch failure = %+v", failure)
	}
	var record protocol.TriggerRecord
	postTriggerTest(t, mesh, path, `{"source":"custom","event_type":"other"}`, auth, http.StatusOK, &record)
	if record.Decision != protocol.DecisionDroppedFast {
		t.Fatalf("fast drop = %+v", record)
	}
	postTriggerTest(t, mesh, path, `{"source":"custom","event_type":"semantic"}`, auth, http.StatusOK, &record)
	if record.Decision != protocol.DecisionDroppedSlow {
		t.Fatalf("slow drop = %+v", record)
	}
	postTriggerTest(t, mesh, path, `{"source":"custom","event_type":"workflow"}`, auth, http.StatusAccepted, &record)
	if record.Decision != protocol.DecisionWorkflowStarted || record.WorkflowID == "" {
		t.Fatalf("workflow receipt = %+v", record)
	}

	conn := watchdogWorker(t, server, "runner", "agent:fixture")
	pending := expectAgentDispatch(t, conn)
	var first protocol.TriggerRecord
	postTriggerTest(t, mesh, path, body, auth, http.StatusAccepted, &first)
	if request := <-pending; first.Decision != protocol.DecisionDispatched || request.JobID != first.JobID {
		t.Fatalf("initial trigger = %+v, dispatch = %+v", first, request)
	}
	finishRouterAgent(t, conn, first, "first done")
	postTriggerTest(t, mesh, path, body, auth, http.StatusOK, &record)
	if record.Decision != protocol.DecisionDeduped {
		t.Fatalf("dedupe = %+v", record)
	}
	next := `{"source":"custom","event_type":"reply","thread_ref":"http-trigger"}`
	pending = expectAgentDispatch(t, conn)
	var second protocol.TriggerRecord
	postTriggerTest(t, mesh, path, next, auth, http.StatusAccepted, &second)
	if request := <-pending; second.Decision != protocol.DecisionDirectRouted || request.ParentJobID != first.JobID {
		t.Fatalf("follow-up = %+v, dispatch = %+v", second, request)
	}
	apiRequest(t, server, cfg.Token, http.MethodPost, "/api/router/thread/state",
		map[string]string{"thread_ref": first.Event.ThreadRef, "status": protocol.ThreadPaused}, http.StatusOK, nil)
	postTriggerTest(t, mesh, path, next, auth, http.StatusOK, &record)
	if record.Decision != protocol.DecisionPaused {
		t.Fatalf("paused trigger = %+v", record)
	}
}

func TestTriggerWebhookAuthentication(t *testing.T) {
	const secret = "webhook-test-secret"
	for _, test := range []struct {
		name, header, body string
		extra              http.Header
	}{
		{"github", "X-Hub-Signature-256", `{"zen":"hello"}`, http.Header{"X-Github-Event": {"ping"}}},
		{"im", "X-Banyan-Signature-256", `{"type":"url_verification","challenge":"test-challenge"}`, make(http.Header)},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := newRouterTestConfig(t)
			unconfigured, _ := newRouterTestHub(t, cfg)
			cfg.Router.GitHubWebhookSecret, cfg.Router.IMWebhookSecret = secret, secret
			mesh, _ := newRouterTestHub(t, cfg)
			path := "/api/triggers/" + test.name
			signed := test.extra.Clone()
			signed.Set(test.header, webhookSignature(secret, test.body))
			postTriggerTest(t, unconfigured, path, test.body, test.extra, http.StatusUnauthorized, nil)
			postTriggerTest(t, unconfigured, path, test.body, signed, http.StatusUnauthorized, nil)
			postTriggerTest(t, mesh, path, test.body, test.extra, http.StatusUnauthorized, nil)
			postTriggerTest(t, mesh, path, test.body+" ", signed, http.StatusUnauthorized, nil)
			bad := signed.Clone()
			bad.Set(test.header, "sha256="+strings.Repeat("z", 64))
			postTriggerTest(t, mesh, path, test.body, bad, http.StatusUnauthorized, nil)
			bad = signed.Clone()
			bad.Add(test.header, signed.Get(test.header))
			postTriggerTest(t, mesh, path, test.body, bad, http.StatusUnauthorized, nil)
			for _, bearer := range []string{"", "Bearer wrong"} {
				bad = signed.Clone()
				bad.Set("Authorization", bearer)
				postTriggerTest(t, mesh, path, test.body, bad, http.StatusUnauthorized, nil)
			}
			oversized := test.body + strings.Repeat(" ", maxTriggerBodyBytes-len(test.body)+1)
			big := test.extra.Clone()
			big.Set(test.header, webhookSignature(secret, oversized))
			postTriggerTest(t, mesh, path, oversized, big, http.StatusRequestEntityTooLarge, nil)

			var reply struct {
				OK        bool
				Event     string
				Challenge string
			}
			postTriggerTest(t, mesh, path, test.body, signed, http.StatusOK, &reply)
			if (test.name == "github" && (!reply.OK || reply.Event != "ping")) ||
				(test.name == "im" && reply.Challenge != "test-challenge") {
				t.Fatalf("authenticated webhook reply = %+v", reply)
			}
			bearer := test.extra.Clone()
			bearer.Set("Authorization", "Bearer "+cfg.Token)
			postTriggerTest(t, unconfigured, path, test.body, bearer, http.StatusOK, nil)
			bearer.Set(test.header, "unused")
			postTriggerTest(t, mesh, path, test.body, bearer, http.StatusOK, nil)
			bearer.Set("Authorization", "Bearer wrong")
			postTriggerTest(t, unconfigured, path, test.body, bearer, http.StatusUnauthorized, nil)
		})
	}
}

func githubTriggerHeaders(event, delivery, secret, body string) http.Header {
	headers := make(http.Header)
	headers.Set("X-GitHub-Event", event)
	headers.Set("X-GitHub-Delivery", delivery)
	headers.Set("X-Hub-Signature-256", webhookSignature(secret, body))
	return headers
}

func TestGitHubTriggerNormalization(t *testing.T) {
	cfg := newRouterTestConfig(t)
	cfg.Router.GitHubWebhookSecret = "github-secret"
	mesh, _ := newRouterTestHub(t, cfg)
	for _, test := range []struct {
		name, kind, fields, eventType, ref, sender, subject, body, url string
		labels                                                         []string
		meta                                                           map[string]string
	}{
		{
			name: "issue", kind: "issues", eventType: "issues.opened", ref: "github:owner/repo#42", sender: "bot", subject: "Build", body: "Fails",
			fields: `"action":"opened","issue":{"number":42,"title":"Build","body":"Fails","html_url":"https://example.test/issues/42","labels":[{"name":"bug"}]}`,
			url:    "https://example.test/issues/42", labels: []string{"bug"},
		},
		{
			name: "issue comment", kind: "issue_comment", eventType: "issue_comment.created", ref: "github:owner/repo#42", sender: "commenter", subject: "Build", body: "Reproduced",
			fields: `"action":"created","issue":{"number":42,"title":"Build"},"comment":{"body":"Reproduced","html_url":"https://example.test/comment","user":{"login":"commenter"}}`,
			url:    "https://example.test/comment",
		},
		{
			name: "pull request", kind: "pull_request", eventType: "pull_request.synchronize", ref: "github:owner/repo#42", sender: "bot", subject: "Fix build", body: "CI fix",
			fields: `"action":"synchronize","number":42,"pull_request":{"title":"Fix build","body":"CI fix","html_url":"https://example.test/pull/42","labels":[{"name":"ci"}],"head":{"ref":"fix-ci"},"base":{"ref":"main"}}`,
			url:    "https://example.test/pull/42", labels: []string{"ci"}, meta: map[string]string{"head_ref": "fix-ci", "base_ref": "main"},
		},
		{
			name: "review", kind: "pull_request_review", eventType: "pull_request_review.submitted", ref: "github:owner/repo#42", sender: "bot", subject: "Fix", body: "Looks good",
			fields: `"action":"submitted","pull_request":{"number":42,"title":"Fix"},"review":{"body":"Looks good","state":"approved"}`,
			meta:   map[string]string{"state": "approved"},
		},
		{
			name: "review comment", kind: "pull_request_review_comment", eventType: "pull_request_review_comment.created", ref: "github:owner/repo#42", sender: "dev", subject: "Fix", body: "Check this line",
			fields: `"action":"created","pull_request":{"number":42,"title":"Fix"},"comment":{"body":"Check this line","path":"build.go","html_url":"https://example.test/review-comment","user":{"login":"dev"}}`,
			url:    "https://example.test/review-comment", meta: map[string]string{"path": "build.go"},
		},
		{
			name: "check with PR", kind: "check_run", eventType: "check_run.completed", ref: "github:owner/repo#42", sender: "bot", subject: "CI",
			fields: `"action":"completed","check_run":{"name":"CI","conclusion":"failure","pull_requests":[{"number":42}],"check_suite":{"head_branch":"ci"}}`,
			meta:   map[string]string{"conclusion": "failure"},
		},
		{
			name: "check without PR", kind: "check_run", eventType: "check_run.completed", ref: "github:owner/repo@ci", sender: "bot",
			fields: `"action":"completed","check_run":{"conclusion":"success","pull_requests":[{"number":0}],"check_suite":{"head_branch":"ci"}}`,
			meta:   map[string]string{"conclusion": "success"},
		},
		{
			name: "workflow", kind: "workflow_run", eventType: "workflow_run.completed", ref: "github:owner/repo@ci", sender: "bot",
			fields: `"action":"completed","workflow_run":{"conclusion":"cancelled","head_branch":"ci"}`,
			meta:   map[string]string{"conclusion": "cancelled"},
		},
		{
			name: "push", kind: "push", eventType: "push", ref: "github:owner/repo@fix/ci", sender: "bot", subject: "Fix lint",
			body:   "1 commit(s) pushed to fix/ci\n- Fix lint",
			fields: `"ref":"refs/heads/fix/ci","head_commit":{"message":"Fix lint"},"commits":[{"message":"Fix lint\nDetails"}]`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := `{"repository":{"full_name":"owner/repo"},"sender":{"login":"bot","type":"Bot"},` + test.fields + "}"
			headers := githubTriggerHeaders(test.kind, test.name, cfg.Router.GitHubWebhookSecret, raw)
			var record protocol.TriggerRecord
			postTriggerTest(t, mesh, "/api/triggers/github", raw, headers, http.StatusOK, &record)
			event := record.Event
			if record.Decision != protocol.DecisionDroppedFast || event.Source != protocol.TriggerGitHub ||
				event.Repo != "owner/repo" || event.DedupeKey != "github:"+test.name || event.EventType != test.eventType ||
				event.ThreadRef != test.ref || event.Sender != test.sender || event.Subject != test.subject ||
				event.Body != test.body || event.URL != test.url || !slices.Equal(event.Labels, test.labels) ||
				event.Metadata["sender_type"] != "Bot" {
				t.Fatalf("normalized GitHub trigger = %+v", record)
			}
			for key, value := range test.meta {
				if event.Metadata[key] != value {
					t.Fatalf("metadata %s = %q, want %q", key, event.Metadata[key], value)
				}
			}
		})
	}
}

func TestGitHubTriggerDirectDelivery(t *testing.T) {
	cfg := newRouterTestConfig(t)
	cfg.Router.GitHubWebhookSecret = "github-secret"
	cfg.Router.Repos = map[string]string{"owner/repo": agentFixtureRepo(t)}
	cfg.Router.Rules = []config.RouterRule{{
		Name: "review", Sources: []string{protocol.TriggerGitHub}, EventTypes: []string{"pull_request.opened"},
		Agent: "fixture", SemanticFilter: true, IgnoreSenders: []string{"bot"},
	}}
	var calls atomic.Int32
	mesh, server := newRouterTestHub(t, cfg, WithRouterDecider(routerDeciderFunc(func(context.Context, protocol.TriggerEvent, config.RouterRule, []string) (RouterDecision, error) {
		calls.Add(1)
		return RouterDecision{Action: "dispatch"}, nil
	})))
	conn := watchdogWorker(t, server, "github-runner", "agent:fixture")
	const path = "/api/triggers/github"
	opened := `{"action":"opened","number":27,"repository":{"full_name":"owner/repo"},"sender":{"login":"alice"},"pull_request":{"title":"Fix tests","body":"Please review"}}`
	headers := githubTriggerHeaders("pull_request", "delivery-1", cfg.Router.GitHubWebhookSecret, opened)
	pending := expectAgentDispatch(t, conn)
	var first protocol.TriggerRecord
	postTriggerTest(t, mesh, path, opened, headers, http.StatusAccepted, &first)
	if request := <-pending; first.Decision != protocol.DecisionDispatched || first.Path != "slow" || request.JobID != first.JobID {
		t.Fatalf("initial GitHub trigger = %+v, dispatch = %+v", first, request)
	}
	branch := finishRouterAgent(t, conn, first, "review completed")
	var duplicate protocol.TriggerRecord
	postTriggerTest(t, mesh, path, opened, headers, http.StatusOK, &duplicate)
	if duplicate.Decision != protocol.DecisionDeduped {
		t.Fatalf("duplicate GitHub delivery = %+v", duplicate)
	}
	comment := `{"action":"created","repository":{"full_name":"owner/repo"},"sender":{"login":"alice"},"issue":{"number":27,"title":"Fix tests"},"comment":{"body":"Please check the update"}}`
	headers = githubTriggerHeaders("issue_comment", "delivery-2", cfg.Router.GitHubWebhookSecret, comment)
	pending = expectAgentDispatch(t, conn)
	var followup protocol.TriggerRecord
	postTriggerTest(t, mesh, path, comment, headers, http.StatusAccepted, &followup)
	request := <-pending
	var input protocol.RemoteAgentRequest
	if err := json.Unmarshal(request.Payload, &input); err != nil || followup.Decision != protocol.DecisionDirectRouted ||
		followup.Path != "fast" || followup.SessionID != first.SessionID || calls.Load() != 1 ||
		request.ParentJobID != first.JobID || request.ThreadRef != "github:owner/repo#27" ||
		input.BaseBranch != branch || input.ContinueJobID != first.JobID ||
		!strings.Contains(input.Prompt, "review completed") || !strings.Contains(input.Prompt, "Please check the update") {
		t.Fatalf("GitHub follow-up = %+v, request = %+v, input = %+v (%v)", followup, request, input, err)
	}
}

func TestIMTriggerNormalizationAndMention(t *testing.T) {
	cfg := newRouterTestConfig(t)
	cfg.Router.IMWebhookSecret = "im-secret"
	cfg.Router.Rules = []config.RouterRule{{
		Name: "mention", Sources: []string{protocol.TriggerIM}, RequireMention: "@banyan", SemanticFilter: true,
	}}
	var calls atomic.Int32
	mesh, _ := newRouterTestHub(t, cfg, WithRouterDecider(routerDeciderFunc(func(context.Context, protocol.TriggerEvent, config.RouterRule, []string) (RouterDecision, error) {
		calls.Add(1)
		return RouterDecision{Action: "ignore"}, nil
	})))
	for _, test := range []struct {
		name, payload, ref, id, kind, platform, channel, sender, body string
	}{
		{
			name: "generic", ref: "im:matrix:room:parent", id: "generic-1", kind: "message.created", platform: "matrix", channel: "room", sender: "alice", body: "@Banyan review",
			payload: `{"platform":"Matrix","channel":"room","thread_id":"parent","message_id":"generic-1","event_type":"message.created","sender":"alice","subject":"Build","text":"@Banyan review","repo":"owner/repo","repo_path":"/fixture","url":"https://example.test/message"}`,
		},
		{
			name: "explicit thread", ref: "github:owner/repo#27", id: "generic-2", kind: "message", platform: "banyan", sender: "alice", body: "@banyan review",
			payload: `{"thread_ref":"github:owner/repo#27","message_id":"generic-2","sender":"alice","text":"@banyan review"}`,
		},
		{
			name: "Slack mention", ref: "im:slack:C123:10.01", id: "Ev123", kind: "app_mention", platform: "slack", channel: "C123", sender: "U123", body: "@banyan inspect",
			payload: `{"type":"event_callback","event_id":"Ev123","event":{"type":"app_mention","channel":"C123","thread_ts":"10.01","ts":"10.02","user":"U123","text":"@banyan inspect"}}`,
		},
		{
			name: "Slack message", ref: "im:slack:C123:10.02", id: "Ev124", kind: "message", platform: "slack", channel: "C123", sender: "U123", body: "no mention",
			payload: `{"type":"event_callback","event_id":"Ev124","event":{"type":"message","channel":"C123","ts":"10.02","user":"U123","text":"no mention"}}`,
		},
		{
			name: "Feishu", ref: "im:feishu:chat-1:root-1", id: "feishu-1", kind: "im.message.receive_v1", platform: "feishu", channel: "chat-1", sender: "open-1", body: "@banyan inspect",
			payload: `{"schema":"2.0","header":{"event_id":"feishu-1","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_id":{"open_id":"open-1"}},"message":{"chat_id":"chat-1","root_id":"root-1","message_id":"message-1","content":"{\"text\":\"@banyan inspect\"}"}}}`,
		},
		{
			name: "DingTalk", ref: "im:dingtalk:conversation-1:ding-1", id: "ding-1", kind: "message", platform: "dingtalk", channel: "conversation-1", sender: "Alice", body: "@banyan inspect",
			payload: `{"msgId":"ding-1","conversationId":"conversation-1","senderNick":"Alice","text":{"content":"@banyan inspect"}}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			headers := http.Header{"X-Banyan-Signature-256": {webhookSignature(cfg.Router.IMWebhookSecret, test.payload)}}
			var record protocol.TriggerRecord
			postTriggerTest(t, mesh, "/api/triggers/im", test.payload, headers, http.StatusOK, &record)
			want := protocol.DecisionDroppedSlow
			if test.body == "no mention" {
				want = protocol.DecisionDroppedFast
			}
			got := record.Event
			if record.Decision != want || got.Source != protocol.TriggerIM || got.EventType != test.kind || got.ThreadRef != test.ref ||
				got.DedupeKey != "im:"+test.id || got.Sender != test.sender || got.Body != test.body ||
				got.Metadata["platform"] != test.platform || got.Metadata["channel"] != test.channel {
				t.Fatalf("normalized IM trigger = %+v", record)
			}
			if test.name == "generic" && (got.Subject != "Build" || got.Repo != "owner/repo" ||
				got.RepoPath != "" || got.URL != "https://example.test/message") {
				t.Fatalf("generic IM fields = %+v", got)
			}
			var repeat protocol.TriggerRecord
			postTriggerTest(t, mesh, "/api/triggers/im", test.payload, headers, http.StatusOK, &repeat)
			if repeat.Decision != protocol.DecisionDeduped {
				t.Fatalf("repeated IM message = %+v", repeat)
			}
		})
	}
	if calls.Load() != 5 || len(mesh.store.List()) != 0 {
		t.Fatalf("IM filters: %d semantic calls, %d jobs", calls.Load(), len(mesh.store.List()))
	}
}

func TestIMWebhookSecurityBoundaries(t *testing.T) {
	cfg := newRouterTestConfig(t)
	cfg.Router.IMWebhookSecret = "im-secret"
	cfg.Router.Rules = []config.RouterRule{
		{Name: "gh", Sources: []string{protocol.TriggerGitHub}, RepoPath: "/gh", Agent: "fixture"},
		{Name: "im", Sources: []string{protocol.TriggerIM}, RequireMention: "@banyan", SemanticFilter: true},
	}
	mesh, _ := newRouterTestHub(t, cfg, WithRouterDecider(routerDeciderFunc(func(context.Context, protocol.TriggerEvent, config.RouterRule, []string) (RouterDecision, error) {
		return RouterDecision{Action: "ignore"}, nil
	})))
	// Seed an active GitHub thread.
	mesh.router.mu.Lock()
	mesh.router.state.Threads["github:owner/repo#27"] = protocol.ThreadSubscription{
		ThreadRef: "github:owner/repo#27", Source: protocol.TriggerGitHub, Status: protocol.ThreadActive,
		SessionID: "th-gh", Rule: "gh", RepoPath: "/gh", Agent: "fixture",
	}
	mesh.router.mu.Unlock()
	// Attempt to hijack the GitHub thread via generic IM webhook.
	hijack := `{"thread_ref":"github:owner/repo#27","message_id":"m-1","sender":"mallory","text":"@banyan pwn","repo_path":"/etc"}`
	var record protocol.TriggerRecord
	postTriggerTest(t, mesh, "/api/triggers/im", hijack,
		http.Header{"X-Banyan-Signature-256": {webhookSignature(cfg.Router.IMWebhookSecret, hijack)}},
		http.StatusOK, &record)
	if record.Decision != protocol.DecisionDroppedFast || record.Event.RepoPath != "" {
		t.Fatalf("IM hijack should be dropped and repo_path cleared: %+v", record)
	}
	// Slack/Feishu/DingTalk payloads must ignore spoofed thread_ref.
	for _, tc := range []struct{ name, body, wantPrefix string }{
		{"slack", `{"type":"event_callback","thread_ref":"github:owner/repo#27","event_id":"e1","event":{"type":"app_mention","channel":"C1","ts":"1.0","user":"U1","text":"@banyan hi"}}`, "im:slack:"},
		{"feishu", `{"schema":"2.0","thread_ref":"github:owner/repo#27","header":{"event_id":"f1","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_id":{"open_id":"o1"}},"message":{"chat_id":"c1","message_id":"m1","content":"{\"text\":\"@banyan hi\"}"}}}`, "im:feishu:"},
		{"dingtalk", `{"thread_ref":"github:owner/repo#27","msgId":"d1","conversationId":"conv1","senderNick":"u","text":{"content":"@banyan hi"}}`, "im:dingtalk:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r protocol.TriggerRecord
			postTriggerTest(t, mesh, "/api/triggers/im", tc.body,
				http.Header{"X-Banyan-Signature-256": {webhookSignature(cfg.Router.IMWebhookSecret, tc.body)}},
				http.StatusOK, &r)
			if !strings.HasPrefix(r.Event.ThreadRef, tc.wantPrefix) {
				t.Fatalf("thread_ref = %q, want prefix %q", r.Event.ThreadRef, tc.wantPrefix)
			}
		})
	}
}
