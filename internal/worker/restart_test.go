package worker

import (
	"banyan/internal/protocol"
	"testing"
)

func TestRestartReservation(t *testing.T) {
	w := &Worker{active: map[string]activeJob{"busy": {}}, pending: map[string]protocol.JobResult{}}
	if _, ok := w.ReserveRestart(); ok {
		t.Fatal("active job ignored")
	}
	delete(w.active, "busy")
	undo, ok := w.ReserveRestart()
	if !ok {
		t.Fatal("idle worker rejected")
	}
	w.start(t.Context(), protocol.JobRequest{JobID: "late"})
	if len(w.active) > 0 || len(w.pending) != 1 {
		t.Fatal("job started during shutdown")
	}
	undo()
	if w.restarting {
		t.Fatal("reservation not released")
	}
	if _, ok := w.ReserveRestart(); ok {
		t.Fatal("pending result ignored")
	}
}
