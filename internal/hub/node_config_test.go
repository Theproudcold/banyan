package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/worker"
)

func TestNodeConfigAPIUpdatesStatus(t *testing.T) {
	cfg := config.Defaults()
	cfg.Token, cfg.DataDir, cfg.WorkspaceRoot = "node-config-admin", t.TempDir(), t.TempDir()
	cfg.NodeID, cfg.NodeName, cfg.Role = "config-runner", "Original name", protocol.Runner
	cfg.WorkerTokens = map[string]string{cfg.NodeID: "node-config-worker"}
	cfg.HeartbeatIntervalMS = 9000
	mesh, server := startTokenTestHub(t, cfg)
	path := "/api/nodes/" + cfg.NodeID + "/config"

	for _, method := range []string{http.MethodGet, http.MethodPut} {
		tokenRequest(t, mesh, method, path, cfg.WorkerTokens[cfg.NodeID], "{}", http.StatusForbidden)
		tokenRequest(t, mesh, method, path, cfg.Token, "{}", http.StatusServiceUnavailable)
	}
	tokenRequest(t, mesh, http.MethodPut, path, cfg.Token, "null", http.StatusBadRequest)
	tokenRequest(t, mesh, http.MethodGet, path+"?tools=invalid", cfg.Token, "", http.StatusBadRequest)

	workerCfg := cfg
	workerCfg.HubURL, workerCfg.Token, workerCfg.DataDir = server.URL, cfg.WorkerTokens[cfg.NodeID], t.TempDir()
	node, err := worker.New(workerCfg, worker.WithCapabilityProbes(
		func(context.Context, string, []string, map[string]string) (string, error) { return "fixture", nil },
		func(context.Context) protocol.DeviceCapabilities { return protocol.DeviceCapabilities{} },
	))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- node.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("worker shutdown: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("worker shutdown timed out")
		}
	})
	waitUntil(t, "config worker registers", func() bool { return mesh.IsNodeOnline(cfg.NodeID) })
	var before protocol.NodeConfigSnapshot
	apiRequest(t, server, cfg.Token, http.MethodGet, path+"?tools=0", nil, http.StatusOK, &before)
	if before.NodeName != cfg.NodeName || before.Writable || len(before.Plugins) == 0 || before.Tools != nil {
		t.Fatalf("GET config = %+v", before)
	}
	events := make(chan protocol.ClusterEvent, 16)
	metrics := protocol.NodeMetrics{ActiveJobs: 8, CPUPercent: 18}
	mesh.mu.Lock()
	original := mesh.nodes[cfg.NodeID]
	original.Paused, original.Metrics = true, metrics
	mesh.nodes[cfg.NodeID] = original
	mesh.events[events] = struct{}{}
	mesh.mu.Unlock()
	defer func() {
		mesh.mu.Lock()
		delete(mesh.events, events)
		mesh.mu.Unlock()
	}()

	var update protocol.UpdateNodeConfigResponse
	apiRequest(t, server, cfg.Token, http.MethodPut, path, protocol.UpdateNodeConfigRequest{
		NodeName: new("Updated name"), MaxConcurrentJobs: new(3), WorkstationMaxCPU: new(64.0),
		WorkstationMinFreeMemMB: new(uint64(9000)), Plugins: map[string]bool{"chrome-devtools": true},
		Agents: map[string]protocol.NodeAgentSetting{"codex": {Enabled: new(false), Args: []string{}}},
	}, http.StatusOK, &update)
	if !update.Changed || !update.Reloaded || update.Config == nil || update.Node == nil ||
		update.Config.ConfigRevision != before.ConfigRevision+1 || update.Config.Agents["codex"].Args == nil {
		t.Fatalf("PUT config = %+v", update)
	}
	var status Status
	apiRequest(t, server, cfg.Token, http.MethodGet, "/api/status", nil, http.StatusOK, &status)
	if len(status.Nodes) != 1 {
		t.Fatalf("status = %+v", status)
	}
	latest := status.Nodes[0]
	if latest.Name != "Updated name" || latest.MaxConcurrentJobs != 3 || latest.WorkstationMaxCPU != 64 ||
		latest.WorkstationMinFreeMemMB != 9000 || !slices.Contains(latest.Capabilities, "chrome-devtools") ||
		len(latest.Plugins) != 1 || latest.Plugins[0].Name != "chrome-devtools" ||
		!latest.Online || !latest.Paused || latest.RemoteAddr != original.RemoteAddr || latest.LastSeen.Before(original.LastSeen) || latest.Metrics != metrics {
		t.Fatalf("status immediately after PUT = %+v", latest)
	}
	if !slices.ContainsFunc(latest.Agents, func(status protocol.AgentStatus) bool {
		return status.Name == "codex" && !status.Enabled
	}) {
		t.Fatalf("updated agent status missing: %+v", latest.Agents)
	}
	var after protocol.NodeConfigSnapshot
	apiRequest(t, server, cfg.Token, http.MethodGet, path+"?tools=0", nil, http.StatusOK, &after)
	if after.NodeName != latest.Name || after.ConfigRevision != update.Config.ConfigRevision {
		t.Fatalf("GET after PUT = %+v", after)
	}
	for {
		select {
		case event := <-events:
			if event.Type == "node.updated" && event.NodeID == cfg.NodeID {
				return
			}
		default:
			t.Fatal("node.updated event was not published")
		}
	}
}

func TestNodeConfigIgnoresOlderUpdateResponse(t *testing.T) {
	mesh, _ := startTokenTestHub(t, config.Config{Token: "config-admin", DataDir: t.TempDir()})
	peer := new(peer)
	mesh.mu.Lock()
	defer mesh.mu.Unlock()
	mesh.nodes["config-worker"] = protocol.NodeInfo{NodeID: "config-worker", Online: true}
	for _, rev := range []uint64{2, 1} {
		mesh.applyNodeConfigLocked(peer, protocol.UpdateNodeConfigResponse{
			NodeID: "config-worker", Changed: true,
			Config: &protocol.NodeConfigSnapshot{ConfigRevision: rev},
			Node:   &protocol.NodeInfo{MaxConcurrentJobs: int(rev), CapabilityRev: rev},
		})
	}
	if node := mesh.nodes["config-worker"]; node.MaxConcurrentJobs != 2 || node.CapabilityRev != 2 || !node.Online {
		t.Fatalf("stale response changed node status: %+v", node)
	}
}

func TestGetNodeConfigToolsQuery(t *testing.T) {
	cfg := config.Config{Token: "query-admin", DataDir: t.TempDir()}
	_, server := startTokenTestHub(t, cfg)
	node := protocol.NodeInfo{NodeID: "query-worker", Role: protocol.Runner}
	conn, _ := registerTestWorker(t, server, cfg.Token, node)
	code := make(chan error, 1)
	go func() {
		for _, want := range []bool{true, true, false} {
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			raw, err := conn.ReadText()
			if err != nil {
				code <- err
				return
			}
			var envelope protocol.Envelope
			var request protocol.GetNodeConfigRequest
			if json.Unmarshal(raw, &envelope) != nil || envelope.Type != protocol.GetNodeConfig ||
				json.Unmarshal(envelope.Payload, &request) != nil || request.IncludeTools != want {
				code <- errors.New("worker received an unexpected config request")
				return
			}
			response, err := protocol.NewEnvelope(protocol.NodeConfigResult, envelope.RequestID, node.NodeID, protocol.NodeConfigSnapshot{NodeID: node.NodeID})
			if err == nil {
				raw, err = json.Marshal(response)
			}
			if err == nil {
				err = conn.WriteText(raw)
			}
			if err != nil {
				code <- err
				return
			}
		}
		code <- nil
	}()
	for _, query := range []string{"", "?tools=1", "?tools=0"} {
		apiRequest(t, server, cfg.Token, http.MethodGet, "/api/nodes/"+node.NodeID+"/config"+query, nil, http.StatusOK, nil)
	}
	if err := <-code; err != nil {
		t.Fatal(err)
	}
}
