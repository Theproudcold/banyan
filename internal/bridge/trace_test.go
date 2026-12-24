package bridge

import (
	"context"
	"github.com/pion/stun/v3"
	"net"
	"net/netip"
	"testing"
	"time"
)

func loopSocket(t *testing.T) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestSTUNObservations(t *testing.T) {
	socket := loopSocket(t)
	servers := []*net.UDPConn{loopSocket(t), loopSocket(t)}
	targets := make([]netip.AddrPort, len(servers))
	results := make([]STUNResult, len(servers))
	for i, s := range servers {
		targets[i] = s.LocalAddr().(*net.UDPAddr).AddrPort()
		results[i].Independent = true
		go func() {
			var buf [1024]byte
			n, peer, err := s.ReadFromUDPAddrPort(buf[:])
			if err != nil {
				return
			}
			req := &stun.Message{Raw: buf[:n]}
			if req.Decode() != nil || req.Type != stun.BindingRequest || peer.Port() != socket.LocalAddr().(*net.UDPAddr).AddrPort().Port() {
				return
			}
			// Ignore responses with an unrelated transaction ID or source socket.
			wrong := &stun.XORMappedAddress{IP: net.IPv4(192, 0, 2, 2), Port: 9999}
			bad := stun.MustBuild(stun.TransactionID, stun.BindingSuccess, wrong)
			_, _ = s.WriteToUDPAddrPort(bad.Raw, peer)
			tx := stun.NewTransactionIDSetter(req.TransactionID)
			forged := stun.MustBuild(tx, stun.BindingSuccess, wrong)
			_, _ = servers[1-i].WriteToUDPAddrPort(forged.Raw, peer)
			good := stun.MustBuild(tx, stun.BindingSuccess, &stun.XORMappedAddress{IP: net.IPv4(192, 0, 2, 2), Port: 5000 + i})
			_, _ = s.WriteToUDPAddrPort(good.Raw, peer)
		}()
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	measureSTUN(ctx, socket, targets, results)
	for i, r := range results {
		if r.Mapped.Port() != uint16(5000+i) || r.Sent == 0 || r.Failure != "" {
			t.Fatalf("STUN result %+v", r)
		}
	}
	d := Diagnostic{Local: socket.LocalAddr().(*net.UDPAddr).AddrPort(), STUN: results}
	if d.MappingKind() != "varies" {
		t.Fatal(d.MappingKind())
	}
	d.STUN[1].Independent = false
	if d.MappingKind() != "port_changed" {
		t.Fatal("same observer counted twice")
	}
}

func TestHairpinEvidence(t *testing.T) {
	d := Diagnostic{UDP: true, SameExit: true, Local: netip.MustParseAddrPort("192.168.0.4:5100"), Mapped: netip.MustParseAddrPort("192.0.2.7:32001")}
	if d.HairpinResult() != "unknown" {
		t.Fatal("old peer misclassified")
	}
	d.Trace = &PunchTrace{Sent: 6}
	d.PeerTrace = &PunchTrace{Sent: 5}
	if d.HairpinResult() != "no_reply" {
		t.Fatal("no replies")
	}
	d.Trace.Received = 2
	if d.HairpinResult() != "inbound_only" {
		t.Fatal("inbound")
	}
	d.PeerTrace.Received = 1
	if d.HairpinResult() != "both" {
		t.Fatal("bidirectional")
	}
	d.SameExit = false
	if d.HairpinResult() != "different_exit" {
		t.Fatal("unrelated networks")
	}
}

func TestProbeTraceIgnoresUnrelatedPackets(t *testing.T) {
	s, peer := loopSocket(t), loopSocket(t)
	dst := s.LocalAddr().(*net.UDPAddr).AddrPort()
	tag := []byte("abcdefghijklmnopqrstuvwx")
	pkt := append([]byte{0, 1}, tag...)
	for _, b := range [][]byte{[]byte("unrelated"), append([]byte{0, 1}, make([]byte, 24)...), pkt, pkt} {
		_, _ = peer.WriteToUDPAddrPort(b, dst)
	}
	var trace PunchTrace
	probePair{send: tag, expect: tag}.exchange(t.Context(), s, peer.LocalAddr().(*net.UDPAddr).AddrPort(), &trace)
	if trace.Received != 1 || trace.Sent == 0 || trace.SourceChanged {
		t.Fatalf("%+v", trace)
	}
}

func TestTunnelHints(t *testing.T) {
	if !tunnelLike(net.Interface{Name: "Mihomo"}) || !tunnelLike(net.Interface{Name: "Wintun Userspace Tunnel"}) || tunnelLike(net.Interface{Name: "Ethernet"}) {
		t.Fatal("interface hint")
	}
	if publicAddress(netip.MustParseAddr("198.18.0.1")) || publicAddress(netip.MustParseAddr("192.168.1.1")) {
		t.Fatal("not a public STUN destination")
	}
}
