package worker

import (
	"context"
	"net/http"
	"time"

	"banyan/internal/bridge"
	"banyan/internal/protocol"
	"banyan/internal/transport"
	"banyan/internal/ws"
)

// The Hub refreshes its address offer on heartbeats while the worker is
// relayed. Re-read the local interfaces and DNS on every attempt. No probe
// can send a task or register a second worker.
func (w *Worker) improvePath(ctx context.Context, current *ws.PathConn, link *transport.Link, offers <-chan protocol.PathOffer, session string) {
	for {
		select {
		case <-ctx.Done():
			return
		case offer := <-offers:
			if offer.Session != session || current.Switched() {
				return
			}
			failure := w.tryPath(ctx, current, offer)
			if failure == "" || ctx.Err() != nil {
				return
			}
			_ = w.send(link, protocol.PathFailure, "", failure)
		}
	}
}

func (w *Worker) tryPath(parent context.Context, current *ws.PathConn, offer protocol.PathOffer) string {
	ctx, cancel := context.WithTimeout(parent, 12*time.Second)
	defer cancel()
	cfg := w.runtimeConfig().cfg
	raw, reason, err := bridge.BetterPath(ctx, cfg, offer)
	if err != nil {
		return reason
	}
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+cfg.Token)
	headers.Set(ws.PathHeader, offer.Session)
	next, err := ws.DialSecure(ctx, raw, headers)
	if err != nil {
		return "handover"
	}
	if err = current.Promote(ctx, next); err != nil {
		next.Close()
		return "handover"
	}
	return ""
}
