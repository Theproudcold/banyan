package hub

import (
	"crypto/subtle"
	"errors"
	"maps"

	"banyan/internal/bridge"
	"banyan/internal/protocol"
)

var errDeviceConflict = errors.New("device identity conflict")

// Called under hub.mu after authenticating the code or invitation and TLS peer.
// Only a worker credential can be reused. A controller may share the same key.
func (hub *Hub) preparePairDeviceLocked(pin string, req bridge.WorkerPairRequest) (IssuedToken, map[string]storedToken, storedToken, bool, error) {
	access := Access{Scope: PairScopeWorker, DevicePin: pin}
	var id string
	for existing, t := range hub.tokens.issued {
		if t.Access == access && (id == "" || existing == req.PreviousID ||
			id != req.PreviousID && t.createdAt.After(hub.tokens.issued[id].createdAt)) {
			id = existing
		}
	}
	if req.PreviousID != "" && id != req.PreviousID {
		old, exists := hub.tokens.issued[req.PreviousID]
		if exists {
			if id != "" || old.Access != (Access{}) {
				return IssuedToken{}, nil, storedToken{}, false, errDeviceConflict
			}
			want := bridge.MigrationProof(old.digest, hub.endpoint.Pin(), pin, req.Code, req.PreviousID)
			if subtle.ConstantTimeCompare([]byte(want), []byte(req.Proof)) != 1 {
				return IssuedToken{}, nil, storedToken{}, false, errDeviceConflict
			}
			id = req.PreviousID
		}
	}
	if id == "" {
		id = "worker-" + requestID()
	}
	return hub.prepareIssueDeviceLocked(id, access)
}

func (hub *Hub) acceptsNodeLocked(id string, c workerCredential) bool {
	// Shared credentials and trusted transports cannot replace a bound worker.
	pin := hub.tokens.issued[id].DevicePin
	return hub.tokens.accepts(c) && (pin == "" || (c.nodeID == id && c.DevicePin == pin))
}

// applyIdentityLocked verifies and applies identity fields under hub.mu and
// returns a newly observed hardware fingerprint to persist outside hub.mu.
func (hub *Hub) applyIdentityLocked(node *protocol.NodeInfo, c workerCredential) string {
	// Ignore any self-declared public key or change flag.
	node.DeviceFingerprint, node.HardwareChanged = c.DevicePin, false
	if c.DevicePin == "" || !bridge.ValidPin(node.HardwareFingerprint) {
		node.HardwareFingerprint = ""
		return ""
	}
	t := hub.tokens.issued[node.NodeID]
	if t.hardware == "" {
		return node.HardwareFingerprint
	}
	if t.hardware != node.HardwareFingerprint {
		node.HardwareChanged = true
		hub.logger.Printf("hardware fingerprint changed for node %q; check device replacement or cloning", node.NodeID)
	}
	return ""
}

func (hub *Hub) ensureHardwareFingerprint(nodeID, hardware string, c workerCredential) {
	if c.DevicePin == "" || !bridge.ValidPin(hardware) {
		return
	}
	hub.mu.Lock()
	t, ok := hub.tokens.issued[nodeID]
	needPersist := !hub.closed && ok && t.hardware == "" && hub.acceptsNodeLocked(nodeID, c)
	hub.mu.Unlock()
	if !needPersist {
		return
	}
	hub.tokensMu.Lock()
	defer hub.tokensMu.Unlock()
	hub.mu.Lock()
	t, ok = hub.tokens.issued[nodeID]
	if hub.closed || !ok || t.hardware != "" || !hub.acceptsNodeLocked(nodeID, c) {
		hub.mu.Unlock()
		return
	}
	t.hardware = hardware
	issued := maps.Clone(hub.tokens.issued)
	issued[nodeID] = t
	hub.mu.Unlock()
	if err := hub.tokens.writeFile(issued); err != nil {
		hub.logger.Printf("cannot save hardware fingerprint for %q: %v", nodeID, err)
		return
	}
	hub.mu.Lock()
	hub.tokens.issued = issued
	hub.mu.Unlock()
}

func (hub *Hub) recordIdentityLocked(node *protocol.NodeInfo, c workerCredential) {
	hw := hub.applyIdentityLocked(node, c)
	if hw == "" {
		return
	}
	t := hub.tokens.issued[node.NodeID]
	t.hardware = hw
	issued := maps.Clone(hub.tokens.issued)
	issued[node.NodeID] = t
	if err := hub.tokens.save(issued); err != nil {
		hub.logger.Printf("cannot save hardware fingerprint for %q: %v", node.NodeID, err)
	}
}
