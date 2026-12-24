package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"banyan/internal/protocol"
)

func (hub *Hub) servePluginDiscover(w http.ResponseWriter, r *http.Request) {
	var input protocol.PluginDiscoverRequest
	if err := readJSON(w, r, &input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(input.Plugin) == "" {
		writeError(w, http.StatusBadRequest, "plugin is required")
		return
	}
	node, err := hub.discoveryNode(input)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 130*time.Second)
	defer cancel()
	envelope, err := hub.callWorker(ctx, node.NodeID, protocol.PluginDiscover, protocol.PluginResult, input)
	if err != nil {
		writeRPCError(w, err)
		return
	}
	var result protocol.PluginDiscoverResponse
	if json.Unmarshal(envelope.Payload, &result) != nil || result.Plugin != input.Plugin || result.NodeID != node.NodeID {
		writeError(w, http.StatusBadGateway, "worker returned an invalid discovery response")
		return
	}
	if result.Error != "" {
		writeError(w, http.StatusBadGateway, result.Error)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (hub *Hub) discoveryNode(input protocol.PluginDiscoverRequest) (protocol.NodeInfo, error) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.closed {
		return protocol.NodeInfo{}, errWorkerUnavailable
	}
	nodes := hub.nodeList()
	for i := range nodes {
		// Tool descriptions are available for inspection on any online worker.
		nodes[i].Paused = false
	}
	return selectNodeWithGUI(nodes, protocol.ScheduleSelector{TargetNode: input.TargetNode, RequirePlugin: input.Plugin}, false, false)
}

func (hub *Hub) servePluginCall(w http.ResponseWriter, r *http.Request) {
	var input protocol.PluginCallRequest
	if err := readJSON(w, r, &input); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	session, ok := readJobSession(w, r, nil, "")
	if !ok {
		return
	}
	if strings.TrimSpace(input.Plugin) == "" || strings.TrimSpace(input.Tool) == "" {
		writeError(w, http.StatusBadRequest, "plugin and tool are required")
		return
	}
	if input.TimeoutSec < 0 || input.TimeoutSec > 86400 {
		writeError(w, http.StatusBadRequest, "timeout_sec must be between 0 and 86400")
		return
	}
	args := bytes.TrimSpace(input.Arguments)
	if len(args) != 0 && args[0] != '{' {
		writeError(w, http.StatusBadRequest, "tool arguments must be a JSON object")
		return
	}
	input.Selector.RequirePlugin = input.Plugin
	session.setHints("", input.Plugin+"."+input.Tool)
	payload, err := json.Marshal(input)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	job, status, err := hub.dispatch(protocol.JobRequest{
		Kind: protocol.PluginJob, Selector: input.Selector, Payload: payload,
	}, "", session)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	// Short calls return their result directly. Long calls expose a durable job ID.
	w.Header().Set("Location", "/api/jobs/"+job.JobID)
	if r.Header.Get("Prefer") == "respond-async" {
		w.Header().Set("Preference-Applied", "respond-async")
		writeJSON(w, http.StatusAccepted, publicJob(job))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if current, ok, _ := hub.waitJob(ctx, job.JobID); ok {
		job = current
	}
	if r.Context().Err() != nil {
		return
	}
	if job.Terminal() {
		writeJSON(w, http.StatusOK, publicJob(job))
	} else {
		writeJSON(w, http.StatusAccepted, publicJob(job))
	}
}
