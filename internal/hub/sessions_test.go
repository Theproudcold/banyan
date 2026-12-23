package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"banyan/internal/config"
	"banyan/internal/protocol"
)

const sessionToken = "session-test"

func openSessionTestHub(t *testing.T, dataDir string, clock *time.Time) (*Hub, *peer) {
	t.Helper()
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = sessionToken, dataDir
	hub, err := New(cfg, func(hub *Hub) { hub.now = func() time.Time { return *clock } })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub.Close)
	worker := &peer{out: make(captureQueue, 64)}
	hub.nodes["runner"] = protocol.NodeInfo{
		NodeID: "runner", Role: protocol.Runner, Online: true,
		Plugins: []protocol.PluginSummary{{Name: "test-plugin"}},
	}
	hub.workers["runner"] = worker
	return hub, worker
}

func sessionRequest(t *testing.T, hub *Hub, method, path, body string, headers map[string]string, want int, output any) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+sessionToken)
	request.Header.Set("Prefer", "respond-async")
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response := httptest.NewRecorder()
	hub.ServeHTTP(response, request)
	if response.Code != want {
		t.Fatalf("%s %s returned %d, want %d. Body %s", method, path, response.Code, want, response.Body)
	}
	if output != nil {
		if err := json.Unmarshal(response.Body.Bytes(), output); err != nil {
			t.Fatal(err)
		}
	}
	return response
}

func submitSessionJob(t *testing.T, hub *Hub, path, body string, headers map[string]string) protocol.JobRecord {
	t.Helper()
	var job protocol.JobRecord
	response := sessionRequest(t, hub, http.MethodPost, path, body, headers, http.StatusAccepted, &job)
	if job.Session == nil || !protocol.ValidSessionID(job.Session.ID) ||
		strings.Contains(response.Body.String(), "session_owner") {
		t.Fatalf("unexpected public session metadata: %s", response.Body)
	}
	return job
}

func TestAutomaticSessionGrouping(t *testing.T) {
	now := time.Now().UTC()
	hub, _ := openSessionTestHub(t, t.TempDir(), &now)
	headers := map[string]string{headerOrigin: protocol.OriginMCP, headerConnectionID: "mcp-one", headerClient: "Codex"}
	submit := func(route, body string) protocol.JobRecord {
		now = now.Add(time.Second)
		return submitSessionJob(t, hub, route, body, headers)
	}
	run := func(dir string) protocol.JobRecord {
		return submit("/api/jobs/run", fmt.Sprintf(`{"command":"fixture","dir":%q}`, dir))
	}
	plugin := func() protocol.JobRecord {
		return submit("/api/plugins/call", `{"plugin":"test-plugin","tool":"inspect"}`)
	}
	initial := plugin()
	first := run(`C:\Workspace\Project`)
	second := run("c:/workspace/project/./")
	if !strings.HasPrefix(first.Session.ID, "auto-") || first.Session.Explicit ||
		initial.Session.ID != first.Session.ID || first.Session.ID != second.Session.ID ||
		first.Session.Workspace != `C:\Workspace\Project` {
		t.Fatalf("workspace backfill or normalization failed: %+v, %+v, %+v", initial.Session, first.Session, second.Session)
	}
	if got := plugin().Session; got.ID != first.Session.ID || got.Workspace == "" {
		t.Fatalf("workspace-free plugin did not join the current session: %+v", got)
	}
	now = now.Add(sessionIdleWindow + time.Minute)
	if got := plugin().Session.ID; got != first.Session.ID {
		t.Fatalf("unfinished jobs must keep the session active: %s", got)
	}
	switched := run("C:/Workspace/Other")
	attached := plugin()
	if switched.Session.ID == first.Session.ID || attached.Session.ID != switched.Session.ID {
		t.Fatalf("workspace switch or plugin attachment failed: %+v, %+v", switched.Session, attached.Session)
	}
	for _, job := range []protocol.JobRecord{switched, attached} {
		job.Status, job.UpdatedAt = protocol.Succeeded, now
		if err := hub.store.Save(job); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(sessionIdleWindow - time.Second)
	atBoundary := plugin()
	if atBoundary.Session.ID != switched.Session.ID {
		t.Fatal("the session should still be active at the idle window boundary")
	}
	atBoundary.Status = protocol.Succeeded
	if err := hub.store.Save(atBoundary); err != nil {
		t.Fatal(err)
	}
	now = now.Add(sessionIdleWindow)
	expired := plugin()
	if expired.Session.ID == switched.Session.ID {
		t.Fatal("the latest session should expire after the inclusive idle window")
	}
	headers[headerConnectionID] = "mcp-two"
	if independent := plugin(); independent.Session.ID == expired.Session.ID {
		t.Fatal("connections with the same client name must have separate sessions")
	}
	delete(headers, headerConnectionID)
	fallback := plugin()
	if next := plugin(); next.Session.ID != fallback.Session.ID || fallback.Session.ID == expired.Session.ID {
		t.Fatal("client name should be used only when there is no connection ID")
	}
}

func TestSessionAffinitySurvivesStoreReload(t *testing.T) {
	now := time.Now().UTC()
	dataDir := t.TempDir()
	hub, _ := openSessionTestHub(t, dataDir, &now)
	headers := map[string]string{headerOrigin: protocol.OriginMCP, headerConnectionID: "private-connection", headerClient: "Shared"}
	first := submitSessionJob(t, hub, "/api/jobs/run", `{"command":"fixture","dir":"/work"}`, headers)
	first.Status = protocol.Succeeded
	if err := hub.store.Save(first); err != nil {
		t.Fatal(err)
	}
	hub.Close()

	hub, _ = openSessionTestHub(t, dataDir, &now)
	now = now.Add(time.Second)
	second := submitSessionJob(t, hub, "/api/jobs/run", `{"command":"fixture","dir":"/work"}`, headers)
	if second.Session.ID != first.Session.ID {
		t.Fatalf("session affinity lost on reload: %+v, %+v", first.Session, second.Session)
	}
}

func TestSessionLatestSubmissionWithSameTimestamp(t *testing.T) {
	now := time.Now().UTC()
	hub, _ := openSessionTestHub(t, t.TempDir(), &now)
	first := submitSessionJob(t, hub, "/api/jobs/run", `{"command":"fixture","dir":"/first"}`, nil)
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "file.txt"), []byte("transfer"), 0600); err != nil {
		t.Fatal(err)
	}
	transfer := submitSessionJob(t, hub, "/api/jobs/transfer", fmt.Sprintf(
		`{"source_dir":%q,"target_dir":"/target","paths":["file.txt"]}`, source), nil)
	plugin := submitSessionJob(t, hub, "/api/plugins/call", `{"plugin":"test-plugin","tool":"inspect"}`, nil)
	if transfer.Session.ID == first.Session.ID || plugin.Session.ID != transfer.Session.ID ||
		plugin.Session.Workspace != source || !plugin.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("latest workspace after simultaneous submissions: %+v, %+v, %+v", first.Session, transfer.Session, plugin.Session)
	}
	var detail protocol.SessionDetail
	sessionRequest(t, hub, http.MethodGet, "/api/sessions/"+transfer.Session.ID, "", nil, 200, &detail)
	if detail.LatestJobID != plugin.JobID || detail.Workspace != source {
		t.Fatalf("unexpected latest submission: %+v", detail.SessionSummary)
	}
}

func TestPipelineSessionUsesStepWorkspaceAndFriendlyTitle(t *testing.T) {
	now := time.Now().UTC()
	hub, _ := openSessionTestHub(t, t.TempDir(), &now)
	headers := map[string]string{headerOrigin: protocol.OriginDesktop, headerClient: "banyan-desktop"}
	job := submitSessionJob(t, hub, "/api/jobs/pipeline", `{"steps":[
		{"command":"go"},{"name":"构建项目","command":"go","dir":"/work/project"},{"command":"go","dir":"/another"}]}`, headers)
	var detail protocol.SessionDetail
	sessionRequest(t, hub, http.MethodGet, "/api/sessions/"+job.Session.ID, "", nil, 200, &detail)
	if detail.Title != "构建项目" || detail.Workspace != "/work/project" {
		t.Fatalf("pipeline title or workspace = %+v", detail.SessionSummary)
	}
	headers[headerOrigin], headers[headerClient] = protocol.OriginMCP, "Codex"
	job = submitSessionJob(t, hub, "/api/jobs/run", `{"command":"go","dir":"/long/workspace/project"}`, headers)
	sessionRequest(t, hub, http.MethodGet, "/api/sessions/"+job.Session.ID, "", nil, 200, &detail)
	if detail.Title != "project" || detail.Workspace != "/long/workspace/project" || detail.ClientName != "Codex" {
		t.Fatalf("workspace title or client metadata = %+v", detail.SessionSummary)
	}
}

func TestFallbackSessionTitleWithClient(t *testing.T) {
	for _, tc := range []struct {
		workspace, hint, kind, want string
	}{
		{`E:\work\lanmesh\desktop`, "Build", protocol.Pipeline, "desktop"},
		{"", "Build", protocol.Pipeline, "Build"},
		{"", "", protocol.Command, protocol.Command},
		{"", "", "", "Antigravity"},
	} {
		summary := protocol.SessionSummary{
			Origin: protocol.OriginMCP, ClientName: "Antigravity", Workspace: tc.workspace, LatestKind: tc.kind,
		}
		if got := fallbackSessionTitle(summary, tc.hint); got != tc.want {
			t.Errorf("title for workspace %q, hint %q and kind %q = %q, want %q", tc.workspace, tc.hint, tc.kind, got, tc.want)
		}
	}
}

func TestExplicitAndManualSessions(t *testing.T) {
	now := time.Now().UTC()
	hub, _ := openSessionTestHub(t, t.TempDir(), &now)
	run := func(body string, headers map[string]string) protocol.JobRecord {
		now = now.Add(time.Second)
		return submitSessionJob(t, hub, "/api/jobs/run", body, headers)
	}
	created := run(`{"command":"fixture","session_id":"feature:one","session_title":"Original","dir":"/repo"}`, nil)
	overridden := run(`{"command":"fixture","session_id":"ignored","session_title":"Ignored"}`, map[string]string{
		headerSessionID: "feature:one", headerSessionTitle: "Updated",
	})
	inherited := run(`{"command":"fixture","session_id":"feature:one"}`, nil)
	if !created.Session.Explicit || created.Session.Title != "Original" ||
		overridden.Session.Title != "Updated" || inherited.Session.Title != "Updated" ||
		overridden.Session.ID != created.Session.ID || inherited.Session.Workspace != "/repo" {
		t.Fatalf("unexpected explicit grouping: %+v, %+v, %+v", created.Session, overridden.Session, inherited.Session)
	}
	for _, origin := range []string{protocol.OriginDesktop, protocol.OriginWeb} {
		headers := map[string]string{headerOrigin: origin}
		first := run(`{"command":"fixture","dir":"/repo"}`, headers)
		second := run(`{"command":"fixture","dir":"/repo"}`, headers)
		if first.Session.ID != "task-"+first.JobID || second.Session.ID != "task-"+second.JobID ||
			first.Session.ID == second.Session.ID || first.Session.Explicit || first.Session.Origin != origin {
			t.Fatalf("manual submissions must be separate: %+v, %+v", first.Session, second.Session)
		}
	}
	long := run(fmt.Sprintf(`{"command":"fixture","dir":%q,"session_title":%q}`,
		"/"+strings.Repeat("工", 150), "  "+strings.Repeat("题", 150)+"\r\n"), map[string]string{
		headerClient: strings.Repeat("客", 80),
	})
	if utf8.RuneCountInString(long.Session.ClientName) != 64 || utf8.RuneCountInString(long.Session.Title) != 120 ||
		utf8.RuneCountInString(long.Session.Workspace) != 128 {
		t.Fatalf("session metadata was not capped: %+v", long.Session)
	}
}

func TestInvalidSessionIDs(t *testing.T) {
	now := time.Now().UTC()
	hub, _ := openSessionTestHub(t, t.TempDir(), &now)
	for _, id := range []string{"", ".", "..", "a..b", "a/b", "a%2Fb", "-a", "a b", strings.Repeat("a", 129)} {
		if protocol.ValidSessionID(id) {
			t.Fatalf("%q should be invalid", id)
		}
		sessionRequest(t, hub, http.MethodPost, "/api/jobs/run", fmt.Sprintf(`{"command":"fixture","session_id":%q}`, id), nil, 400, nil)
		sessionRequest(t, hub, http.MethodPost, "/api/jobs/run", `{"command":"fixture","session_id":"valid"}`, map[string]string{headerSessionID: id}, 400, nil)
	}
	if !protocol.ValidSessionID("A") || !protocol.ValidSessionID("A._:-"+strings.Repeat("a", 123)) {
		t.Fatal("valid boundary session IDs rejected")
	}
	for _, route := range []string{"/api/sync", "/api/jobs/pipeline", "/api/jobs/codex", "/api/jobs/transfer", "/api/plugins/call"} {
		sessionRequest(t, hub, http.MethodPost, route, `{}`, map[string]string{headerSessionID: "a..b"}, 400, nil)
	}
	sessionRequest(t, hub, http.MethodGet, "/api/jobs?session_id=a..b", "", nil, 400, nil)
	sessionRequest(t, hub, http.MethodGet, "/api/sessions/a%2Fb", "", nil, 400, nil)
	sessionRequest(t, hub, http.MethodPost, "/api/sessions/a..b/cancel", "", nil, 400, nil)
	if jobs := hub.store.List(); len(jobs) != 0 {
		t.Fatalf("invalid submissions saved jobs: %+v", jobs)
	}
}

func TestSessionListAndDetail(t *testing.T) {
	now := time.Now().UTC()
	dataDir := t.TempDir()
	legacyID := strings.Repeat("a", 32)
	jobDir := filepath.Join(dataDir, "jobs")
	if err := os.MkdirAll(jobDir, 0700); err != nil {
		t.Fatal(err)
	}
	legacy := fmt.Sprintf(`{"job_id":%q,"status":"succeeded","request":{"kind":"command","command":"legacy"},"created_at":%q,"updated_at":%q}`,
		legacyID, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
	if err := os.WriteFile(filepath.Join(jobDir, legacyID+".json"), []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	hub, _ := openSessionTestHub(t, dataDir, &now)
	headers := map[string]string{headerOrigin: protocol.OriginMCP, headerSessionID: "beta"}
	now = now.Add(time.Second)
	first := submitSessionJob(t, hub, "/api/jobs/pipeline", `{"steps":[{"name":"Build","command":"fixture"}]}`, headers)
	now = now.Add(time.Second)
	second := submitSessionJob(t, hub, "/api/plugins/call", `{"plugin":"test-plugin","tool":"inspect"}`, headers)
	headers[headerSessionID] = "alpha"
	submitSessionJob(t, hub, "/api/jobs/run", `{"command":"fixture"}`, headers)
	headers[headerOrigin], headers[headerSessionID] = protocol.OriginCLI, "recent"
	now = now.Add(time.Second)
	submitSessionJob(t, hub, "/api/jobs/run", `{"command":"fixture"}`, headers)

	var listed []protocol.SessionSummary
	page := sessionRequest(t, hub, http.MethodGet, "/api/sessions?node_id=runner&status=running&origin=mcp&offset=1&limit=1", "", nil, 200, &listed)
	if page.Header().Get("X-Total-Count") != "2" || len(listed) != 1 || listed[0].SessionID != "beta" ||
		listed[0].JobCount != 2 || listed[0].LatestJobID != second.JobID || listed[0].ActiveCount != 2 {
		t.Fatalf("unexpected session page: %s", page.Body)
	}
	for _, query := range []string{"?limit=0", "?limit=501", "?offset=-1", "?offset=bad"} {
		sessionRequest(t, hub, http.MethodGet, "/api/sessions"+query, "", nil, 400, nil)
	}
	var detail protocol.SessionDetail
	sessionRequest(t, hub, http.MethodGet, "/api/sessions/beta", "", nil, 200, &detail)
	if len(detail.Jobs) != 2 || detail.Jobs[0].JobID != second.JobID || detail.Jobs[1].JobID != first.JobID ||
		detail.Jobs[0].Request.Payload != nil || detail.Jobs[1].Request.Payload != nil ||
		detail.Jobs[0].Session == nil || detail.Jobs[0].Session.ID != "beta" {
		t.Fatalf("unexpected public session detail: %+v", detail)
	}
	var legacyDetail protocol.SessionDetail
	sessionRequest(t, hub, http.MethodGet, "/api/sessions/legacy-"+legacyID, "", nil, 200, &legacyDetail)
	if len(legacyDetail.Jobs) != 1 || legacyDetail.Jobs[0].Session != nil || legacyDetail.Status != protocol.Succeeded {
		t.Fatalf("legacy job did not round-trip: %+v", legacyDetail)
	}
	var jobs []protocol.JobRecord
	for id, want := range map[string]string{"beta": second.JobID, "legacy-" + legacyID: legacyID} {
		sessionRequest(t, hub, http.MethodGet, "/api/jobs?limit=1&session_id="+id, "", nil, 200, &jobs)
		if len(jobs) != 1 || jobs[0].JobID != want {
			t.Fatalf("unexpected jobs for %s: %+v", id, jobs)
		}
	}
	sessionRequest(t, hub, http.MethodGet, "/api/sessions/missing", "", nil, 404, nil)
}

func TestCancelSession(t *testing.T) {
	now := time.Now().UTC()
	hub, worker := openSessionTestHub(t, t.TempDir(), &now)
	headers := map[string]string{headerSessionID: "topic"}
	var activeIDs []string
	for _, status := range []string{protocol.Dispatched, protocol.Running, protocol.Cancelling, protocol.Succeeded} {
		job := submitSessionJob(t, hub, "/api/jobs/run", `{"command":"fixture"}`, headers)
		<-worker.out.(captureQueue) // consume dispatch before checking the cancellation messages
		job.Status = status
		if err := hub.store.Save(job); err != nil {
			t.Fatal(err)
		}
		if status == protocol.Dispatched || status == protocol.Running {
			activeIDs = append(activeIDs, job.JobID)
		}
	}
	other := submitSessionJob(t, hub, "/api/jobs/run", `{"command":"fixture"}`, nil)
	<-worker.out.(captureQueue)
	var result protocol.CancelSessionResponse
	sessionRequest(t, hub, http.MethodPost, "/api/sessions/topic/cancel", "", nil, 200, &result)
	if result.SessionID != "topic" || len(result.Cancelled) != len(activeIDs) {
		t.Fatalf("wrong cancel response: %+v", result)
	}
	for _, job := range result.Cancelled {
		select {
		case message := <-worker.out.(captureQueue):
			if job.Status != protocol.Cancelling || !slices.Contains(activeIDs, job.JobID) ||
				message.Type != protocol.CancelJob || message.RequestID != job.JobID {
				t.Fatalf("unexpected cancellation: %+v, %+v", job, message)
			}
		default:
			t.Fatalf("worker did not receive cancellation for %s", job.JobID)
		}
	}
	untouched, _ := hub.store.Get(other.JobID)
	var repeat protocol.CancelSessionResponse
	sessionRequest(t, hub, http.MethodPost, "/api/sessions/topic/cancel", "", nil, 200, &repeat)
	if len(worker.out.(captureQueue)) != 0 || len(repeat.Cancelled) != 0 || untouched.Status != protocol.Dispatched {
		t.Fatalf("cancellation affected unrelated or already cancelling jobs: %+v", repeat)
	}
	sessionRequest(t, hub, http.MethodPost, "/api/sessions/missing/cancel", "", nil, 404, nil)
}

func TestSessionStatusPriority(t *testing.T) {
	for _, tc := range []struct {
		want string
		jobs []string
	}{
		{protocol.Running, []string{protocol.Cancelled, protocol.Failed, protocol.Cancelling, protocol.Dispatched}},
		{protocol.Running, []string{protocol.Failed, protocol.Running}},
		{protocol.Cancelling, []string{protocol.Failed, protocol.Cancelling}},
		{protocol.Succeeded, []string{protocol.Succeeded, protocol.Cancelled, protocol.Failed}},
		{protocol.Failed, []string{protocol.Failed, protocol.Succeeded}},
		{protocol.Failed, []string{protocol.Cancelled, protocol.Failed}},
		{protocol.Cancelled, []string{protocol.Cancelled, protocol.Succeeded}},
		{protocol.Cancelled, []string{protocol.Cancelled}},
		{protocol.Succeeded, []string{protocol.Succeeded, protocol.Cancelled}},
	} {
		var jobs []storedJob
		for _, status := range tc.jobs {
			result := protocol.JobResult{Status: status}
			if status == protocol.Failed {
				result.ExitCode = 1
				result.FailureKind = protocol.FailureExitCode
			}
			jobs = append(jobs, storedJob{JobRecord: protocol.JobRecord{JobResult: result}})
		}
		if got := summarizeSession("status", jobs).Status; got != tc.want {
			t.Errorf("statuses %v aggregate to %s, want %s", tc.jobs, got, tc.want)
		}
	}
	recovered := summarizeSession("recovered", []storedJob{
		{JobRecord: protocol.JobRecord{JobResult: protocol.JobResult{Status: protocol.Succeeded}}},
		{JobRecord: protocol.JobRecord{JobResult: protocol.JobResult{Status: protocol.Failed, ExitCode: 1}}},
	})
	if recovered.Status != protocol.Succeeded || recovered.FailedCount != 1 || recovered.NonZeroCount != 1 || recovered.DeliveryFailedCount != 0 {
		t.Fatalf("unexpected recovered session summary: %+v", recovered)
	}
	deliveryFailed := summarizeSession("delivery", []storedJob{
		{JobRecord: protocol.JobRecord{JobResult: protocol.JobResult{Status: protocol.Succeeded}}},
		{JobRecord: protocol.JobRecord{JobResult: protocol.JobResult{Status: protocol.Failed, ExitCode: -1}}},
	})
	if deliveryFailed.Status != protocol.Failed || deliveryFailed.DeliveryFailedCount != 1 || deliveryFailed.NonZeroCount != 0 {
		t.Fatalf("unexpected delivery failure session summary: %+v", deliveryFailed)
	}
	latestNonZero := summarizeSession("nonzero", []storedJob{
		{JobRecord: protocol.JobRecord{JobResult: protocol.JobResult{Status: protocol.Failed, ExitCode: 2}}},
		{JobRecord: protocol.JobRecord{JobResult: protocol.JobResult{Status: protocol.Succeeded}}},
	})
	if latestNonZero.Status != protocol.Failed || latestNonZero.LatestExitCode != 2 || latestNonZero.NonZeroCount != 1 || latestNonZero.DeliveryFailedCount != 0 {
		t.Fatalf("unexpected latest non-zero session summary: %+v", latestNonZero)
	}
	recoveredTimeout := summarizeSession("timeout-recovered", []storedJob{
		{JobRecord: protocol.JobRecord{JobResult: protocol.JobResult{Status: protocol.Succeeded}}},
		{JobRecord: protocol.JobRecord{JobResult: protocol.JobResult{Status: protocol.Failed, ExitCode: -1, FailureKind: protocol.FailureTimeout}}},
	})
	if recoveredTimeout.Status != protocol.Succeeded || recoveredTimeout.RemoteErrorCount != 1 || recoveredTimeout.DeliveryFailedCount != 0 {
		t.Fatalf("unexpected recovered timeout session summary: %+v", recoveredTimeout)
	}
	transportFail := summarizeSession("transport", []storedJob{
		{JobRecord: protocol.JobRecord{JobResult: protocol.JobResult{Status: protocol.Succeeded}}},
		{JobRecord: protocol.JobRecord{JobResult: protocol.JobResult{Status: protocol.Failed, ExitCode: -1, FailureKind: protocol.FailureTransport}}},
	})
	if transportFail.Status != protocol.Failed || transportFail.DeliveryFailedCount != 1 || transportFail.RemoteErrorCount != 0 {
		t.Fatalf("unexpected transport failure session summary: %+v", transportFail)
	}
	latestExecError := summarizeSession("exec-error", []storedJob{
		{JobRecord: protocol.JobRecord{JobResult: protocol.JobResult{Status: protocol.Failed, ExitCode: -1, FailureKind: protocol.FailureExecError}}},
		{JobRecord: protocol.JobRecord{JobResult: protocol.JobResult{Status: protocol.Succeeded}}},
	})
	if latestExecError.Status != protocol.Failed || latestExecError.LatestFailureKind != protocol.FailureExecError || latestExecError.RemoteErrorCount != 1 || latestExecError.DeliveryFailedCount != 0 {
		t.Fatalf("unexpected latest exec_error session summary: %+v", latestExecError)
	}
}

func TestLongWorkspacePathPreservesBasename(t *testing.T) {
	var s sessionInput
	longPath := `C:\Users\user1\.t3\userdata\providers\antigravity\ac0a3dfd6dddb20962cecff6ee5fe65e19d3923be20e52c5ab52ff877f7e4c32\very\deep\nested\folder\to\ensure\over\two\hundred\fifty\six\bytes\in\total\length\for\truncation\test\antigravity-acp`
	for _, input := range []string{longPath, longPath + `\`} {
		s.setHints(input, "test")
		if got := workspaceName(s.Workspace); got != "antigravity-acp" {
			t.Fatalf("workspaceName(%q) = %q, want antigravity-acp", s.Workspace, got)
		}
	}
}

func TestSessionSummaryAggregatesJobResults(t *testing.T) {
	now := time.Now().UTC()
	jobs := []storedJob{
		{JobRecord: protocol.JobRecord{
			JobResult: protocol.JobResult{
				JobID: "latest", Status: protocol.Failed, ErrorHighlights: []string{"first error"}, RawBytes: 12, SavedBytes: 5,
				ChangedFiles: []string{"a", "b"}, DiffPatch: "patch",
				Plugin: &protocol.PluginOutput{Images: []protocol.MCPContent{{Type: "image"}}, ImageArtifacts: []string{"img1", "img2"}},
			},
			NodeID: "z", Request: protocol.JobRequest{Kind: protocol.Command, Command: "go"},
			Session:   &protocol.JobSession{ClientName: "Example", Workspace: "/work"},
			CreatedAt: now, UpdatedAt: now,
		}},
		{JobRecord: protocol.JobRecord{
			JobResult: protocol.JobResult{
				Status: protocol.Failed, Summary: "old error", RawBytes: 8, SavedBytes: 7,
				ChangedFiles: []string{"a", "c"}, DiffArtifactID: "diff",
			},
			NodeID: "a", Request: protocol.JobRequest{Kind: protocol.RemoteCodex},
			CreatedAt: now.Add(-time.Minute), UpdatedAt: now.Add(time.Second),
		}, sessionMetadata: sessionMetadata{SessionTitleHint: "Review first line"}},
		{JobRecord: protocol.JobRecord{
			JobResult: protocol.JobResult{Status: protocol.Succeeded},
			NodeID:    "z", CreatedAt: now.Add(-2 * time.Minute), UpdatedAt: now,
		}},
	}
	got := summarizeSession("results", jobs)
	if !slices.Equal(got.NodeIDs, []string{"a", "z"}) || got.LatestCommand != "go" || got.LatestKind != protocol.Command ||
		got.FailedCount != 2 || got.DiffCount != 2 || got.ImageCount != 3 || got.ChangedFileCount != 3 ||
		got.TotalRawBytes != 20 || got.TotalSavedBytes != 12 || got.ErrorSummary != "first error" ||
		!got.CreatedAt.Equal(jobs[2].CreatedAt) || !got.UpdatedAt.Equal(jobs[1].UpdatedAt) || got.Title != "Review first line" {
		t.Fatalf("unexpected session summary: %+v", got)
	}
	jobs[0].Session.Title = "Explicit title"
	if got := summarizeSession("results", jobs).Title; got != "Explicit title" {
		t.Fatalf("explicit title lost to prompt hint: %q", got)
	}
}
