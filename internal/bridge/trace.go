package bridge

import (
	"bytes"
	"context"
	"crypto/tls"
	"net"
	"net/netip"
	"strings"
	"time"
)

const (
	probeRounds   = 6
	probeInterval = 90 * time.Millisecond
)

// PunchTrace contains only timings and counters. Tokens, datagrams and
// interface names are never included in the report sent to the other side.
type PunchTrace struct {
	DiscoverySent               int
	DiscoveryMS                 int64
	MappingOK                   bool
	Sent, Received, WriteErrors int
	FirstReceiveMS, ProbeMS     int64
	SourceChanged               bool
	QUICMS                      int64
	QUICOK                      bool
}

func elapsedMS(t time.Time) int64 { return max(1, time.Since(t).Milliseconds()) }

type probePair struct{ send, expect []byte }

func newProbePair(state tls.ConnectionState, host bool) (probePair, error) {
	// Separate, session-specific diagnostic markers. Never put the QUIC
	// channel binding, device identity or any bearer credential on UDP.
	a, err := state.ExportKeyingMaterial("EXPORTER-Banyan-Diagnostic-Datagram-v2", []byte{0}, 24)
	if err != nil {
		return probePair{}, err
	}
	b, err := state.ExportKeyingMaterial("EXPORTER-Banyan-Diagnostic-Datagram-v2", []byte{1}, 24)
	if host {
		a, b = b, a
	}
	return probePair{a, b}, err
}

// Exchange short directional UDP markers before QUIC. Stop on a common
// time budget even when the return path fails. Never echo incoming data.
func (p probePair) exchange(ctx context.Context, s *net.UDPConn, peer netip.AddrPort, t *PunchTrace) {
	start := time.Now()
	defer func() { t.ProbeMS = elapsedMS(start); _ = s.SetDeadline(time.Time{}) }()
	var seen [probeRounds]bool
	var buf [2048]byte
	packet := append([]byte{0, 0}, p.send...)
	for i := range probeRounds {
		if ctx.Err() != nil {
			return
		}
		until := start.Add(time.Duration(i+1) * probeInterval)
		if end, ok := ctx.Deadline(); ok && end.Before(until) {
			until = end
		}
		if time.Now().After(until) {
			continue
		}
		_ = s.SetDeadline(until)
		packet[1] = byte(i)
		if _, err := s.WriteToUDPAddrPort(packet, peer); err != nil {
			t.WriteErrors++
		} else {
			t.Sent++
		}
		for ctx.Err() == nil && time.Now().Before(until) {
			n, src, err := s.ReadFromUDPAddrPort(buf[:])
			if err != nil {
				break
			}
			if n != len(packet) || buf[0] != 0 || int(buf[1]) >= probeRounds || seen[buf[1]] || !bytes.Equal(buf[2:n], p.expect) {
				continue
			}
			seen[buf[1]] = true
			if t.Received == 0 {
				t.FirstReceiveMS = elapsedMS(start)
			}
			t.Received++
			if src != peer {
				t.SourceChanged = true
			}
		}
	}
}

// HairpinResult describes only the observed path between these mappings.
// A timeout can also result from source filtering, VPN or packet loss.
func (d Diagnostic) HairpinResult() string {
	if !d.UDP || !d.Mapped.IsValid() {
		return "unknown"
	}
	if !d.SameExit {
		return "different_exit"
	}
	if !publicAddress(d.Mapped.Addr()) || d.Local.Addr() == d.Mapped.Addr() {
		return "not_nat"
	}
	a, b := d.Trace, d.PeerTrace
	if a == nil || b == nil || a.Sent == 0 || b.Sent == 0 {
		return "unknown"
	}
	switch {
	case a.Received > 0 && b.Received > 0:
		return "both"
	case a.Received > 0:
		return "inbound_only"
	case b.Received > 0:
		return "outbound_only"
	default:
		return "no_reply"
	}
}

type RouteInfo struct {
	Interface        string
	Tunnel           bool
	BenchmarkAddress bool
	OtherTunnel      bool
}

var benchmark = netip.MustParsePrefix("198.18.0.0/15")

func tunnelLike(i net.Interface) bool {
	if i.Flags&net.FlagPointToPoint != 0 {
		return true
	}
	name := strings.ToLower(i.Name)
	for _, word := range []string{"tun", "tap", "wireguard", "vpn", "tailscale", "clash", "mihomo", "sing-box", "singbox", "zerotier"} {
		if strings.Contains(name, word) {
			return true
		}
	}
	return false
}

func routeInfo(local netip.Addr) RouteInfo {
	r := RouteInfo{BenchmarkAddress: benchmark.Contains(local)}
	interfaces, _ := net.Interfaces()
	for _, i := range interfaces {
		if i.Flags&net.FlagUp == 0 {
			continue
		}
		active := false
		addresses, _ := i.Addrs()
		for _, a := range addresses {
			if ip, ok := a.(*net.IPNet); ok {
				if addr, valid := netip.AddrFromSlice(ip.IP); valid && addr.Unmap() == local.Unmap() {
					active = true
					break
				}
			}
		}
		if active {
			r.Interface = i.Name
			r.Tunnel = tunnelLike(i)
		} else if tunnelLike(i) {
			r.OtherTunnel = true
		}
	}
	return r
}
