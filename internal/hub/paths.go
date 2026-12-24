package hub

import (
	"net/http"

	"banyan/internal/bridge"
	"banyan/internal/protocol"
	"banyan/internal/ws"
)

// attachPath follows normal worker authentication. A second connection
// must present the same device key, worker credential and live registration.
// It never enters register(), so no job replay or owner change occurs.
func (h *Hub) attachPath(w http.ResponseWriter, r *http.Request, credential workerCredential, session string) {
	id := credential.nodeID
	path := bridge.Path(r)
	if id == "" || credential.DevicePin == "" || (path != "direct" && path != "p2p") {
		http.Error(w, "direct device connection required", http.StatusForbidden)
		return
	}
	h.mu.Lock()
	owner := h.workers[id]
	var current *ws.PathConn
	if !h.closed && owner != nil && owner.credential == credential && h.tokens.accepts(credential) && h.nodes[id].Network.Path == "bridge" {
		current, _ = owner.conn.(*ws.PathConn)
	}
	h.mu.Unlock()
	if current == nil || session != current.Session() {
		http.Error(w, "registration unavailable", http.StatusConflict)
		return
	}
	next, err := ws.Upgrade(w, r)
	if err != nil {
		return
	}
	address := pairClientIP(r.RemoteAddr)
	route := connectionPath(r.Context(), credential, address)
	if err = current.Offer(next, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.closed || h.workers[id] != owner {
			return
		}
		node := h.nodes[id]
		node.RemoteAddr = address
		node.Network.Path, node.Network.Region, node.Network.PunchFailure = route, "", ""
		node.Network.AutoRetry, node.Network.Promoted = false, true
		h.nodes[id] = node
		h.publishEventLocked(protocol.ClusterEvent{Type: "node.updated", NodeID: id, CapabilityRev: node.CapabilityRev})
	}); err != nil {
		next.Close()
	}
}

func validPathFailure(reason string) bool {
	switch reason {
	case "disabled", "identity", "relay_pair", "not_negotiated", "unpaired", "udp_bind", "udp_timeout", "invalid_candidate", "udp_io", "quic_handshake", "quic_timeout", "quic_stream", "session_binding", "peer_failed", "handover":
		return true
	}
	return false
}
