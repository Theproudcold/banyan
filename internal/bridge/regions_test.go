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
