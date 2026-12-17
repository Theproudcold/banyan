package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
	"banyan/internal/ws"
)

func TestLegacyHubHandshakeThenRevocation(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		c, err := ws.Upgrade(rw, r)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(4 * time.Second))
		var registration protocol.Envelope
		data, err := c.ReadText()
		if err != nil || json.Unmarshal(data, &registration) != nil || registration.Type != protocol.Register {
			t.Errorf("registration: %v", err)
			return
		}
		// An old Hub has no negotiation fields in its reply.
		if err := c.WriteText([]byte(`{"type":"register_ack","node_id":"legacy","payload":{"global_paused":false}}`)); err != nil {
			t.Error(err)
			return
		}
		for {
			var msg protocol.Envelope
			raw, err := c.ReadText()
			if err != nil || json.Unmarshal(raw, &msg) != nil {
				t.Errorf("expected legacy text: %v", err)
				return
			}
			if msg.Type == protocol.Heartbeat {
				break
			}
		}
		if err := c.WriteCloseCode(ws.CloseRevoked); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	cfg := config.Defaults()
	cfg.HubURL, cfg.Token, cfg.NodeID = server.URL, "test-token", "legacy"
	cfg.DataDir, cfg.WorkspaceRoot, cfg.HeartbeatIntervalMS = t.TempDir(), t.TempDir(), 50
	w, err := New(cfg, WithCapabilityProbes(
		func(context.Context, string, []string, map[string]string) (string, error) { return "test", nil },
		func(context.Context) protocol.DeviceCapabilities { return protocol.DeviceCapabilities{} },
	))
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = w.Run(ctx) }()
	defer func() { stop(); <-done }()
	await(t, "explicit revocation stops reconnect", func() bool { return w.ConnectionStatus().Stopped })
	s := w.ConnectionStatus()
	if s.Connected || s.LastReason == "" || !s.NextRetry.IsZero() || attempts.Load() != 1 {
		t.Fatalf("unexpected reconnect status: %+v", s)
	}
}

func TestReconnectPolicy(t *testing.T) {
	for _, tc := range []struct {
		err    error
		lo, hi time.Duration
	}{
		{io.EOF, time.Second / 2, time.Second},
		{&ws.HandshakeError{Status: 429, RetryAfter: time.Minute}, time.Minute, 61 * time.Second},
		{&ws.HandshakeError{Status: 503, RetryAfter: time.Hour}, time.Hour, time.Hour + time.Second},
		{&ws.HandshakeError{Status: 401}, time.Minute, 61 * time.Second},
		{&ws.CloseError{Code: ws.CloseRevoked}, 0, 0},
		{&ws.CloseError{Code: ws.CloseReplaced}, 0, 0},
		{&ws.CloseError{Code: ws.CloseMaintenance}, time.Second / 2, time.Second},
	} {
		reason, d := reconnectPolicy(fmt.Errorf("session: %w", tc.err), time.Second)
		if reason == "" || d < tc.lo || d > tc.hi {
			t.Fatalf("policy for %v: %q %v", tc.err, reason, d)
		}
	}
}
