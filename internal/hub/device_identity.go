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
func (hub *Hub) pairDeviceLocked(pin string, req bridge.WorkerPairRequest) (IssuedToken, error) {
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
				return IssuedToken{}, errDeviceConflict
			}
			want := bridge.MigrationProof(old.digest, hub.endpoint.Pin(), pin, req.Code, req.PreviousID)
			if subtle.ConstantTimeCompare([]byte(want), []byte(req.Proof)) != 1 {
				return IssuedToken{}, errDeviceConflict
			}
			id = req.PreviousID
		}
	}
	if id == "" {
		id = "worker-" + requestID()
	}
	return hub.issueDeviceLocked(id, access)
}

func (hub *Hub) acceptsNodeLocked(id string, c workerCredential) bool {
	// Shared credentials and trusted transports cannot replace a bound worker.
	pin := hub.tokens.issued[id].DevicePin
	return hub.tokens.accepts(c) && (pin == "" || (c.nodeID == id && c.DevicePin == pin))
}

func (hub *Hub) recordIdentityLocked(node *protocol.NodeInfo, c workerCredential) {
	// Ignore any self-declared public key or change flag.
	node.DeviceFingerprint, node.HardwareChanged = c.DevicePin, false
	if c.DevicePin == "" || !bridge.ValidPin(node.HardwareFingerprint) {
		node.HardwareFingerprint = ""
		return
	}
	t := hub.tokens.issued[node.NodeID]
	if t.hardware == "" {
		t.hardware = node.HardwareFingerprint
		issued := maps.Clone(hub.tokens.issued)
		issued[node.NodeID] = t
		if err := hub.tokens.save(issued); err != nil {
			hub.logger.Printf("cannot save hardware fingerprint for %q: %v", node.NodeID, err)
		}
	} else if t.hardware != node.HardwareFingerprint {
		node.HardwareChanged = true
		hub.logger.Printf("hardware fingerprint changed for node %q; check device replacement or cloning", node.NodeID)
	}
}
