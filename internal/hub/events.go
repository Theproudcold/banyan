package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"banyan/internal/protocol"
)

const eventKeepalive = 15 * time.Second

// publishEventLocked delivers events without holding up workers or dispatch.
func (hub *Hub) publishEventLocked(event protocol.ClusterEvent) {
	event.Timestamp = hub.now().UTC()
	for subscriber := range hub.events {
		select {
		case subscriber <- event:
		default:
		}
	}
}

func (hub *Hub) applyNodeUpdateLocked(node *protocol.NodeInfo, update protocol.NodeUpdatePayload) {
	if update.CapabilityRev < node.CapabilityRev {
		return
	}
	advanced := update.CapabilityRev > node.CapabilityRev
	node.Capabilities, node.Agents, node.Env = update.Capabilities, update.Agents, update.Env
	node.CapabilityRev = update.CapabilityRev
	if advanced {
		hub.publishEventLocked(protocol.ClusterEvent{
			Type: "node.capabilities_changed", NodeID: node.NodeID, CapabilityRev: node.CapabilityRev,
		})
	}
}

func (hub *Hub) serveEvents(w http.ResponseWriter, r *http.Request) {
	subscriber := make(chan protocol.ClusterEvent, 64)
	hub.mu.Lock()
	paused, closed := hub.globalPaused, hub.closed
	if !closed {
		hub.events[subscriber] = struct{}{}
	}
	hub.mu.Unlock()
	defer func() {
		hub.mu.Lock()
		delete(hub.events, subscriber)
		hub.mu.Unlock()
	}()

	stream := newEventStream(w)
	ready := struct {
		GlobalPaused bool `json:"global_paused"`
	}{paused}
	if stream.event("ready", ready) != nil || closed {
		return
	}
	keepalive := time.NewTicker(eventKeepalive)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-hub.closedCh:
			return
		case event, ok := <-subscriber:
			if !ok || stream.event(event.Type, event) != nil {
				return
			}
		case <-keepalive.C:
			if stream(": keepalive\n\n") != nil {
				return
			}
		}
	}
}

type eventStream func(string) error

func newEventStream(w http.ResponseWriter) eventStream {
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	return func(frame string) error {
		// Idle streams have no deadline. Bound individual writes to slow clients.
		_ = controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
		defer controller.SetWriteDeadline(time.Time{})
		if _, err := fmt.Fprint(w, frame); err != nil {
			return err
		}
		return controller.Flush()
	}
}

func (stream eventStream) event(kind string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return stream("event: " + kind + "\ndata: " + string(data) + "\n\n")
}
