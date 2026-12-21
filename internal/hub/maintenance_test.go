package hub

import (
	"net/http"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
)

func TestRestartReservation(t *testing.T) {
	cfg := config.Config{Token: "restart", DataDir: t.TempDir()}
	h, s := startTokenTestHub(t, cfg)
	c, _ := registerTestWorker(t, s, cfg.Token, protocol.NodeInfo{NodeID: "test", Role: protocol.Runner})
	defer c.Close()
	undo, ok := h.ReserveRestart()
	if !ok {
		t.Fatal("idle hub rejected")
	}
	req := protocol.JobRequest{Command: "go"}
	for _, id := range []string{"", "test"} {
		if _, _, err := h.dispatch(req, id, sessionInput{}); err == nil {
			t.Fatal("admitted during restart")
		}
	}
	undo()
	if _, _, err := h.dispatch(req, "test", sessionInput{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.ReserveRestart(); ok {
		t.Fatal("inflight job ignored")
	}
}

func TestDrainCompletesWithoutCancellationAndPersists(t *testing.T) {
	cfg := config.Config{Token: "maint", DataDir: t.TempDir()}
	h, s := startTokenTestHub(t, cfg)
	const id = "draining-node"
	c, _ := registerTestWorker(t, s, cfg.Token, protocol.NodeInfo{NodeID: id, Role: protocol.Runner})
	request := protocol.JobRequest{Command: "go"}
	job, _, err := h.dispatch(request, id, sessionInput{})
	if err != nil {
		t.Fatal(err)
	}
	if msg, err := readEnvelope(c); err != nil || msg.Type != protocol.DispatchJob {
		t.Fatal("missing dispatch")
	}
	if err := h.SetDrain(id, true); err != nil {
		t.Fatal(err)
	}
	if n := h.Status().Nodes[0]; !n.Draining || n.Drained || n.Paused {
		t.Fatalf("incorrect draining state %+v", n)
	}
	for _, target := range []string{id, ""} {
		if _, code, err := h.dispatch(request, target, sessionInput{}); err == nil || code != http.StatusConflict {
			t.Fatalf("admitted %s during drain", target)
		}
	}
	sendTestWorker(t, c, protocol.JobResultMessage, job.JobID, id, protocol.JobResult{JobID: job.JobID, Status: protocol.Succeeded})
	if next, err := readEnvelope(c); err != nil || next.Type != protocol.JobAckMessage {
		t.Fatalf("unexpected cancellation or reply: %s %v", next.Type, err)
	}
	if !h.Status().Nodes[0].Drained {
		t.Fatal("still draining after completion")
	}
	if err := h.SetDrain("", true); err != nil {
		t.Fatal(err)
	}
	c.Close()
	h.Close()
	s.Close()
	restarted, server := startTokenTestHub(t, cfg)
	registerTestWorker(t, server, cfg.Token, protocol.NodeInfo{NodeID: id, Role: protocol.Runner})
	if !restarted.Status().Drained || !restarted.Status().Nodes[0].NodeDrain {
		t.Fatal("maintenance not restored")
	}
	if err := restarted.SetDrain("", false); err != nil {
		t.Fatal(err)
	}
	if !restarted.Status().Nodes[0].Draining {
		t.Fatal("global resume cleared node drain")
	}
	if err := restarted.SetDrain(id, false); err != nil {
		t.Fatal(err)
	}
	admitted, _, err := restarted.dispatch(request, id, sessionInput{})
	if err != nil {
		t.Fatal(err)
	}
	if err = restarted.emergency(id); err != nil {
		t.Fatal(err)
	}
	current, _ := restarted.store.Get(admitted.JobID)
	if current.Status != protocol.Cancelling || !restarted.Status().Nodes[0].Paused {
		t.Fatal("emergency stop missed non-GUI task")
	}
}

func TestNetworkPlacementAndCache(t *testing.T) {
	nodes := []protocol.NodeInfo{
		{NodeID: "slow", Role: protocol.Runner, Online: true, Network: protocol.NetworkMetrics{Path: "bridge", RTTMillis: 150, ToWorker: 1 << 20, ToHub: 1 << 20}},
		{NodeID: "fast", Role: protocol.Runner, Online: true, Metrics: protocol.NodeMetrics{CPUPercent: 9}, Network: protocol.NetworkMetrics{Path: "lan", RTTMillis: 1, ToWorker: 100 << 20, ToHub: 100 << 20}},
	}
	selectID := func(s protocol.ScheduleSelector, want string) {
		t.Helper()
		n, err := SelectNode(nodes, s)
		if err != nil || n.NodeID != want {
			t.Fatalf("want %s, got %s: %v", want, n.NodeID, err)
		}
	}
	selectID(protocol.ScheduleSelector{InputBytes: 8 << 20}, "fast")
	selectID(protocol.ScheduleSelector{OutputBytes: 16 << 20}, "fast")
	selectID(protocol.ScheduleSelector{TargetNode: "slow", InputBytes: 8 << 20}, "slow")
	selectID(protocol.ScheduleSelector{Strategy: protocol.LeastLoaded, InputBytes: 8 << 20}, "slow")
	nodes[0].Network.Reconnects = 4
	selectID(protocol.ScheduleSelector{}, "fast")
	nodes[0].Network.Reconnects = 0
	now := time.Now()
	h := Hub{now: func() time.Time { return now }, nodes: map[string]protocol.NodeInfo{"slow": nodes[0], "fast": nodes[1]}}
	h.recordConnectLocked("slow")
	h.recordProbe("slow", "repo", "head", true, 0)
	base := &protocol.SyncPayload{RepoID: "repo", HEAD: "head"}
	got, err := h.selectSnapshotNode(protocol.ScheduleSelector{}, false, base, protocol.SyncRepoJob)
	if err != nil || got.NodeID != "slow" || !got.Network.Cached {
		t.Fatalf("cache affinity: %s %v", got.NodeID, err)
	}
	now = now.Add(time.Hour)
	got, err = h.selectSnapshotNode(protocol.ScheduleSelector{}, false, base, protocol.SyncRepoJob)
	if err != nil || got.NodeID != "fast" {
		t.Fatal("expired cache retained")
	}
	h.recordConnectLocked("fast")
	for range 3 {
		for id, ms := range map[string]int64{"slow": 20000, "fast": 2000} {
			h.observeCostLocked(protocol.JobRecord{NodeID: id, Request: protocol.JobRequest{Kind: protocol.Command}, JobResult: protocol.JobResult{Status: protocol.Succeeded, DurationMS: ms}})
		}
	}
	h.predictLocked(nodes, protocol.ScheduleSelector{}, protocol.Command, false)
	selectID(protocol.ScheduleSelector{}, "fast")
}
