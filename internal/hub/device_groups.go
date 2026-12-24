package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"banyan/internal/bridge"
	"banyan/internal/protocol"
)

// Status.Nodes contains one representative per device. Keep each other
// registration intact for exact-ID controls, capabilities and job history.
type DeviceGroup struct {
	Legacy     bool                `json:"legacy,omitempty"`
	Aliases    []protocol.NodeInfo `json:"aliases,omitempty"`
	Candidates []string            `json:"candidates,omitempty"`
	Confirmed  bool                `json:"confirmed,omitempty"`
	Revision   string              `json:"revision,omitempty"`
}

type DeviceGroupRequest struct {
	Action        string `json:"action"`
	NodeID        string `json:"node_id"`
	Revision      string `json:"revision"`
	OtherID       string `json:"other_id,omitempty"`
	OtherRevision string `json:"other_revision,omitempty"`
}

// Registrations is for operations which must visit every individual worker.
func (s Status) Registrations() []protocol.NodeInfo {
	if len(s.DeviceGroups) == 0 {
		return s.Nodes
	}
	var result []protocol.NodeInfo
	for _, n := range s.Nodes {
		result = append(result, n)
		result = append(result, s.DeviceGroups[n.NodeID].Aliases...)
	}
	return result
}

// The scheduler, connections, permissions and job store always use the
// original registrations. Only the status projection uses these groups.
func (h *Hub) groupDevicesLocked(nodes []protocol.NodeInfo) ([]protocol.NodeInfo, map[string]DeviceGroup) {
	type identity struct {
		hardware, group string
		conflict        bool
	}
	byPin := make(map[string]*identity)
	byID := make(map[string]protocol.NodeInfo, len(nodes))
	for _, n := range nodes {
		byID[n.NodeID] = n
	}
	var issued map[string]storedToken
	if h.tokens != nil {
		issued = h.tokens.issued
	}
	for id, t := range issued {
		if t.Scope != PairScopeWorker || !bridge.ValidPin(t.DevicePin) {
			continue
		}
		key := byPin[t.DevicePin]
		if key == nil {
			key = &identity{}
			byPin[t.DevicePin] = key
		}
		if t.hardware != "" {
			if !bridge.ValidPin(t.hardware) || key.hardware != "" && key.hardware != t.hardware {
				key.conflict = true
			}
			key.hardware = t.hardware
		}
		if t.group != "" {
			if key.group != "" && key.group != t.group {
				key.conflict = true
			}
			key.group = t.group
		}
		if n, ok := byID[id]; ok && (n.HardwareChanged || n.DeviceFingerprint != t.DevicePin) {
			key.conflict = true
		}
	}
	// Include a previously registered alias even before it reconnects after
	// a Hub restart. Never invent an online device from a token alone.
	buckets := make(map[string][]protocol.NodeInfo)
	primary := make([]protocol.NodeInfo, 0, len(nodes))
	for _, n := range nodes {
		if t := issued[n.NodeID]; t.Scope != PairScopeWorker || byPin[t.DevicePin] == nil || byPin[t.DevicePin].conflict {
			primary = append(primary, n)
		}
	}
	for id, t := range issued {
		key := byPin[t.DevicePin]
		if t.Scope != PairScopeWorker || key == nil || key.conflict {
			continue
		}
		bucket := t.DevicePin
		if key.group != "" && key.hardware != "" {
			bucket = "manual/" + key.group + "/" + key.hardware
		}
		n, ok := byID[id]
		if !ok {
			n = protocol.NodeInfo{NodeID: id, DeviceFingerprint: t.DevicePin, HardwareFingerprint: t.hardware}
		} else {
			n.Metrics.ActiveJobs = max(n.Metrics.ActiveJobs, len(h.inflight[id]))
		}
		buckets[bucket] = append(buckets[bucket], n)
	}
	groups := make(map[string]DeviceGroup)
	hardware := make(map[string][]string)
	for _, members := range buckets {
		slices.SortFunc(members, func(a, b protocol.NodeInfo) int {
			if a.Online != b.Online {
				if a.Online {
					return -1
				}
				return 1
			}
			_, aSeen := byID[a.NodeID]
			_, bSeen := byID[b.NodeID]
			if aSeen != bSeen {
				if aSeen {
					return -1
				}
				return 1
			}
			if (a.Metrics.ActiveJobs > 0) != (b.Metrics.ActiveJobs > 0) {
				if a.Metrics.ActiveJobs > 0 {
					return -1
				}
				return 1
			}
			if (a.Paused || a.Draining) != (b.Paused || b.Draining) {
				if b.Paused || b.Draining {
					return -1
				}
				return 1
			}
			return strings.Compare(a.NodeID, b.NodeID)
		})
		n := members[0]
		if _, seen := byID[n.NodeID]; !seen {
			continue
		}
		primary = append(primary, n)
		key := byPin[n.DeviceFingerprint]
		if key.hardware != "" {
			hardware[key.hardware] = append(hardware[key.hardware], n.NodeID)
		}
		if len(members) > 1 || key.hardware != "" {
			g := DeviceGroup{Aliases: members[1:]}
			digest := sha256.New()
			encoder := json.NewEncoder(digest)
			for _, member := range members {
				g.Confirmed = g.Confirmed || member.DeviceFingerprint != n.DeviceFingerprint
				_ = encoder.Encode([4]string{member.NodeID, member.DeviceFingerprint, key.hardware, key.group})
			}
			g.Revision = hex.EncodeToString(digest.Sum(nil))
			groups[n.NodeID] = g
		}
	}
	for _, ids := range hardware {
		slices.Sort(ids)
		for _, id := range ids {
			g := groups[id]
			if len(ids) == 1 && len(g.Aliases) == 0 {
				delete(groups, id)
				continue
			}
			for _, other := range ids {
				if id != other {
					g.Candidates = append(g.Candidates, other)
				}
			}
			groups[id] = g
		}
	}
	primary = h.foldLegacyLocked(primary, groups)
	slices.SortFunc(primary, func(a, b protocol.NodeInfo) int { return strings.Compare(a.NodeID, b.NodeID) })
	return primary, groups
}

// A LAN profile is a display hint only. Never persist it or hide a second
// live registration, an unfinished job, a managed SSH host or a verified key.
func (h *Hub) foldLegacyLocked(nodes []protocol.NodeInfo, groups map[string]DeviceGroup) []protocol.NodeInfo {
	type profile struct {
		addr           netip.Addr
		name, os, arch string
	}
	normalize := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
	profiles := make(map[profile][]protocol.NodeInfo)
	for _, n := range nodes {
		if n.DeviceFingerprint != "" || n.HardwareFingerprint != "" || n.HardwareChanged || n.Network.Path != "lan" {
			continue
		}
		addr, err := netip.ParseAddr(n.RemoteAddr)
		if err != nil || !addr.Unmap().IsPrivate() {
			continue
		}
		k := profile{addr.Unmap(), normalize(n.Name), normalize(n.OS), normalize(n.Arch)}
		if k.name != "" && k.os != "" && k.arch != "" {
			profiles[k] = append(profiles[k], n)
		}
	}
	hidden := make(map[string]bool)
	for _, matches := range profiles {
		if len(matches) < 2 {
			continue
		}
		var active string
		var aliases []protocol.NodeInfo
		for _, n := range matches {
			if n.Online {
				if active != "" {
					active = ""
					break
				}
				active = n.NodeID
			} else if len(h.inflight[n.NodeID]) == 0 && n.Metrics.ActiveJobs == 0 {
				aliases = append(aliases, n)
			}
		}
		if active == "" || len(aliases) == 0 {
			continue
		}
		groups[active] = DeviceGroup{Legacy: true, Aliases: aliases}
		for _, n := range aliases {
			hidden[n.NodeID] = true
		}
	}
	return slices.DeleteFunc(nodes, func(n protocol.NodeInfo) bool { return hidden[n.NodeID] })
}

func (h *Hub) serveDeviceGroup(w http.ResponseWriter, r *http.Request) {
	var req DeviceGroupRequest
	if readJSONLimit(w, r, &req, 4096) != nil || req.NodeID == "" || req.Revision == "" ||
		(req.Action != "merge" && req.Action != "split") {
		writeError(w, 400, "invalid device group request")
		return
	}
	h.tokensMu.Lock()
	defer h.tokensMu.Unlock()
	h.mu.Lock()
	_, groups := h.groupDevicesLocked(h.statusNodesLocked())
	current, other := groups[req.NodeID], groups[req.OtherID]
	valid := current.Revision == req.Revision && !h.closed
	group := ""
	if req.Action == "merge" {
		valid = valid && slices.Contains(current.Candidates, req.OtherID) && other.Revision == req.OtherRevision
		group = requestID()
	} else {
		valid = valid && current.Confirmed && req.OtherID == ""
	}
	if !valid {
		h.mu.Unlock()
		writeError(w, 409, "device identities changed; refresh and confirm again")
		return
	}
	// Persist the decision on the existing credentials in one atomic write.
	// No token rotation, connection replacement or job migration is involved.
	issued := maps.Clone(h.tokens.issued)
	set := func(id string) {
		t := issued[id]
		t.group = group
		issued[id] = t
	}
	for _, id := range []string{req.NodeID, req.OtherID} {
		if id == "" {
			continue
		}
		set(id)
		for _, n := range groups[id].Aliases {
			set(n.NodeID)
		}
	}
	h.mu.Unlock()
	if err := h.tokens.writeFile(issued); err != nil {
		writeError(w, 500, "could not save device grouping")
		return
	}
	h.mu.Lock()
	h.tokens.issued = issued
	h.publishEventLocked(protocol.ClusterEvent{Type: "node.group", NodeID: req.NodeID})
	h.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}
