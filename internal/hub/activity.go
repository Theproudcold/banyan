package hub

import (
	"time"

	"banyan/internal/protocol"
)

// Use Hub receipt time. Worker clocks may be in a different time zone or skewed.
func (h *Hub) activityLocked(node string, active *protocol.JobActivity) {
	for id := range h.inflight[node] {
		var a protocol.ProcessActivity
		if active != nil {
			a = (*active)[id]
		}
		t := h.jobTelemetry[id]
		t.running, t.portReady = a.Running, a.Running && a.PortReady
		if a.Running && a.Progress > t.progress {
			t.progressAt = h.now().UTC()
		}
		t.progress = a.Progress
		h.jobTelemetry[id] = t
	}
}

func resolveCleared(w *watchdogState, now time.Time, detected map[watchdogKey]struct{}, recovered map[string]bool) {
	for key, alert := range w.alerts {
		if _, present := detected[key]; present || !alert.ResolvedAt.IsZero() || !recovered[alert.JobID] {
			continue
		}
		alert.ResolvedAt, alert.UpdatedAt = now, now
		w.alerts[key] = alert
		w.alertsDirty = true
	}
}
