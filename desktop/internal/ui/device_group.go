package ui

import (
	"net/netip"
	"strings"

	"banyan/desktop/internal/host"
	"banyan/desktop/internal/state"
	"banyan/internal/protocol"
)

// Verified keys take precedence. Use the LAN heuristic only between legacy
// registrations, never to merge a legacy or differently bound identity.
type deviceKey struct {
	primary        string
	pin            string
	addr           netip.Addr
	name, os, arch string
}

func lanDeviceKey(n *state.Node) (deviceKey, bool) {
	if n.Group.PrimaryID != "" {
		return deviceKey{primary: n.Group.PrimaryID}, true
	}
	if n.HardwareChanged {
		return deviceKey{}, false
	}
	if n.DeviceFingerprint != "" {
		return deviceKey{pin: n.DeviceFingerprint}, true
	}
	if n.Network.Path != "" && n.Network.Path != "lan" {
		return deviceKey{}, false
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(n.RemoteAddr))
	if err != nil || !addr.Unmap().IsPrivate() {
		return deviceKey{}, false
	}
	normalize := func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
	key := deviceKey{addr: addr.Unmap(), name: normalize(n.Name), os: normalize(n.OS), arch: normalize(n.Arch)}
	return key, key.name != "" && key.os != "" && key.arch != ""
}

func localRegistration(snap state.AppSnapshot, n *state.Node) bool {
	return n.ID == snap.Runtime.NodeID && (snap.Prefs.Mode == host.Worker ||
		snap.Prefs.Mode == host.Host && snap.Runtime.WorkerRunning)
}

// Keep the preferred registration first without changing Hub order between
// devices. Never combine capabilities or permissions across registrations.
func preferRegistration(snap state.AppSnapshot, a, b *state.Node) bool {
	if a.Group.PrimaryID != "" {
		return a.ID == a.Group.PrimaryID
	}
	if a.Online != b.Online {
		return a.Online
	}
	eligible := func(n *state.Node) bool { return acceptingTasks(*n) && canDispatchTo(snap, n.ID) }
	if eligible(a) != eligible(b) {
		return eligible(a)
	}
	if localRegistration(snap, a) != localRegistration(snap, b) {
		return localRegistration(snap, a)
	}
	if (a.Role == protocol.Runner) != (b.Role == protocol.Runner) {
		return a.Role == protocol.Runner
	}
	if strings.EqualFold(a.ID, a.Name) != strings.EqualFold(b.ID, b.Name) {
		return !strings.EqualFold(a.ID, a.Name)
	}
	return a.ID < b.ID
}

func deviceGroups(snap state.AppSnapshot) [][]*state.Node {
	groups := make([][]*state.Node, 0, len(snap.Nodes))
	byHost := make(map[deviceKey]int)
	managed := make(map[string]bool)
	for _, h := range snap.SSHHosts {
		managed[h.Config.ID] = true
	}
	for i := range snap.Nodes {
		n := &snap.Nodes[i]
		if key, ok := lanDeviceKey(n); ok && !managed[n.ID] {
			if idx, found := byHost[key]; found {
				group := groups[idx]
				if preferRegistration(snap, n, group[0]) {
					group[0], n = n, group[0]
				}
				groups[idx] = append(group, n)
				continue
			}
			byHost[key] = len(groups)
		}
		groups = append(groups, []*state.Node{n})
	}
	return groups
}
