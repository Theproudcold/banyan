package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"banyan/internal/protocol"
)

const nodeConfigTimeout = 30 * time.Second

func isNodeConfigRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPut {
		return false
	}
	path, ok := strings.CutPrefix(r.URL.EscapedPath(), "/api/nodes/")
	id, suffix, found := strings.Cut(path, "/")
	return ok && found && id != "" && suffix == "config"
}

func (hub *Hub) serveGetNodeConfig(w http.ResponseWriter, r *http.Request) {
	request := protocol.GetNodeConfigRequest{IncludeTools: true}
	query := r.URL.Query()
	if query.Has("tools") {
		switch query.Get("tools") {
		case "0":
			request.IncludeTools = false
		case "1":
		default:
			writeError(w, http.StatusBadRequest, "tools must be 0 or 1")
			return
		}
	}
	nodeID := r.PathValue("id")
	ctx, cancel := context.WithTimeout(r.Context(), nodeConfigTimeout)
	defer cancel()
	envelope, _, err := hub.callWorkerPeer(ctx, nodeID, protocol.GetNodeConfig, protocol.NodeConfigResult, request)
	if err != nil {
		writeRPCError(w, err)
		return
	}
	var response protocol.NodeConfigSnapshot
	if json.Unmarshal(envelope.Payload, &response) != nil || response.NodeID != nodeID {
		writeError(w, http.StatusBadGateway, "worker returned an invalid node configuration")
		return
	}
	if response.Error != "" {
		writeJSON(w, http.StatusBadGateway, response)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (hub *Hub) serveUpdateNodeConfig(w http.ResponseWriter, r *http.Request) {
	var request *protocol.UpdateNodeConfigRequest
	if err := readJSON(w, r, &request); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if request == nil {
		writeError(w, http.StatusBadRequest, "node configuration requires a JSON object")
		return
	}
	nodeID := r.PathValue("id")
	ctx, cancel := context.WithTimeout(r.Context(), nodeConfigTimeout)
	defer cancel()
	envelope, worker, err := hub.callWorkerPeer(ctx, nodeID, protocol.UpdateNodeConfig, protocol.UpdateNodeConfigResult, request)
	if err != nil {
		writeRPCError(w, err)
		return
	}
	var response protocol.UpdateNodeConfigResponse
	if json.Unmarshal(envelope.Payload, &response) != nil || response.NodeID != nodeID ||
		response.Config != nil && response.Config.NodeID != nodeID || response.Node != nil && response.Node.NodeID != nodeID {
		writeError(w, http.StatusBadGateway, "worker returned an invalid node configuration update")
		return
	}
	if response.Error != "" {
		writeJSON(w, http.StatusBadGateway, response)
		return
	}
	if response.Node != nil {
		hub.mu.Lock()
		if hub.closed || hub.workers[nodeID] != worker {
			hub.mu.Unlock()
			writeRPCError(w, errWorkerUnavailable)
			return
		}
		hub.applyNodeConfigLocked(worker, response)
		hub.mu.Unlock()
	}
	writeJSON(w, http.StatusOK, response)
}

func (hub *Hub) applyNodeConfigLocked(worker *peer, response protocol.UpdateNodeConfigResponse) {
	if response.Config != nil {
		if response.Config.ConfigRevision < worker.configRevision {
			return
		}
		worker.configRevision = response.Config.ConfigRevision
	}
	node := hub.nodes[response.NodeID]
	updated := response.Node
	node.Name, node.Plugins = updated.Name, updated.Plugins
	node.MaxConcurrentJobs = updated.MaxConcurrentJobs
	node.WorkstationMaxCPU, node.WorkstationMinFreeMemMB = updated.WorkstationMaxCPU, updated.WorkstationMinFreeMemMB
	hub.applyNodeUpdateLocked(&node, protocol.NodeUpdatePayload{
		Capabilities: updated.Capabilities, Agents: updated.Agents, Env: updated.Env, CapabilityRev: updated.CapabilityRev,
	})
	hub.nodes[node.NodeID] = node
	if response.Changed {
		hub.publishEventLocked(protocol.ClusterEvent{Type: "node.updated", NodeID: node.NodeID, CapabilityRev: node.CapabilityRev})
	}
}
