package hub

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"

	"banyan/internal/atomicfile"
	"banyan/internal/protocol"
)

type maintenance struct {
	path   string
	Global bool            `json:"global"`
	Nodes  map[string]bool `json:"nodes"`
}

func openMaintenance(dir string) (maintenance, error) {
	m := maintenance{path: filepath.Join(dir, "maintenance.json"), Nodes: make(map[string]bool)}
	raw, err := os.ReadFile(m.path)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return m, err
	}
	if err = json.Unmarshal(raw, &m); err != nil || m.Nodes == nil {
		return m, errors.New("invalid maintenance state")
	}
	return m, nil
}

func (h *Hub) annotateMaintenance(n protocol.NodeInfo) protocol.NodeInfo {
	n.NodeDrain = h.maintenance.Nodes[n.NodeID]
	n.Draining = n.NodeDrain || h.maintenance.Global || h.restarting
	n.Drained = n.Draining && len(h.inflight[n.NodeID]) == 0 && n.Metrics.ActiveJobs == 0
	return n
}

// ReserveRestart closes admission under the same lock as dispatch, without
// changing the persisted maintenance policy. Call undo only on failed restart.
func (h *Hub) ReserveRestart() (undo func(), ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.restarting || len(h.inflight) > 0 || len(h.pendingDispatch) > 0 || len(h.pendingAuto) > 0 {
		return nil, false
	}
	for _, n := range h.nodes {
		if n.Online && n.Metrics.ActiveJobs > 0 {
			return nil, false
		}
	}
	h.restarting = true
	return func() { h.mu.Lock(); h.restarting = false; h.mu.Unlock() }, true
}

// Drain stops admission, including explicitly targeted dispatches. Inflight
// requests remain reserved and may complete registration replay as usual.
func (h *Hub) SetDrain(id string, enable bool) error {
	h.pauseMu.Lock()
	defer h.pauseMu.Unlock()
	h.mu.Lock()
	next := h.maintenance
	next.Nodes = maps.Clone(next.Nodes)
	if id == "" {
		next.Global = enable
	} else {
		if _, exists := h.nodes[id]; !exists && !next.Nodes[id] {
			h.mu.Unlock()
			return errUnknownNode
		}
		if enable {
			next.Nodes[id] = true
		} else {
			delete(next.Nodes, id)
		}
	}
	h.mu.Unlock()
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err = atomicfile.WritePrivate(next.path, data); err != nil {
		return err
	}
	h.mu.Lock()
	h.maintenance = next
	h.publishEventLocked(protocol.ClusterEvent{Type: "node.maintenance", NodeID: id})
	h.mu.Unlock()
	return nil
}

// Emergency stop is explicit and remains separate from pause and drain.
func (h *Hub) emergency(id string) error {
	var err error
	if id == "" {
		err = h.SetGlobalPaused(true)
	} else {
		err = h.SetNodePaused(id, true)
	}
	if err != nil {
		return err
	}
	h.mu.Lock()
	var ids []string
	for node, jobs := range h.inflight {
		if id == "" || id == node {
			ids = append(ids, slices.Collect(maps.Keys(jobs))...)
		}
	}
	h.mu.Unlock()
	var errs []error
	for _, job := range ids {
		if _, _, e := h.cancel(job); e != nil {
			errs = append(errs, e)
		}
	}
	return errors.Join(errs...)
}

func (h *Hub) serveMaintenance(w http.ResponseWriter, r *http.Request) {
	var in struct {
		NodeID string `json:"node_id"`
		Action string `json:"action"`
	}
	if readJSON(w, r, &in) != nil {
		writeError(w, 400, "invalid maintenance request")
		return
	}
	var err error
	switch in.Action {
	case "drain", "resume":
		err = h.SetDrain(in.NodeID, in.Action == "drain")
	case "stop":
		err = h.emergency(in.NodeID)
	default:
		writeError(w, 400, "expected drain, resume or stop")
		return
	}
	if errors.Is(err, errUnknownNode) {
		writeError(w, 404, err.Error())
		return
	}
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, h.Status())
}
