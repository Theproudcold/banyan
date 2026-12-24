package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"banyan/internal/gitsync"
	"banyan/internal/protocol"
	"banyan/internal/worker"
)

func newWorkflowTestHub(t *testing.T) (*Hub, *httptest.Server, config.Config) {
	t.Helper()
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = sessionToken, t.TempDir()
	hub, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(hub)
	t.Cleanup(server.Close)
	t.Cleanup(hub.Close)
	return hub, server, cfg
}

func TestWorkflowPruneAgeLimitAndStartup(t *testing.T) {
	cfg := config.Config{Token: "test", DataDir: t.TempDir(), JobRetentionDays: 1, MaxStoredJobs: 1}
	store, err := openWorkflowStore(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	now := time.Now().UTC()
	add := func(status string, age time.Duration) string {
		t.Helper()
		id := requestID()
		record := protocol.WorkflowRecord{WorkflowID: id, Status: status, CreatedAt: now.Add(-age), UpdatedAt: now.Add(-age)}
		if err := store.save(record); err != nil {
			t.Fatal(err)
		}
		store.entries[id] = &workflowState{record: record}
		return id
	}
	check := func(store *workflowStore, id string, retained bool) {
		t.Helper()
		_, err := os.Stat(filepath.Join(store.dir, id+".json"))
		if (store.get(id) != nil) != retained || retained && err != nil || !retained && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("workflow %s retained = %t, disk error = %v, want retained = %t", id, store.get(id) != nil, err, retained)
		}
	}
	expired := add(protocol.Cancelled, 25*time.Hour)
	running := add(protocol.Running, 72*time.Hour)
	older := add(protocol.Failed, 2*time.Hour)
	newer := add(protocol.Succeeded, time.Hour)
	if removed, err := store.Prune(now, 24*time.Hour, 0); err != nil || removed != 1 {
		t.Fatalf("age prune removed %d: %v", removed, err)
	}
	check(store, expired, false)
	check(store, running, true)
	if removed, err := store.Prune(now, 0, 1); err != nil || removed != 1 {
		t.Fatalf("count prune removed %d: %v", removed, err)
	}
	check(store, older, false)
	check(store, newer, true)
	check(store, running, true)

	// Startup GC operates on records loaded from disk.
	startupExpired := add(protocol.Failed, 48*time.Hour)
	startupOverflow := add(protocol.Succeeded, 30*time.Minute)
	startupNewest := add(protocol.Succeeded, time.Minute)
	if err := os.Remove(filepath.Join(store.dir, running+".json")); err != nil {
		t.Fatal(err)
	}
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	check(mesh.workflows, startupExpired, false)
	check(mesh.workflows, startupOverflow, false)
	check(mesh.workflows, startupNewest, true)
}

func startWorkflowTestWorker(t *testing.T, hub *Hub, server *httptest.Server, cfg config.Config, node, gate string, agents ...string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg.NodeID, cfg.NodeName, cfg.HubURL = node, node, server.URL
	cfg.Role, cfg.HeartbeatIntervalMS = protocol.Runner, 100
	cfg.DataDir, cfg.WorkspaceRoot = t.TempDir(), t.TempDir()
	cfg.MaxConcurrentJobs, cfg.MaxWorktreesPerRepo = 2, 2
	disabled := false
	cfg.Agents = make(map[string]config.AgentConfig)
	for name := range cfg.EffectiveAgents() {
		cfg.Agents[name] = config.AgentConfig{Enabled: &disabled}
	}
	for _, name := range agents {
		cfg.Agents[name] = config.AgentConfig{
			Adapter: "custom", Bin: exe, PromptMode: "stdin",
			Args: []string{"-test.run=^TestWorkflowAgentProcess$", "--"},
			Env:  map[string]string{"BANYAN_WORKFLOW_TEST_AGENT": name, "BANYAN_WORKFLOW_TEST_GATE": gate},
		}
	}
	// The fixture executable implements workflow actions, not a version
	// command. Keep discovery from spawning it or probing the host's tools
	// while the test is waiting for the actual agent processes to start.
	client, err := worker.New(cfg, worker.WithCapabilityProbes(
		func(context.Context, string, []string, map[string]string) (string, error) { return "fixture", nil },
		func(context.Context) protocol.DeviceCapabilities { return protocol.DeviceCapabilities{} },
	))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("worker shutdown: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("worker shutdown timed out")
		}
	})
	waitUntil(t, node+" registers agents", func() bool {
		for _, info := range hub.Status().Nodes {
			if info.NodeID != node || !info.Online {
				continue
			}
			for _, name := range agents {
				if !slices.Contains(info.Capabilities, "agent:"+name) {
					return false
				}
			}
			return true
		}
		return false
	})
}

func submitWorkflow(t *testing.T, server *httptest.Server, req protocol.WorkflowRequest) protocol.WorkflowRecord {
	t.Helper()
	var initial protocol.WorkflowRecord
	apiRequest(t, server, sessionToken, http.MethodPost, "/api/workflows", req, http.StatusAccepted, &initial)
	if !protocol.ValidJobID(initial.WorkflowID) || initial.Status != protocol.Dispatched || len(initial.Stages) != len(req.Stages) {
		t.Fatalf("initial workflow = %+v", initial)
	}
	return initial
}

func waitWorkflow(t *testing.T, hub *Hub, id string) protocol.WorkflowRecord {
	t.Helper()
	var terminal protocol.WorkflowRecord
	sessionRequest(t, hub, http.MethodGet, "/api/workflows/"+id+"/wait?timeout_sec=60", "", nil, http.StatusOK, &terminal)
	if !terminal.Terminal() || terminal.WorkflowID != id {
		t.Fatalf("terminal workflow = %+v", terminal)
	}
	return terminal
}

func runningWorkflowChild(t *testing.T, hub *Hub, id string, index int) (protocol.JobRecord, protocol.RemoteAgentRequest) {
	t.Helper()
	state := hub.workflows.get(id)
	var child protocol.JobRecord
	waitUntil(t, "workflow child to be recorded", func() bool {
		stage := state.snapshot().Stages[index]
		var ok bool
		child, ok = hub.store.Get(stage.JobID)
		return ok
	})
	var input protocol.RemoteAgentRequest
	if json.Unmarshal(child.Request.Payload, &input) != nil || input.Snapshot == nil {
		t.Fatalf("child job %s is missing an agent snapshot", child.JobID)
	}
	return child, input
}

func TestWorkflowSameNodeRelay(t *testing.T) {
	hub, server, cfg := newWorkflowTestHub(t)
	gate := t.TempDir()
	startWorkflowTestWorker(t, hub, server, cfg, "local", gate, "claude", "codex")
	repo := agentFixtureRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "seed.txt"), []byte("source overlay\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	initial := submitWorkflow(t, server, protocol.WorkflowRequest{
		Mode: protocol.WorkflowRelay, RepoPath: repo, Prompt: "Implement change", IncludeOverlay: true,
		ThreadRef: "relay-thread", SessionTitle: "Relay test",
		Stages: []protocol.WorkflowStageSpec{
			{Name: "Draft", Agent: "claude", ExtraArgs: []string{"draft", "seed"}},
			{Name: "Review", Agent: "codex", Model: "fixture-model", ExtraArgs: []string{"review", "seed", "local-review"}},
		},
	})
	waitForWorkflowAgent(t, gate, "local-review")
	child, input := runningWorkflowChild(t, hub, initial.WorkflowID, 1)
	releaseWorkflowAgent(t, gate, "release-local-review")
	final := waitWorkflow(t, hub, initial.WorkflowID)
	first, second := final.Stages[0], final.Stages[1]
	if final.Status != protocol.Succeeded || first.Status != protocol.Succeeded || second.Status != protocol.Succeeded ||
		final.SessionID != "wf-"+initial.WorkflowID[:16] || final.ThreadRef != "relay-thread" ||
		first.NodeID != "local" || second.NodeID != "local" || first.Branch == second.Branch ||
		second.Model != "fixture-model" || !slices.Equal(second.ChangedFiles, []string{"fixture.txt"}) ||
		!strings.Contains(second.DiffPatch, "-first stage") || !strings.Contains(second.DiffPatch, "+second stage") {
		t.Fatalf("same-node relay = %+v", final)
	}
	if child.Request.ParentJobID != first.JobID || child.Request.ThreadRef != final.ThreadRef ||
		child.Session == nil || !child.Session.Explicit || child.Session.ID != final.SessionID ||
		child.Session.Title != "Relay test" || input.ContinueJobID != first.JobID || input.BaseBranch != first.Branch ||
		input.IncludeOverlay || len(input.Snapshot.Untracked) != 0 {
		t.Fatalf("same-node continuation = %+v, agent input %+v", child, input)
	}
	if prefix, ok := strings.CutSuffix(input.Prompt, "Implement change"); !ok ||
		len(prefix) > 1536 || !strings.Contains(prefix, "Draft") || !strings.Contains(prefix, "draft finished") {
		t.Fatalf("handoff prompt = %q", input.Prompt)
	}
	if source, err := os.ReadFile(filepath.Join(repo, "fixture.txt")); err != nil || string(source) != "fixture\n" {
		t.Fatalf("source checkout changed = %q (%v)", source, err)
	}
}

func TestWorkflowCrossNodeRelay(t *testing.T) {
	hub, server, cfg := newWorkflowTestHub(t)
	gate := t.TempDir()
	startWorkflowTestWorker(t, hub, server, cfg, "node1", "", "claude")
	startWorkflowTestWorker(t, hub, server, cfg, "node2", gate, "codex")
	repo := agentFixtureRepo(t)
	base, err := gitsync.PrepareSnapshotContext(t.Context(), repo, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, variant := range []string{"inline", "encoded", "artifact", "chain", "noop-middle", "empty"} {
		t.Run(variant, func(t *testing.T) {
			stages := []protocol.WorkflowStageSpec{
				{Name: "Draft", Agent: "claude", ExtraArgs: []string{"draft", variant}},
			}
			if variant == "chain" {
				stages = append(stages, protocol.WorkflowStageSpec{
					Name: "Refine", Agent: "claude", ExtraArgs: []string{"review", "inline"},
				})
			} else if variant == "noop-middle" {
				stages = append(stages, protocol.WorkflowStageSpec{
					Name: "Verify", Agent: "claude", ExtraArgs: []string{"noop"},
				})
			}
			stages = append(stages, protocol.WorkflowStageSpec{
				Name: "Review", Agent: "codex", ExtraArgs: []string{"cross-review", variant, variant},
			})
			initial := submitWorkflow(t, server, protocol.WorkflowRequest{
				Mode: protocol.WorkflowRelay, RepoPath: repo, Prompt: "Implement change",
				SessionID: "cross-" + variant, Stages: stages,
			})
			waitForWorkflowAgent(t, gate, variant)
			child, input := runningWorkflowChild(t, hub, initial.WorkflowID, len(stages)-1)
			releaseWorkflowAgent(t, gate, "release-"+variant)
			final := waitWorkflow(t, hub, initial.WorkflowID)
			last := final.Stages[len(stages)-1]
			prev := final.Stages[len(stages)-2]
			if final.Status != protocol.Succeeded || final.SessionID != "cross-"+variant ||
				prev.NodeID != "node1" || last.NodeID != "node2" || last.Status != protocol.Succeeded {
				for _, stage := range final.Stages {
					t.Logf("%s: %s, %s, %q", stage.Name, stage.Status, stage.Error, stage.ErrorHighlights)
				}
				t.Fatalf("cross-node relay %s: %s", final.Status, final.Error)
			}
			if child.Request.ParentJobID != prev.JobID || input.ContinueJobID != "" || input.BaseBranch != "" ||
				input.Snapshot.HEAD != base.HEAD {
				t.Fatalf("cross-node continuation inputs are incorrect")
			}
			if variant == "empty" {
				if input.IncludeOverlay || len(input.Snapshot.DiffPatch) != 0 ||
					input.Snapshot.SnapshotHash != base.SnapshotHash {
					t.Fatal("empty previous diff did not send a clean snapshot")
				}
				return
			}
			diffSource := prev
			if variant == "noop-middle" {
				diffSource = final.Stages[0]
				if prev.DiffBytes != 0 {
					t.Fatalf("expected noop middle stage to have no diff, got %d", prev.DiffBytes)
				}
			}
			if !input.IncludeOverlay || len(input.Snapshot.DiffPatch) == 0 ||
				input.Snapshot.SnapshotHash == base.SnapshotHash || diffSource.DiffBytes == 0 {
				t.Fatal("cross-node patch or its metadata is missing")
			}
			if variant == "artifact" && (prev.DiffArtifactID == "" || prev.DiffPatch != "") {
				t.Fatal("expected the previous diff to be read from a worker artifact")
			}
			if variant == "encoded" && prev.DiffPatchEncoding != "base64" {
				t.Fatalf("expected a base64 diff, got %q", prev.DiffPatchEncoding)
			}
		})
	}
}

func TestWorkflowRelayStopOnFailure(t *testing.T) {
	hub, server, cfg := newWorkflowTestHub(t)
	startWorkflowTestWorker(t, hub, server, cfg, "local", "", "claude", "codex")
	repo := agentFixtureRepo(t)
	req := protocol.WorkflowRequest{
		Mode: protocol.WorkflowRelay, RepoPath: repo, Prompt: "Implement change",
		Stages: []protocol.WorkflowStageSpec{
			{Name: "Draft", Agent: "claude", ExtraArgs: []string{"fail"}},
			{Name: "Review", Agent: "codex", ExtraArgs: []string{"no-handoff"}},
		},
	}
	first := waitWorkflow(t, hub, submitWorkflow(t, server, req).WorkflowID)
	if first.Status != protocol.Failed || first.Error == "" || first.Stages[0].Status != protocol.Failed ||
		first.Stages[1].Status != protocol.Skipped || first.Stages[1].JobID != "" {
		t.Fatalf("relay stop on failure = %+v", first)
	}
	no := false
	req.StopOnFailure, req.PassSummary = &no, &no
	second := waitWorkflow(t, hub, submitWorkflow(t, server, req).WorkflowID)
	if second.Status != protocol.Failed || second.Stages[0].Status != protocol.Failed ||
		second.Stages[1].Status != protocol.Succeeded {
		t.Fatalf("relay continuing on failure = %+v", second)
	}
	child, ok := hub.store.Get(second.Stages[1].JobID)
	if !ok || child.Request.ParentJobID != second.Stages[0].JobID {
		t.Fatalf("failed predecessor missing from lineage: %+v", child)
	}
}

func TestWorkflowParallelFanout(t *testing.T) {
	hub, server, cfg := newWorkflowTestHub(t)
	gate := t.TempDir()
	startWorkflowTestWorker(t, hub, server, cfg, "local", gate, "claude", "codex")
	repo := agentFixtureRepo(t)
	req := protocol.WorkflowRequest{
		Mode: protocol.WorkflowFanout, RepoPath: repo, Prompt: "Compare changes", MaxParallel: 2,
		Stages: []protocol.WorkflowStageSpec{
			{Name: "Draft", Agent: "claude", ExtraArgs: []string{"fanout", "draft"}},
			{Name: "Review", Agent: "codex", ExtraArgs: []string{"fanout", "review"}},
		},
	}
	initial := submitWorkflow(t, server, req)
	waitForWorkflowAgent(t, gate, "draft")
	waitForWorkflowAgent(t, gate, "review")
	var hash string
	for i := range req.Stages {
		child, input := runningWorkflowChild(t, hub, initial.WorkflowID, i)
		if i == 0 {
			hash = input.Snapshot.SnapshotHash
		}
		if input.Snapshot.SnapshotHash != hash || child.Session == nil || child.Session.ID != initial.SessionID {
			t.Fatalf("fanout stage %d did not share the base snapshot and session", i)
		}
	}
	releaseWorkflowAgent(t, gate, "release")
	final := waitWorkflow(t, hub, initial.WorkflowID)
	if final.Status != protocol.Succeeded || len(final.FileOverlaps) != 1 ||
		final.FileOverlaps[0].Path != "fixture.txt" ||
		!slices.Equal(final.FileOverlaps[0].Stages, []string{"Draft", "Review"}) {
		t.Fatalf("fanout comparison = %+v", final)
	}
	for i, label := range []string{"draft", "review"} {
		stage := final.Stages[i]
		if stage.Status != protocol.Succeeded || stage.Branch != "banyan/"+stage.JobID ||
			stage.DiffBytes != len(stage.DiffPatch) || !strings.Contains(stage.DiffPatch, "+"+label) ||
			!slices.Contains(stage.ChangedFiles, label+".txt") {
			t.Fatalf("fanout %s = %+v", label, stage)
		}
	}

	req.Stages[0].ExtraArgs = []string{"fail"}
	failed := waitWorkflow(t, hub, submitWorkflow(t, server, req).WorkflowID)
	if failed.Status != protocol.Failed || failed.Error == "" || failed.Stages[0].Status != protocol.Failed ||
		failed.Stages[1].Status != protocol.Succeeded || failed.Stages[1].DiffPatch == "" {
		t.Fatalf("fanout with a failed branch = %+v", failed)
	}
}

func TestWorkflowCancelAndWait(t *testing.T) {
	hub, server, cfg := newWorkflowTestHub(t)
	gate := t.TempDir()
	// TestWorkflowParallelFanout covers concurrent worktrees on one worker.
	// Give each active stage a separate checkout here so that cancellation
	// tests two live processes without racing initialization of one repository.
	startWorkflowTestWorker(t, hub, server, cfg, "first-worker", gate, "claude")
	startWorkflowTestWorker(t, hub, server, cfg, "second-worker", gate, "codex")
	events := openClusterEvents(t, server, sessionToken)
	initial := submitWorkflow(t, server, protocol.WorkflowRequest{
		Mode: protocol.WorkflowFanout, RepoPath: agentFixtureRepo(t), Prompt: "Compare changes", MaxParallel: 2,
		Stages: []protocol.WorkflowStageSpec{
			{Agent: "claude", ExtraArgs: []string{"fanout", "first"}},
			{Agent: "codex", ExtraArgs: []string{"fanout", "second"}},
			{Agent: "claude", ExtraArgs: []string{"fanout", "queued"}},
		},
	})
	waitForWorkflowAgent(t, gate, "first")
	waitForWorkflowAgent(t, gate, "second")
	path := "/api/workflows/" + initial.WorkflowID
	var pending protocol.WorkflowRecord
	apiRequest(t, server, sessionToken, http.MethodGet, path+"/wait?timeout_sec=1", nil, http.StatusAccepted, &pending)
	if pending.Status != protocol.Running || pending.Stages[0].JobID == "" || pending.Stages[1].JobID == "" || pending.Stages[2].JobID != "" {
		t.Fatalf("workflow should still have two active stages and a queued stage: %+v", pending)
	}
	if pending.Stages[0].NodeID != "first-worker" || pending.Stages[1].NodeID != "second-worker" {
		t.Fatalf("unexpected placement for cancellation: %+v", pending.Stages)
	}
	var final protocol.WorkflowRecord
	apiRequest(t, server, sessionToken, http.MethodPost, path+"/cancel", nil, http.StatusOK, &final)
	if final.Status != protocol.Cancelled || final.Stages[0].Status != protocol.Cancelled ||
		final.Stages[1].Status != protocol.Cancelled || final.Stages[2].Status != protocol.Skipped {
		t.Fatalf("cancelled workflow = %+v", final)
	}
	if waited := waitWorkflow(t, hub, initial.WorkflowID); waited.Status != protocol.Cancelled {
		t.Fatalf("wait returned %+v after cancel", waited)
	}
	for _, stage := range final.Stages[:2] {
		var child protocol.JobRecord
		sessionRequest(t, hub, http.MethodGet, "/api/jobs/"+stage.JobID+"/wait", "", nil, http.StatusOK, &child)
		if child.Status != protocol.Cancelled {
			t.Fatalf("child job %s status = %s", stage.JobID, child.Status)
		}
	}
	for {
		kind, data := readTestEvent(t, events)
		if kind != "workflow.updated" {
			continue
		}
		var event protocol.ClusterEvent
		if err := json.Unmarshal(data, &event); err != nil || event.WorkflowID != initial.WorkflowID || event.SessionID != initial.SessionID {
			t.Fatalf("workflow event = %s (%v)", data, err)
		}
		if event.Status == protocol.Cancelled {
			break
		}
	}
}

func TestWorkflowRestartRecovery(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = sessionToken, t.TempDir()
	store, err := openWorkflowStore(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.close)
	terminal := protocol.WorkflowRecord{
		WorkflowID: requestID(), Mode: protocol.WorkflowFanout, Status: protocol.Succeeded,
		SessionID: "recovery", CreatedAt: time.Now().UTC().Add(-time.Hour),
	}
	active := protocol.WorkflowRecord{
		WorkflowID: requestID(), Mode: protocol.WorkflowRelay, Status: protocol.Running,
		SessionID: "recovery", CreatedAt: time.Now().UTC(),
		Stages: []protocol.WorkflowStageResult{
			{Index: 0, Status: protocol.Succeeded, DiffPatch: "saved diff"},
			{Index: 1, Status: protocol.Running, JobID: requestID()}, {Index: 2, Status: protocol.Dispatched},
		},
	}
	for _, record := range []protocol.WorkflowRecord{terminal, active} {
		if err := store.save(record); err != nil {
			t.Fatal(err)
		}
	}
	hub, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub.Close)
	var recovered protocol.WorkflowRecord
	sessionRequest(t, hub, http.MethodGet, "/api/workflows/"+active.WorkflowID, "", nil, http.StatusOK, &recovered)
	if recovered.Status != protocol.Failed || recovered.Error != "hub restarted before workflow completed" ||
		recovered.Stages[0].DiffPatch != "saved diff" || recovered.Stages[1].Status != protocol.Failed ||
		recovered.Stages[2].Status != protocol.Skipped {
		t.Fatalf("recovered workflow = %+v", recovered)
	}
	raw, err := os.ReadFile(filepath.Join(store.dir, active.WorkflowID+".json"))
	if err != nil || !bytes.Contains(raw, []byte(recovered.Error)) {
		t.Fatalf("restart recovery not persisted: %s (%v)", raw, err)
	}

	var page []protocol.WorkflowRecord
	response := sessionRequest(t, hub, http.MethodGet, "/api/workflows?session_id=recovery&offset=1&limit=1", "", nil, http.StatusOK, &page)
	if response.Header().Get("X-Total-Count") != "2" || len(page) != 1 || page[0].WorkflowID != terminal.WorkflowID ||
		page[0].Status != protocol.Succeeded {
		t.Fatalf("paginated workflows = %+v, headers %v", page, response.Header())
	}
	response = sessionRequest(t, hub, http.MethodGet, "/api/workflows?mode=relay&status=failed", "", nil, http.StatusOK, &page)
	if response.Header().Get("X-Total-Count") != "1" || len(page) != 1 || page[0].WorkflowID != recovered.WorkflowID {
		t.Fatalf("filtered workflows = %+v, headers %v", page, response.Header())
	}
}

func TestWorkflowHubClose(t *testing.T) {
	hub, server, cfg := newWorkflowTestHub(t)
	conn, _ := registerTestWorker(t, server, cfg.Token, protocol.NodeInfo{
		NodeID: "local", Role: protocol.Runner, Capabilities: []string{"agent:claude"},
	})
	dispatch := expectAgentDispatch(t, conn)
	initial := submitWorkflow(t, server, protocol.WorkflowRequest{
		Mode: protocol.WorkflowRelay, RepoPath: agentFixtureRepo(t), Prompt: "Implement change",
		Stages: []protocol.WorkflowStageSpec{{Agent: "claude"}, {Agent: "claude"}},
	})
	child := <-dispatch
	if child.JobID == "" {
		t.Fatal("workflow job was not dispatched")
	}
	hub.Close()
	final := hub.workflows.get(initial.WorkflowID).snapshot()
	job, ok := hub.store.Get(child.JobID)
	if final.Status != protocol.Cancelled || final.Stages[0].Status != protocol.Cancelled ||
		final.Stages[1].Status != protocol.Skipped || !ok || job.Status != protocol.Cancelling {
		t.Fatalf("after Hub.Close, workflow = %+v, child status = %s", final, job.Status)
	}
}

func TestWorkflowHandoffBound(t *testing.T) {
	header := workflowHandoff(protocol.WorkflowStageResult{
		Name: strings.Repeat("名a", 120), Agent: strings.Repeat("a", 128), Status: protocol.Succeeded,
		Summary: strings.Repeat("📝", 800), ChangedFiles: []string{strings.Repeat("x", 570), "second.txt"},
	})
	if len(header) > 1536 || !utf8.ValidString(header) || !strings.Contains(header, "Summary: 📝") {
		t.Fatalf("invalid handoff header of %d bytes", len(header))
	}
}

func waitForWorkflowAgent(t *testing.T, gate, marker string) {
	t.Helper()
	path := filepath.Join(gate, marker)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for workflow agent %s", marker)
}

func releaseWorkflowAgent(t *testing.T, gate, marker string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(gate, marker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWorkflowAgentProcess(t *testing.T) {
	if os.Getenv("BANYAN_WORKFLOW_TEST_AGENT") == "" {
		return
	}
	if len(os.Args) < 4 {
		t.Fatalf("missing fixture action: %v", os.Args)
	}
	prompt, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(path, want string) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatalf("unexpected %s contents (length %d, want %d): %v", path, len(data), len(want), err)
		}
	}
	variant := ""
	if len(os.Args) > 4 {
		variant = os.Args[4]
	}
	firstContent := "first stage\n"
	switch variant {
	case "encoded":
		firstContent = "first stage \xff\n"
	case "artifact":
		firstContent = strings.Repeat("first stage\n", 200000)
	case "empty":
		firstContent = "fixture\n"
	case "seed":
		check("seed.txt", "source overlay\n")
	}
	switch os.Args[3] {
	case "draft":
		if string(prompt) != "Implement change" {
			t.Fatalf("draft prompt = %q", prompt)
		}
		if variant != "empty" {
			write("fixture.txt", firstContent)
			write("inherited.txt", "prior work\n")
		}
		fmt.Println("draft finished")
	case "review":
		if !bytes.Contains(prompt, []byte("draft finished")) || !bytes.Contains(prompt, []byte("inherited.txt")) {
			t.Fatalf("review missing handoff: %q", prompt)
		}
		check("fixture.txt", firstContent)
		check("inherited.txt", "prior work\n")
		write("fixture.txt", "second stage\n")
	case "cross-review":
		if variant == "chain" {
			firstContent = "second stage\n"
		}
		check("fixture.txt", firstContent)
		if variant != "empty" {
			check("inherited.txt", "prior work\n")
		}
		write("reviewed.txt", "cross-node review\n")
	case "fail":
		t.Fatal("fixture stage failed")
	case "noop":
		fmt.Println("review finished without edits")
	case "no-handoff":
		if string(prompt) != "Implement change" {
			t.Fatalf("unexpected handoff: %q", prompt)
		}
	case "fanout":
		check("fixture.txt", "fixture\n")
		write("fixture.txt", variant+"\n")
		write(variant+".txt", variant+" only\n")
		gate := os.Getenv("BANYAN_WORKFLOW_TEST_GATE")
		write(filepath.Join(gate, variant), "started")
		waitForWorkflowAgent(t, gate, "release")
	default:
		t.Fatalf("unknown fixture action: %v", os.Args)
	}
	if len(os.Args) > 5 {
		gate, marker := os.Getenv("BANYAN_WORKFLOW_TEST_GATE"), os.Args[5]
		write(filepath.Join(gate, marker), "started")
		waitForWorkflowAgent(t, gate, "release-"+marker)
	}
}

func TestWorkflowStageCapAndRedaction(t *testing.T) {
	stages := make([]protocol.WorkflowStageSpec, maxWorkflowStages+1)
	for i := range stages {
		stages[i] = protocol.WorkflowStageSpec{Agent: "claude"}
	}
	if err := validateWorkflowRequest(protocol.WorkflowRequest{
		Mode: protocol.WorkflowRelay, RepoPath: "repo", Stages: stages,
	}); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("expected max stage error, got %v", err)
	}

	cfg := config.Defaults()
	cfg.Token, cfg.DataDir = sessionToken, t.TempDir()
	mesh, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mesh.Close)
	done := make(chan struct{})
	state := &workflowState{
		record: protocol.WorkflowRecord{
			WorkflowID: requestID(), Mode: protocol.WorkflowRelay, Status: protocol.Running,
			Stages: []protocol.WorkflowStageResult{{Index: 0, Name: "s1", Status: protocol.Running}},
		},
		done: done,
	}
	mesh.updateWorkflow(state, func(record *protocol.WorkflowRecord) {
		record.Error = "Bearer top-secret-workflow-error"
		record.Stages[0].Summary = "token=top-secret-summary"
		record.Stages[0].Error = "api_key=top-secret-stage-error"
		record.Stages[0].ErrorHighlights = []string{"password=top-secret-highlight"}
	})
	snap := state.snapshot()
	for _, secret := range []string{"top-secret-workflow-error", "top-secret-summary", "top-secret-stage-error", "top-secret-highlight"} {
		if strings.Contains(snap.Error, secret) ||
			strings.Contains(snap.Stages[0].Summary, secret) ||
			strings.Contains(snap.Stages[0].Error, secret) ||
			strings.Contains(strings.Join(snap.Stages[0].ErrorHighlights, " "), secret) {
			t.Fatalf("workflow persisted unredacted secret %q: %+v", secret, snap)
		}
	}
}
