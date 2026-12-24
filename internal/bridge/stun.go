package bridge

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/pion/stun/v3"
)

const (
	STUNCloudflare = "stun.cloudflare.com:3478"
	STUNGoogle     = "stun.l.google.com:19302"
)

type STUNResult struct {
	Server      string
	Mapped      netip.AddrPort
	Millis      int64
	Sent        int
	Failure     string
	Independent bool
}

func publicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !benchmark.Contains(ip) && !netip.MustParsePrefix("100.64.0.0/10").Contains(ip)
}

func publicMappings(parent context.Context, socket *net.UDPConn, relay netip.AddrPort) []STUNResult {
	servers := []string{STUNCloudflare, STUNGoogle}
	ctx, cancel := context.WithTimeout(parent, 1800*time.Millisecond)
	defer cancel()
	lookup, done := context.WithTimeout(ctx, 650*time.Millisecond)
	defer done()
	family := "ip4"
	if relay.Addr().Is6() {
		family = "ip6"
	}
	targets := make([]netip.AddrPort, len(servers))
	results := make([]STUNResult, len(servers))
	var wg sync.WaitGroup
	for i, name := range servers {
		wg.Go(func() {
			results[i].Server = name
			host, port, _ := net.SplitHostPort(name)
			number, _ := strconv.Atoi(port)
			ips, err := net.DefaultResolver.LookupNetIP(lookup, family, host)
			if err != nil || len(ips) == 0 {
				results[i].Failure = "dns"
				return
			}
			for _, ip := range ips {
				if publicAddress(ip) {
					targets[i] = netip.AddrPortFrom(ip.Unmap(), uint16(number))
					return
				}
			}
			results[i].Failure = "non_public"
		})
	}
	wg.Wait()
	used := map[netip.Addr]bool{relay.Addr(): true}
	for i, target := range targets {
		if !target.IsValid() {
			continue
		}
		results[i].Independent = !used[target.Addr()]
		used[target.Addr()] = true
	}
	measureSTUN(ctx, socket, targets, results)
	return results
}

// All Binding requests share the exact socket used for Bridge discovery
// and QUIC. Only accept a response from its intended address, with the
// matching 96-bit transaction ID and an XOR-MAPPED-ADDRESS.
func measureSTUN(ctx context.Context, socket *net.UDPConn, targets []netip.AddrPort, results []STUNResult) {
	defer socket.SetDeadline(time.Time{})
	requests := make([]*stun.Message, len(targets))
	start := time.Now()
	for i, target := range targets {
		if !target.IsValid() {
			continue
		}
		req, err := stun.Build(stun.TransactionID, stun.BindingRequest)
		if err != nil {
			results[i].Failure = "encode"
			continue
		}
		requests[i] = req
		results[i].Failure = "timeout"
	}
	var buf [2048]byte
	for _, interval := range []time.Duration{200 * time.Millisecond, 350 * time.Millisecond, 550 * time.Millisecond} {
		if ctx.Err() != nil {
			return
		}
		until := time.Now().Add(interval)
		if end, ok := ctx.Deadline(); ok && end.Before(until) {
			until = end
		}
		_ = socket.SetDeadline(until)
		waiting := 0
		for i, req := range requests {
			if req == nil {
				continue
			}
			if _, err := socket.WriteToUDPAddrPort(req.Raw, targets[i]); err != nil {
				results[i].Failure = "write"
				requests[i] = nil
				continue
			}
			results[i].Sent++
			waiting++
		}
		if waiting == 0 {
			return
		}
		for waiting > 0 && ctx.Err() == nil && time.Now().Before(until) {
			n, from, err := socket.ReadFromUDPAddrPort(buf[:])
			if err != nil {
				break
			}
			for i, req := range requests {
				if req == nil || from != targets[i] {
					continue
				}
				m := &stun.Message{Raw: buf[:n]}
				if m.Decode() != nil || m.Type != stun.BindingSuccess || m.TransactionID != req.TransactionID {
					continue
				}
				var xor stun.XORMappedAddress
				if xor.GetFrom(m) != nil || xor.Port <= 0 || xor.Port > 65535 {
					continue
				}
				addr, ok := netip.AddrFromSlice(xor.IP)
				if !ok || addr.Unmap().Is4() != from.Addr().Is4() || !publicAddress(addr) {
					continue
				}
				results[i].Mapped = netip.AddrPortFrom(addr.Unmap(), uint16(xor.Port))
				results[i].Millis = elapsedMS(start)
				results[i].Failure = ""
				requests[i] = nil
				waiting--
				break
			}
		}
		if waiting == 0 {
			return
		}
	}
}
