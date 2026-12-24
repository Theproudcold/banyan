package bridge

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"banyan/internal/config"
)

func TestRegionRaceDoesNotWaitForStalledTier(t *testing.T) {
	for _, p := range []int{0, 1} {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		fast, remote := net.Pipe()
		stalled := make(chan struct{})
		closed := make(chan struct{})
		got, err := raceRegions(ctx, []config.BridgeRegion{{Name: "blackhole", Addr: "slow"}, {Name: "healthy", Addr: "fast", Priority: p}}, func(ctx context.Context, addr string) (net.Conn, error) {
			if addr == "fast" {
				select {
				case <-stalled:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return fast, nil
			}
			close(stalled)
			<-ctx.Done()
			close(closed)
			return nil, ctx.Err()
		})
		if err != nil || got != fast {
			t.Fatalf("tier %d: %v", p, err)
		}
		select {
		case <-closed:
		case <-time.After(time.Second):
			t.Fatal("losing handshake not cancelled")
		}
		fast.Close()
		remote.Close()
		cancel()
	}
}
func TestRegionRaceReturnsFailures(t *testing.T) {
	bad := errors.New("unavailable")
	_, err := raceRegions(t.Context(), []config.BridgeRegion{{Name: "a"}, {Name: "b", Priority: 1}}, func(context.Context, string) (net.Conn, error) { return nil, bad })
	if !errors.Is(err, bad) {
		t.Fatal(err)
	}
}

func TestDialWithFallbackStaggersAndCancelsLoser(t *testing.T) {
	regions := []config.BridgeRegion{{Name: "r1", Addr: "relay-1"}}

	t.Run("staggered relay beats slow direct", func(t *testing.T) {
		relayConn, relayPeer := net.Pipe()
		defer relayConn.Close()
		defer relayPeer.Close()
		directCancelled := make(chan struct{})
		start := time.Now()
		got, err := dialWithFallback(t.Context(), regions, func(ctx context.Context, addr string) (net.Conn, error) {
			if addr == "" {
				<-ctx.Done()
				close(directCancelled)
				return nil, ctx.Err()
			}
			return relayConn, nil
		})
		if err != nil || got != relayConn {
			t.Fatalf("got (%v, %v), want relay conn", got, err)
		}
		if elapsed := time.Since(start); elapsed < 200*time.Millisecond || elapsed > 1200*time.Millisecond {
			t.Fatalf("expected staggered relay win around 250ms, got %v", elapsed)
		}
		select {
		case <-directCancelled:
		case <-time.After(time.Second):
			t.Fatal("losing direct dial was not cancelled")
		}
	})

	t.Run("fast direct skips relay", func(t *testing.T) {
		directConn, directPeer := net.Pipe()
		defer directConn.Close()
		defer directPeer.Close()
		relayCalled := false
		got, err := dialWithFallback(t.Context(), regions, func(_ context.Context, addr string) (net.Conn, error) {
			if addr != "" {
				relayCalled = true
				return nil, errors.New("should not dial relay")
			}
			return directConn, nil
		})
		if err != nil || got != directConn || relayCalled {
			t.Fatalf("got (%v, %v), relayCalled=%v", got, err, relayCalled)
		}
	})

	t.Run("early direct failure triggers relay immediately", func(t *testing.T) {
		relayConn, relayPeer := net.Pipe()
		defer relayConn.Close()
		defer relayPeer.Close()
		start := time.Now()
		got, err := dialWithFallback(t.Context(), regions, func(_ context.Context, addr string) (net.Conn, error) {
			if addr == "" {
				return nil, errors.New("connection refused")
			}
			return relayConn, nil
		})
		if err != nil || got != relayConn {
			t.Fatalf("got (%v, %v)", got, err)
		}
		if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
			t.Fatalf("expected immediate relay fallback, took %v", elapsed)
		}
	})
}
