package bridge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"banyan/internal/config"
)

func TestPunchPaths(t *testing.T) {
	for _, test := range []struct {
		name                                          string
		blockUDP, unknown, disableHost, disableClient bool
		nat, blockPeer                                bool
		want                                          string
	}{
		{name: "automatic", want: "p2p"},
		{name: "two port-restricted NATs", nat: true, want: "p2p"},
		{name: "peer UDP blocked", nat: true, blockPeer: true, want: "bridge"},
		{name: "UDP blocked", blockUDP: true, want: "bridge"},
		{name: "unpaired key", unknown: true, want: "bridge"},
		{name: "TCP only Hub", disableHost: true, want: "bridge"},
		{name: "TCP only device", disableClient: true, want: "bridge"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := config.Defaults()
			server.DataDir = t.TempDir()
			server.DisablePunch = test.disableHost
			id, err := LoadIdentity(server.DataDir)
			if err != nil {
				t.Fatal(err)
			}
			fixture := httptest.NewTLSServer(http.NotFoundHandler())
			cert := fixture.TLS.Certificates[0]
			fixture.Close()
			server.BridgeCA = filepath.Join(server.DataDir, "ca.pem")
			if err = os.WriteFile(server.BridgeCA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0600); err != nil {
				t.Fatal(err)
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			server.BridgeAddr = ln.Addr().String()
			relay, err := NewRelay([]string{id.Pin}, 16, 16, 4)
			if err != nil {
				t.Fatal(err)
			}
			if err = relay.EnablePunch(ln); err != nil {
				t.Fatal(err)
			}
			if test.blockUDP {
				relay.punch.socket.Close()
			}
			if test.nat {
				simulateNAT(t, relay.punch, test.blockPeer)
			}
			ctx, stop := context.WithCancel(t.Context())
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				if err := relay.Serve(ctx, ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}); err != nil {
					t.Error(err)
				}
			}()
			defer func() { stop(); <-stopped }()
			client := server
			client.DisablePunch = test.disableClient
			client.DataDir = t.TempDir()
			client.HubURL = "http://127.0.0.1:1"
			client.HubPin = id.Pin
			device, err := LoadIdentity(client.DataDir)
			if err != nil {
				t.Fatal(err)
			}
			endpoint, err := NewEndpoint(server)
			if err != nil {
				t.Fatal(err)
			}
			endpoint.Start(server, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if PeerPin(r.TLS) != device.Pin {
					t.Error("lost device identity")
				}
				w.Header().Set("X-Path", Path(r))
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = w.Write(data)
			}), func(pin string) bool { return !test.unknown && pin == device.Pin })
			defer endpoint.Stop()
			if !test.nat {
				report := Diagnose(t.Context(), client)
				if len(report.STUN) != 0 {
					t.Fatal("default probe contacted STUN")
				}
				switch {
				case test.blockUDP:
					if report.UDP || report.Failure != "udp_timeout" {
						t.Fatalf("blocked UDP: %+v", report)
					}
				case test.unknown:
					if report.Failure != "unpaired" || report.Mapped.IsValid() {
						t.Fatalf("unpaired probe: %+v", report)
					}
				case test.disableHost:
					if report.Failure != "not_negotiated" {
						t.Fatalf("host disabled: %+v", report)
					}
				case test.disableClient:
					if report.Failure != "disabled" {
						t.Fatalf("client disabled: %+v", report)
					}
				default:
					if !report.UDP || report.Failure != "" || report.MappingKind() != "unchanged" || report.UDPMillis == 0 || report.HubSelf {
						t.Fatalf("client diagnosis: %+v", report)
					}
					self := Diagnose(t.Context(), server)
					for _, trace := range []*PunchTrace{self.Trace, self.PeerTrace, report.Trace, report.PeerTrace} {
						if trace == nil || !trace.MappingOK || trace.DiscoverySent == 0 || trace.Sent == 0 || trace.Received == 0 || !trace.QUICOK {
							t.Fatalf("missing diagnostic events: %+v", trace)
						}
					}
					if !self.HubSelf || self.Failure != "" || !self.SameExit {
						t.Fatalf("hub diagnosis: %+v", self)
					}
				}
			}
			dial, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			conn, err := Dial(dial, client)
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if test.want == "p2p" {
				// With the entire relay offline, business traffic must still flow.
				stop()
				<-stopped
			}
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			payload := bytes.Repeat([]byte("banyan"), 256<<10)
			req, _ := http.NewRequest("POST", client.HubURL+"/echo", bytes.NewReader(payload))
			if err = req.Write(conn); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || !bytes.Equal(body, payload) || resp.Header.Get("X-Path") != test.want {
				t.Fatalf("path=%q want=%q bytes=%d err=%v", resp.Header.Get("X-Path"), test.want, len(body), err)
			}
		})
	}
}

// simulateNAT puts a different mapped port in front of each endpoint.
// Packets arriving at either mapped port from the other peer are dropped
// until that endpoint has sent to the peer's mapped port itself.
func simulateNAT(t *testing.T, r *rendezvous, blockPeer bool) {
	t.Helper()
	listen := func() *net.UDPConn {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	front := r.socket
	r.socket = listen()
	backend := r.socket.LocalAddr().(*net.UDPAddr).AddrPort()
	public := [2]*net.UDPConn{listen(), listen()}
	var private [2]netip.AddrPort
	var opened [2]bool
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i, sock := range []*net.UDPConn{public[0], public[1], front} {
		wg.Go(func() {
			var buf [65536]byte
			for {
				n, src, err := sock.ReadFromUDPAddrPort(buf[:])
				if err != nil {
					return
				}
				mu.Lock()
				switch {
				case sock == front:
					for j, addr := range private {
						if !addr.IsValid() || addr == src {
							private[j] = src
							_, _ = public[j].WriteToUDPAddrPort(buf[:n], backend)
							break
						}
					}
				case src == backend:
					_, _ = front.WriteToUDPAddrPort(buf[:n], private[i])
				case src == private[1-i]:
					opened[1-i] = true
					if opened[i] && !blockPeer {
						_, _ = public[1-i].WriteToUDPAddrPort(buf[:n], private[i])
					}
				}
				mu.Unlock()
			}
		})
	}
	t.Cleanup(func() {
		front.Close()
		public[0].Close()
		public[1].Close()
		wg.Wait()
		if !opened[0] || !opened[1] {
			t.Errorf("missing outbound NAT probes: %v", opened)
		}
	})
}

func TestMappingObservations(t *testing.T) {
	d := Diagnostic{Local: netip.MustParseAddrPort("192.168.1.18:5678")}
	if d.MappingKind() != "unknown" {
		t.Fatal("missing observation was classified")
	}
	d.Mapped = netip.MustParseAddrPort("192.0.2.1:5678")
	if d.MappingKind() != "port_preserved" {
		t.Fatal("expected preserved port")
	}
	d.Mapped = netip.MustParseAddrPort("192.0.2.1:1234")
	if d.MappingKind() != "port_changed" {
		t.Fatal("expected changed port")
	}
	d.OtherMapping = d.Mapped
	if d.MappingKind() != "stable" {
		t.Fatal("expected matching observations")
	}
	d.OtherMapping = netip.MustParseAddrPort("192.0.2.1:2345")
	if d.MappingKind() != "varies" {
		t.Fatal("expected different observations")
	}
}

func TestRendezvousBindsTicketsToTCPPair(t *testing.T) {
	r := &rendezvous{slots: make(map[ticket]*registration)}
	a := netip.MustParseAddrPort("192.0.2.1:10001")
	b := netip.MustParseAddrPort("192.0.2.2:10002")
	first, second, release := r.pair(net.TCPAddrFromAddrPort(a), net.TCPAddrFromAddrPort(b))
	x, y := ticket(first[1:]), ticket(second[1:])
	if r.observe(x, b).IsValid() || r.observe(y, b).IsValid() || r.observe(ticket{}, a).IsValid() {
		t.Fatal("unauthorized mapping")
	}
	if r.observe(x, a) != b || r.observe(y, b) != a {
		t.Fatal("missing mapping")
	}
	if r.observe(x, netip.AddrPortFrom(a.Addr(), 20000)).IsValid() {
		t.Fatal("port changed after registration")
	}
	r.slots[x].expires = time.Now().Add(-time.Second)
	if r.observe(x, a).IsValid() {
		t.Fatal("expired ticket")
	}
	release()
	if len(r.slots) != 0 || r.observe(y, b).IsValid() {
		t.Fatal("released ticket")
	}
}
