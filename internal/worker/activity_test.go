package worker

import (
	"context"
	"net"
	"testing"
	"time"

	"banyan/internal/protocol"
)

func TestProcessObservation(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	if !localReady(context.Background(), port) {
		t.Fatal("service port not ready")
	}
	w := &Worker{active: map[string]activeJob{"a": {port: port}}, collect: func() protocol.NodeMetrics { return protocol.NodeMetrics{} }}
	stop := w.observeProcess("a", 0)
	deadline := time.Now().Add(3 * time.Second)
	for {
		sample := w.sample()
		if sample.Activity != nil && (*sample.Activity)["a"].PortReady {
			break
		}
		if time.Now().After(deadline) {
			stop()
			t.Fatal("missing service activity")
		}
		time.Sleep(time.Millisecond)
	}
	stop()
	if w.sample().Activity != nil {
		t.Fatal("stale health after process exit")
	}
}
