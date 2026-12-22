package hub

import (
	"net/netip"
	"slices"
	"strings"

	"banyan/internal/protocol"
)

type physicalKey struct {
	id, host, os, arch string
	addr               netip.Addr
}

func registrationKey(n protocol.NodeInfo) (physicalKey, bool) {
	// For multi-homed machines the operator can assign the same stable label to each registration.
	if id := strings.TrimSpace(n.Labels["device_id"]); id != "" {
		return physicalKey{id: id}, true
	}
	addr, err := netip.ParseAddr(n.RemoteAddr)
	if err != nil || !addr.Unmap().IsPrivate() || (n.Network.Path != "" && n.Network.Path != "lan") {
		return physicalKey{}, false
	}
	host := n.Name
	if n.Env != nil && n.Env.Hostname != "" {
		host = n.Env.Hostname
	}
	key := physicalKey{host: strings.ToLower(strings.TrimSpace(host)), os: n.OS, arch: n.Arch, addr: addr.Unmap()}
	return key, key.host != "" && key.os != "" && key.arch != ""
}

// Aggregate only resource limits. Never borrow another registration's permissions or tools.
func deviceLoad(nodes []protocol.NodeInfo, gui bool) []protocol.NodeInfo {
	groups := map[physicalKey][]int{}
	for i, n := range nodes {
		if key, ok := registrationKey(n); ok {
			groups[key] = append(groups[key], i)
		}
	}
	var out []protocol.NodeInfo
	for _, group := range groups {
		if len(group) < 2 {
			continue
		}
		if out == nil {
			out = slices.Clone(nodes)
		}
		var jobs, limit, busy int
		var cpu float64
		var free, used uint64
		for _, i := range group {
			n := nodes[i]
			jobs += n.Metrics.ActiveJobs
			if n.Metrics.GUIBusy {
				busy++
			}
			if !n.Online {
				continue
			}
			if n.MaxConcurrentJobs > 0 && (limit == 0 || n.MaxConcurrentJobs < limit) {
				limit = n.MaxConcurrentJobs
			}
			cpu = max(cpu, n.Metrics.CPUPercent)
			used = max(used, n.Metrics.MemUsedMB)
			if n.Metrics.MemFreeMB > 0 && (free == 0 || n.Metrics.MemFreeMB < free) {
				free = n.Metrics.MemFreeMB
			}
		}
		for _, i := range group {
			n := &out[i]
			n.Metrics.ActiveJobs, n.MaxConcurrentJobs = jobs, limit
			n.Metrics.CPUPercent, n.Metrics.MemUsedMB, n.Metrics.MemFreeMB = cpu, used, free
			if gui && busy > 0 && (!n.Metrics.GUIBusy || busy > 1) {
				n.PeerGUIBusy = true
			}
		}
	}
	if out == nil {
		return nodes
	}
	return out
}
