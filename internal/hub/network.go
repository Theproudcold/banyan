package hub

import (
	"context"
	"net/netip"
	"time"

	"banyan/internal/bridge"
	"banyan/internal/protocol"
	"banyan/internal/transport"
)

type cacheHint struct {
	head  string
	at    time.Time
	bytes int
}
type linkHistory struct {
	costs        map[string]jobCost
	reconnects   []time.Time
	repos        map[string]cacheHint
	hits, probes uint64
}

type jobCost struct {
	samples    int
	durationMS float64
	output     uint64
	last       time.Time
}

func (h *Hub) observeCostLocked(job protocol.JobRecord) {
	history := h.links[job.NodeID]
	if history == nil || job.Status != protocol.Succeeded || job.DurationMS <= 0 {
		return
	}
	if history.costs == nil {
		history.costs = make(map[string]jobCost)
	}
	v := history.costs[job.Request.Kind]
	now := h.now()
	ms := float64(min(job.DurationMS, 86400000))
	out := min(job.ReturnedBytes, 64<<20)
	if v.samples == 0 || now.Sub(v.last) > time.Hour {
		v = jobCost{durationMS: ms, output: out}
	} else {
		v.durationMS = (v.durationMS*3 + ms) / 4
		v.output = (v.output*3 + out) / 4
	}
	v.samples++
	v.last = now
	history.costs[job.Request.Kind] = v
}

// Only compare execution times after at least two eligible peers have
// repeated observations. Unknown peers use the mean rather than zero.
func (h *Hub) predictLocked(nodes []protocol.NodeInfo, s protocol.ScheduleSelector, kind string, gui bool) {
	if len(nodes) < 2 || kind == "" || s.Strategy == protocol.LeastLoaded {
		return
	}
	var sum float64
	var count int
	now := h.now()
	for i, n := range nodes {
		history := h.links[n.NodeID]
		if history == nil || ineligible(n, s, nodeRequiresGUI(n, s, gui)) != "" {
			continue
		}
		v := history.costs[kind]
		if v.samples < 3 || now.Sub(v.last) > time.Hour {
			continue
		}
		nodes[i].Network.EstimatedOutput = v.output
		nodes[i].Network.ExecutionMS = v.durationMS
		sum += v.durationMS
		count++
	}
	for i := range nodes {
		if count < 2 {
			nodes[i].Network.ExecutionMS = 0
			continue
		}
		if nodes[i].Network.ExecutionMS == 0 {
			nodes[i].Network.ExecutionMS = sum / float64(count)
		}
	}
}

func connectionPath(ctx context.Context, c workerCredential, addr string) string {
	if c.trusted {
		return "ssh"
	}
	if path := bridge.ContextPath(ctx); path == "bridge" || path == "p2p" {
		return path
	}
	if ip, err := netip.ParseAddr(addr); err == nil {
		ip = ip.Unmap()
		if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			return "lan"
		}
		if ip.Is6() {
			return "ipv6"
		}
	}
	return "direct"
}
func (h *Hub) recordConnectLocked(id string) {
	if h.links == nil {
		h.links = make(map[string]*linkHistory)
	}
	history := h.links[id]
	now := h.now()
	if history == nil {
		history = &linkHistory{repos: make(map[string]cacheHint)}
		h.links[id] = history
	} else {
		if !h.maintenance.Global && !h.maintenance.Nodes[id] {
			history.reconnects = append(history.reconnects, now)
			if len(history.reconnects) > 64 {
				history.reconnects = history.reconnects[1:]
			}
		}
	}
}

func (h *Hub) enrichLocked(n protocol.NodeInfo) protocol.NodeInfo {
	n = h.annotateMaintenance(n)
	n.Network.RTTMillis = min(max(0, n.Metrics.RTTMillis), 60000)
	if peer := h.workers[n.NodeID]; peer != nil {
		if l, ok := peer.out.(*transport.Link); ok {
			stats := l.Stats()
			n.TransportStats = &stats
			n.Network.ToWorker = stats.BytesPerSec
		}
	}
	if s := n.Metrics.TransportStats; s != nil {
		n.Network.ToHub = s.BytesPerSec
	}
	if history := h.links[n.NodeID]; history != nil {
		n.Network.CacheHits, n.Network.CacheProbes = history.hits, history.probes
		cutoff := h.now().Add(-10 * time.Minute)
		for _, when := range history.reconnects {
			if when.After(cutoff) {
				n.Network.Reconnects++
			}
		}
	}
	return n
}

func (h *Hub) rememberHEADLocked(id, repo, head string) {
	history := h.links[id]
	if history == nil || repo == "" || len(repo) > 256 || len(head) > 128 {
		return
	}
	entry, found := history.repos[repo]
	if !found && len(history.repos) >= 64 {
		var oldest string
		for k, v := range history.repos {
			if oldest == "" || v.at.Before(history.repos[oldest].at) {
				oldest = k
			}
		}
		delete(history.repos, oldest)
	}
	entry.head, entry.at = head, h.now()
	history.repos[repo] = entry
}
func (h *Hub) recordProbe(id, repo, head string, hit bool, bundle int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	history := h.links[id]
	if history == nil {
		return
	}
	history.probes++
	if hit {
		history.hits++
		h.rememberHEADLocked(id, repo, head)
	} else {
		h.rememberHEADLocked(id, repo, "")
		if entry, ok := history.repos[repo]; ok {
			entry.bytes = bundle * 3 / 4
			history.repos[repo] = entry
		}
	}
}

// Only use observed locality as a hint. The selected Worker is always
// probed before constructing the actual incremental bundle.
func (h *Hub) selectSnapshotNode(s protocol.ScheduleSelector, gui bool, base *protocol.SyncPayload, kind string) (protocol.NodeInfo, error) {
	if base == nil {
		return h.selectJobNode(s, gui)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.globalPaused {
		return protocol.NodeInfo{}, errPaused
	}
	nodes := h.schedulingNodes()
	estimate := 0
	for i, n := range nodes {
		if history := h.links[n.NodeID]; history != nil {
			hint, ok := history.repos[base.RepoID]
			if ok && h.now().Sub(hint.at) < 30*time.Minute {
				nodes[i].Network.Cached = hint.head != "" && hint.head == base.HEAD
				estimate = max(estimate, hint.bytes)
			}
		}
	}
	if s.InputBytes == 0 {
		if estimate == 0 {
			estimate = 8 << 20
		}
		s.InputBytes = uint64(estimate)
	}
	overlay := len(base.DiffPatch)
	for _, file := range base.Untracked {
		overlay += len(file.Data)
	}
	for i := range nodes {
		cost := uint64(overlay)
		if !nodes[i].Network.Cached {
			cost += min(s.InputBytes, 1<<40)
		}
		nodes[i].Network.EstimatedInput = cost
	}
	h.predictLocked(nodes, s, kind, gui)
	return selectNode(nodes, s, gui)
}

// Scores retain loadScore units. Add ten points per estimated second of
// network time. Explicit least_loaded and explicit targets keep their semantics.
func networkPenalty(n protocol.NodeInfo, s protocol.ScheduleSelector, gui bool) float64 {
	m := n.Network
	rate := uint64(20 << 20)
	switch m.Path {
	case "lan":
		rate = 80 << 20
	case "bridge":
		rate = 5 << 20
	case "ssh":
		rate = 10 << 20
	}
	in, out := s.InputBytes, s.OutputBytes
	if out == 0 {
		out = m.EstimatedOutput
	}
	if m.Cached || m.EstimatedInput != 0 {
		in = m.EstimatedInput
	}
	if stats := n.TransportStats; stats != nil {
		in = min(in, 1<<40) + uint64(max(0, stats.QueuedBytes))
	}
	seconds := func(size, bps uint64) float64 {
		if bps == 0 {
			bps = rate
		}
		return float64(size) / float64(max(bps, 1024))
	}
	trips := 1.0
	if gui {
		trips = 12
	}
	score := 10 * (seconds(in, m.ToWorker) + seconds(out, m.ToHub) + trips*m.RTTMillis/1000)
	// Bound the influence of long or atypical historical jobs.
	execution := min(300, m.ExecutionMS/100)
	return min(500, score) + execution + float64(min(10, m.Reconnects))*6
}
