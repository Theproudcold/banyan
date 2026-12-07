package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"banyan/internal/hub"
	"banyan/internal/protocol"
)

func TestAdminAPI(t *testing.T) {
	ctx := t.Context()
	tests := []struct {
		name, method, uri, body, reply string
		code                           int
		call                           func(*API) (any, error)
		want                           any
	}{
		{"watchdog", "GET", "/api/watchdog", "", `{"enabled":true}`, 200,
			func(a *API) (any, error) { return a.FetchWatchdog(ctx) }, protocol.WatchdogStatus{Enabled: true}},
		{"scan", "POST", "/api/watchdog/scan", "", `{"scan_count":2}`, 200,
			func(a *API) (any, error) { return a.ScanWatchdog(ctx) }, protocol.WatchdogStatus{ScanCount: 2}},
		{"ack", "POST", "/api/watchdog/alerts/alert%20id/ack", `{"action":"retry"}`, `{"acknowledged":true}`, 200,
			func(a *API) (any, error) { return a.AckWatchdogAlert(ctx, "alert id", "retry") }, protocol.WatchdogAlert{Acknowledged: true}},
		{"workflows", "GET", "/api/workflows?limit=3&mode=relay&offset=2&session_id=my+session&status=running", "", `[{"workflow_id":"wf"}]`, 200,
			func(a *API) (any, error) {
				return a.FetchWorkflows(ctx, WorkflowFilter{Offset: 2, Limit: 3, SessionID: "my session", Mode: "relay", Status: "running"})
			}, WorkflowPage{Total: 4, Items: []protocol.WorkflowRecord{{WorkflowID: "wf"}}}},
		{"workflow", "GET", "/api/workflows/wf", "", `{"workflow_id":"wf"}`, 200,
			func(a *API) (any, error) { return a.GetWorkflow(ctx, "wf") }, protocol.WorkflowRecord{WorkflowID: "wf"}},
		{"start", "POST", "/api/workflows", `{"mode":"relay","repo_path":"/project","stages":null}`, `{"workflow_id":"wf"}`, 202,
			func(a *API) (any, error) {
				return a.StartWorkflow(ctx, protocol.WorkflowRequest{Mode: "relay", RepoPath: "/project"})
			}, protocol.WorkflowRecord{WorkflowID: "wf"}},
		{"cancel", "POST", "/api/workflows/wf/cancel", "", `{"status":"cancelled"}`, 200,
			func(a *API) (any, error) { return a.CancelWorkflow(ctx, "wf") }, protocol.WorkflowRecord{Status: protocol.Cancelled}},
		{"router", "GET", "/api/router", "", `{"enabled":true,"rule_count":3}`, 200,
			func(a *API) (any, error) { return a.FetchRouterStatus(ctx) }, protocol.RouterStatus{Enabled: true, RuleCount: 3}},
		{"threads", "GET", "/api/router/threads?status=paused", "", `[{"thread_ref":"same"}]`, 200,
			func(a *API) (any, error) { return a.FetchRouterThreads(ctx, "paused") }, []protocol.ThreadSubscription{{ThreadRef: "same"}}},
		{"thread", "GET", "/api/router/thread?ref=owner%2Fproject%231", "", `{"thread_ref":"owner/project#1"}`, 200,
			func(a *API) (any, error) { return a.FetchRouterThread(ctx, "owner/project#1") },
			protocol.ThreadDetail{ThreadSubscription: protocol.ThreadSubscription{ThreadRef: "owner/project#1"}}},
		{"thread state", "POST", "/api/router/thread/state", `{"thread_ref":"owner/project#1","status":"closed"}`, `{"status":"closed"}`, 200,
			func(a *API) (any, error) { return a.SetRouterThreadState(ctx, "owner/project#1", "closed") }, protocol.ThreadSubscription{Status: "closed"}},
		{"triggers", "GET", "/api/triggers?limit=18", "", `[{"trigger_id":"trigger"}]`, 200,
			func(a *API) (any, error) { return a.FetchTriggers(ctx, 18) }, []protocol.TriggerRecord{{TriggerID: "trigger"}}},
		{"emit", "POST", "/api/triggers", `{"source":"custom","event_type":"check"}`, `{"decision":"dispatched"}`, 202,
			func(a *API) (any, error) {
				return a.EmitTrigger(ctx, protocol.TriggerEvent{Source: "custom", EventType: "check"})
			}, protocol.TriggerRecord{Decision: "dispatched"}},
		{"tokens", "GET", "/api/tokens", "", `[{"node_id":"runner","source":"config"}]`, 200,
			func(a *API) (any, error) { return a.ListTokens(ctx) }, []hub.TokenInfo{{NodeID: "runner", Source: "config"}}},
		{"issue", "POST", "/api/tokens", `{"node_id":"runner"}`, `{"node_id":"runner","token":"one-time"}`, 201,
			func(a *API) (any, error) { return a.IssueToken(ctx, "runner") }, hub.IssuedToken{NodeID: "runner", Token: "one-time"}},
		{"revoke", "DELETE", "/api/tokens/runner%23b", "", "", 204,
			func(a *API) (any, error) { return nil, a.RevokeToken(ctx, "runner#b") }, nil},
		{"revoke dot ID", "DELETE", "/api/tokens/%2E%2E", "", "", 204,
			func(a *API) (any, error) { return nil, a.RevokeToken(ctx, "..") }, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tc.method || r.RequestURI != tc.uri || r.Header.Get("Authorization") != "Bearer admin" {
					t.Errorf("request = %s %s (%q), want %s %s", r.Method, r.RequestURI, r.Header.Get("Authorization"), tc.method, tc.uri)
				}
				body, err := io.ReadAll(r.Body)
				if err != nil || !sameJSON(string(body), tc.body) {
					t.Errorf("body = %s (%v), want %s", body, err, tc.body)
				}
				w.Header().Set("X-Total-Count", "4")
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer server.Close()
			api, _ := New(server.URL, "admin")
			got, err := tc.call(api)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("response = %+v, %v, want %+v", got, err, tc.want)
			}
		})
	}
}

func sameJSON(a, b string) bool {
	if a == b {
		return true
	}
	var left, right any
	return json.Unmarshal([]byte(a), &left) == nil && json.Unmarshal([]byte(b), &right) == nil && reflect.DeepEqual(left, right)
}

func TestAdminRequestHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	api, _ := New("http://127.0.0.1:1", "test")
	if _, err := api.ListTokens(ctx); err != context.Canceled {
		t.Fatalf("ListTokens after cancellation = %v", err)
	}
}
