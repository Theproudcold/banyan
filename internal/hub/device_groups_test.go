package hub

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"banyan/internal/bridge"
	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/ws"
)

// Issue separate IDs as older Hubs did, then use the real device TLS and
// WebSocket registration paths.
func historicalWorker(t *testing.T, h *Hub, address, dir, id, hardware string) (config.Config, *ws.Conn) {
	t.Helper()
	key, err := bridge.LoadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	token, err := h.issueDeviceLocked(id, Access{Scope: PairScopeWorker, DevicePin: key.Pin})
	h.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{HubURL: address, HubPin: h.endpoint.Pin(), DataDir: dir, Token: token.Token, NodeID: id}
	raw, err := bridge.Dial(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := ws.DialSecure(t.Context(), raw, http.Header{"Authorization": {"Bearer " + token.Token}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	sendTestWorker(t, conn, protocol.Register, "", id, protocol.NodeInfo{NodeID: id, Name: "same host", Role: protocol.Runner, Capabilities: []string{id}, HardwareFingerprint: hardware})
	if ack, err := readEnvelope(conn); err != nil || ack.Type != protocol.RegisterAck {
		t.Fatalf("register %s: %v", id, err)
	}
	return cfg, conn
}

func groupRequest(t *testing.T, h *Hub, req DeviceGroupRequest, token string, want int) {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	tokenRequest(t, h, "POST", "/api/devices/group", token, string(body), want)
}

func TestDeviceGroupsKeepRunningJobsAndExactTargets(t *testing.T) {
	cfg := config.Config{DataDir: t.TempDir(), Token: "admin"}
	h, s := startTokenTestHub(t, cfg)
	hw := strings.Repeat("1", 64)
	dir := t.TempDir()
	a, _ := historicalWorker(t, h, s.URL, dir, "a", hw)
	b, conn := historicalWorker(t, h, s.URL, dir, "b", hw)
	c, _ := historicalWorker(t, h, s.URL, t.TempDir(), "c", hw)
	status := h.Status()
	if len(status.Nodes) != 2 || len(status.DeviceGroups["a"].Aliases) != 1 || status.DeviceGroups["a"].Aliases[0].NodeID != "b" {
		t.Fatalf("same key did not collapse: %v", status.DeviceGroups)
	}
	job, _, err := h.dispatch(protocol.JobRequest{Command: "fixture", Selector: protocol.ScheduleSelector{TargetNode: "b"}}, "", sessionInput{})
	if err != nil || job.NodeID != "b" {
		t.Fatalf("exact ID dispatch: %v", err)
	}
	if msg, err := readEnvelope(conn); err != nil || msg.RequestID != job.JobID {
		t.Fatalf("dispatch: %v", err)
	}
	sendTestWorker(t, conn, protocol.JobAckMessage, job.JobID, "b", protocol.JobAck{JobID: job.JobID})
	waitUntil(t, "worker ack", func() bool { j, _ := h.store.Get(job.JobID); return j.Status == protocol.Running })
	status = h.Status()
	busy := status.DeviceGroups["b"]
	if len(busy.Candidates) != 1 || busy.Candidates[0] != "c" || len(busy.Aliases) != 1 {
		t.Fatal("busy registration not selected or candidate missing")
	}
	req := DeviceGroupRequest{Action: "merge", NodeID: "b", Revision: busy.Revision, OtherID: "c", OtherRevision: status.DeviceGroups["c"].Revision}
	groupRequest(t, h, req, b.Token, 401)
	stale := req
	stale.Revision = "outdated"
	groupRequest(t, h, stale, "admin", 409)
	groupRequest(t, h, req, "admin", 204)
	groupRequest(t, h, req, "admin", 409)
	status = h.Status()
	g := status.DeviceGroups["b"]
	if len(status.Nodes) != 1 || status.Nodes[0].NodeID != "b" || !g.Confirmed || len(status.Registrations()) != 3 {
		t.Fatal("manual grouping lost members")
	}
	for _, client := range []config.Config{a, b, c} {
		deviceRequest(t, client, "GET", "/api/worker/self", "", 200)
		if !h.IsNodeOnline(client.NodeID) {
			t.Fatal("registration disconnected")
		}
	}
	if _, err := h.selectJobNode(protocol.ScheduleSelector{TargetNode: "a", RequireCaps: []string{"c"}}, false); err == nil {
		t.Fatal("capabilities leaked across registrations")
	}
	if target, err := h.selectJobNode(protocol.ScheduleSelector{TargetNode: "c"}, false); err != nil || target.NodeID != "c" {
		t.Fatal("alias no longer targetable")
	}
	store, err := openTokenStore(cfg.DataDir, nil, h.token)
	if err != nil {
		t.Fatal(err)
	}
	restarted := &Hub{tokens: store}
	nodes, groups := restarted.groupDevicesLocked(status.Nodes)
	if len(nodes) != 1 || !groups["b"].Confirmed || len(groups["b"].Aliases) != 2 {
		t.Fatal("mapping lost on reload")
	}
	groupRequest(t, h, DeviceGroupRequest{Action: "split", NodeID: "b", Revision: g.Revision}, "admin", 204)
	if len(h.Status().Nodes) != 2 || len(h.Status().DeviceGroups["b"].Aliases) != 1 {
		t.Fatal("split must preserve automatic grouping")
	}
	if j, _ := h.store.Get(job.JobID); j.Status != protocol.Running || j.NodeID != "b" {
		t.Fatal("running job changed")
	}
	sendTestWorker(t, conn, protocol.JobResultMessage, job.JobID, "b", protocol.JobResult{JobID: job.JobID, Status: protocol.Succeeded})
	waitUntil(t, "completion on original socket", func() bool { j, _ := h.store.Get(job.JobID); return j.NodeID == "b" && j.Status == protocol.Succeeded })
	_ = conn.Close()
	waitUntil(t, "online alias promoted", func() bool { return len(h.Status().DeviceGroups["a"].Aliases) == 1 })
}

func TestDeviceGroupsRejectConflictingEvidenceAndRestrictedRoles(t *testing.T) {
	h, s := startTokenTestHub(t, config.Config{DataDir: t.TempDir(), Token: "admin"})
	dir := t.TempDir()
	historicalWorker(t, h, s.URL, dir, "one", strings.Repeat("a", 64))
	historicalWorker(t, h, s.URL, dir, "two", strings.Repeat("b", 64))
	historicalWorker(t, h, s.URL, t.TempDir(), "three", "")
	if result := h.Status(); len(result.Nodes) != 3 || len(result.DeviceGroups) != 0 {
		t.Fatal("conflicting or missing hardware must not produce a manual match")
	}
	h.mu.Lock()
	viewer, err := h.issueDeviceLocked("viewer", Access{Scope: "viewer"})
	h.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	req := DeviceGroupRequest{Action: "merge", NodeID: "one", OtherID: "three", Revision: "invalid"}
	groupRequest(t, h, req, viewer.Token, 403)
	groupRequest(t, h, req, "admin", 409)
}

func TestDeviceGroupsLegacyLANIsTemporary(t *testing.T) {
	live := protocol.NodeInfo{NodeID: "host", Name: "Lab", OS: "windows", Arch: "amd64", RemoteAddr: "192.168.1.2", Online: true}
	live.Network.Path = "lan"
	old := live
	old.NodeID, old.Name, old.RemoteAddr, old.Online = "old", " lab ", "::ffff:192.168.1.2", false
	h := &Hub{}
	list, groups := h.groupDevicesLocked([]protocol.NodeInfo{old, live})
	g := groups[live.NodeID]
	if len(list) != 1 || list[0].NodeID != live.NodeID || !g.Legacy || g.Revision != "" || len(g.Aliases) != 1 || g.Aliases[0].NodeID != old.NodeID {
		t.Fatal("expected one unverified group with the original offline registration")
	}
	for _, change := range []func(*protocol.NodeInfo){
		func(n *protocol.NodeInfo) { n.Online = true },
		func(n *protocol.NodeInfo) { n.Network.Path = "ssh" },
		func(n *protocol.NodeInfo) { n.Arch = "arm64" },
		func(n *protocol.NodeInfo) { n.Name = "other" },
		func(n *protocol.NodeInfo) { n.RemoteAddr = "192.168.1.3" },
		func(n *protocol.NodeInfo) { n.DeviceFingerprint = strings.Repeat("a", 64) },
		func(n *protocol.NodeInfo) { n.Metrics.ActiveJobs = 1 },
	} {
		changed := old
		change(&changed)
		if result, _ := h.groupDevicesLocked([]protocol.NodeInfo{live, changed}); len(result) != 2 {
			t.Fatal("unsafe legacy fold")
		}
	}
	h.inflight = map[string]map[string]bool{"old": {"unfinished": false}}
	if result, _ := h.groupDevicesLocked([]protocol.NodeInfo{live, old}); len(result) != 2 {
		t.Fatal("offline worker with unfinished jobs hidden")
	}
}

func TestRestrictedRolePermitsSessionDotsAndWorkflowWait(t *testing.T) {
	h, _ := startTokenTestHub(t, config.Config{DataDir: t.TempDir(), Token: "admin"})
	h.mu.Lock()
	viewer, err := h.issueDeviceLocked("viewer-rbac", Access{Scope: "viewer"})
	if err != nil {
		h.mu.Unlock()
		t.Fatal(err)
	}
	operator, err := h.issueDeviceLocked("operator-rbac", Access{Scope: "operator", Target: "n1"})
	h.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	wfID := requestID()
	for _, tok := range []string{viewer.Token, operator.Token} {
		tokenRequest(t, h, "GET", "/api/sessions/team.v1", tok, "", http.StatusNotFound)
		tokenRequest(t, h, "GET", "/api/workflows/"+wfID+"/wait", tok, "", http.StatusNotFound)
		tokenRequest(t, h, "GET", "/api/sessions/team..v1", tok, "", http.StatusForbidden)
		tokenRequest(t, h, "GET", "/api/workflows/not-a-job-id/wait", tok, "", http.StatusForbidden)
		tokenRequest(t, h, "POST", "/api/workflows/"+wfID+"/cancel", tok, "", http.StatusForbidden)
	}
}
