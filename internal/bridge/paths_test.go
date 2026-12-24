package bridge

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"testing"
	"time"

	"banyan/internal/config"
)

func TestIPv6CandidateUsesPinnedInnerSession(t *testing.T) {
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 not available: %v", err)
	}
	defer ln.Close()
	server := config.Defaults()
	server.DataDir = t.TempDir()
	endpoint, err := NewEndpoint(server)
	if err != nil {
		t.Fatal(err)
	}
	endpoint.Start(server, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if Path(r) != "direct" || PeerPin(r.TLS) == "" {
			t.Error("missing authenticated direct route")
		}
		w.WriteHeader(http.StatusNoContent)
	}), nil)
	defer endpoint.Stop()
	httpd := &http.Server{Handler: endpoint}
	go httpd.Serve(ln)
	defer httpd.Close()
	cfg := config.Defaults()
	cfg.HubURL = "http://192.0.2.1:1"
	cfg.DataDir = t.TempDir()
	device, err := LoadIdentity(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, pin := range []string{device.Pin, endpoint.Pin()} {
		cfg.HubPin = pin
		raw, err := directAt(ctx, cfg, ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		conn, err := authenticate(ctx, cfg, device, raw, "")
		if pin != endpoint.Pin() {
			if err == nil {
				conn.Close()
				t.Fatal("wrong public key accepted")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		req, _ := http.NewRequest("GET", cfg.HubURL+"/test", nil)
		if err = req.Write(conn); err != nil {
			t.Fatal(err)
		}
		res, err := http.ReadResponse(bufio.NewReader(conn), req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNoContent {
			t.Fatal(res.Status)
		}
	}
}

func TestMultiInterfacePathCandidates(t *testing.T) {
	var interfaces []netip.Prefix
	for _, s := range []string{"192.168.3.9/24", "10.8.0.2/16", "2001:db8:1::3/64", "fd12:1234::10/64"} {
		interfaces = append(interfaces, netip.MustParsePrefix(s))
	}
	got := advertised("0.0.0.0:7788", interfaces)
	if !slices.Equal(got, []string{"192.168.3.9:7788", "10.8.0.2:7788", "[2001:db8:1::3]:7788", "[fd12:1234::10]:7788"}) {
		t.Fatal(got)
	}
	if a := advertised("10.8.0.2:7788", interfaces); len(a) != 1 || a[0] != "10.8.0.2:7788" {
		t.Fatal(a)
	}
	if len(advertised("127.0.0.1:7788", interfaces)) != 0 {
		t.Fatal("loopback listener exposed")
	}
	list := []string{"[2001:db8:7::1]:7788", "10.8.1.5:7788", "192.168.3.10:7788", "10.8.1.5:7788", "127.0.0.1:80", "10.8.0.2:7788", "192.168.55.18:9911", "[fe80::1%eth0]:8080", "[fd12:1234::11]:7788", "bogus", "[::ffff:192.168.3.12]:7788", "[::1]:1"}
	ordered := candidates(list, interfaces)
	if len(ordered) != 4 || ordered[0].addr != list[1] || ordered[1].addr != list[2] || ordered[2].addr != list[8] || ordered[3].addr != list[0] || ordered[3].delay <= 0 {
		t.Fatalf("bad candidate priority: %+v", ordered)
	}
	if len(candidates(list, interfaces[:1])) != 1 {
		t.Fatal("used unavailable IPv6 or unrelated private network")
	}
	if len(candidates(list, nil)) != 0 {
		t.Fatal("no interface but candidates produced")
	}
}

func TestCandidateRaceContinuesPastStalledConnections(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	a, b := net.Pipe()
	defer b.Close()
	stopped := make(chan struct{})
	winner, err := raceCandidates(ctx, []candidate{{"stalled", 0}, {"reject", 0}, {"ok", 10 * time.Millisecond}}, func(ctx context.Context, target string) (net.Conn, error) {
		switch target {
		case "stalled":
			<-ctx.Done()
			close(stopped)
			return nil, ctx.Err()
		case "reject":
			return nil, errors.New("wrong fingerprint")
		default:
			return a, nil
		}
	})
	if err != nil || winner != a {
		t.Fatalf("winner %v %v", winner, err)
	}
	defer winner.Close()
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("loser leaked")
	}
}
