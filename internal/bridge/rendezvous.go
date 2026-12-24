package bridge

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"
)

const (
	punchProtocol      = "banyan-punch/1"
	punchReady    byte = 'P'
	packetSize         = 32 + 16 + 2
)

type ticket [32]byte

var (
	errInvalidCandidate = errors.New("invalid UDP candidate")
	errDiscoveryTimeout = errors.New("UDP discovery timed out")
)

// The relay only reflects source addresses observed on its own socket. A
// ticket belongs to one live TCP pair and cannot name a destination.
type registration struct {
	ip      netip.Addr
	addr    netip.AddrPort
	peer    *registration
	expires time.Time
}

type rendezvous struct {
	socket *net.UDPConn
	mu     sync.Mutex
	slots  map[ticket]*registration
}

// EnablePunch must precede Serve, which owns the UDP socket until shutdown.
func (r *Relay) EnablePunch(ln net.Listener) error {
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || r.punch != nil {
		return errors.New("expected a single TCP relay listener")
	}
	socket, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(addr.AddrPort()))
	if err != nil {
		return err
	}
	r.punch = &rendezvous{socket: socket, slots: make(map[ticket]*registration)}
	return nil
}

func supportsPunch(c net.Conn) bool {
	tc, ok := c.(*tls.Conn)
	return ok && tc.ConnectionState().NegotiatedProtocol == punchProtocol
}

func (r *rendezvous) pair(host, client net.Addr) ([]byte, []byte, func()) {
	var a, b ticket
	rand.Read(a[:])
	rand.Read(b[:])
	until := time.Now().Add(10 * time.Second)
	h := &registration{ip: host.(*net.TCPAddr).AddrPort().Addr().Unmap(), expires: until}
	c := &registration{ip: client.(*net.TCPAddr).AddrPort().Addr().Unmap(), expires: until}
	h.peer, c.peer = c, h
	r.mu.Lock()
	r.slots[a], r.slots[b] = h, c
	r.mu.Unlock()
	return append([]byte{punchReady}, a[:]...), append([]byte{punchReady}, b[:]...), func() {
		r.mu.Lock()
		delete(r.slots, a)
		delete(r.slots, b)
		r.mu.Unlock()
	}
}

func (r *rendezvous) observe(key ticket, src netip.AddrPort) netip.AddrPort {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.slots[key]
	if s == nil || s.ip != src.Addr() || time.Now().After(s.expires) || src.Port() == 0 {
		return netip.AddrPort{}
	}
	if s.addr.IsValid() && s.addr != src {
		return netip.AddrPort{}
	}
	s.addr = src
	return s.peer.addr
}

func (r *rendezvous) serve() {
	var buf [packetSize + 1]byte
	for {
		n, src, err := r.socket.ReadFromUDPAddrPort(buf[:])
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		if n != packetSize {
			continue
		}
		peer := r.observe(ticket(buf[:32]), netip.AddrPortFrom(src.Addr().Unmap(), src.Port()))
		if !peer.IsValid() {
			continue
		}
		ip := peer.Addr().As16()
		copy(buf[32:], ip[:])
		binary.BigEndian.PutUint16(buf[48:], peer.Port())
		_, _ = r.socket.WriteToUDPAddrPort(buf[:packetSize], src)
	}
}

// Use the same UDP socket for discovery, punching and QUIC. Keep the
// response no larger than the request, and retry if either packet was lost.
func discoverPeer(ctx context.Context, socket *net.UDPConn, relay netip.AddrPort, key ticket, trace *PunchTrace) (netip.AddrPort, error) {
	var req [packetSize]byte
	copy(req[:], key[:])
	// The peer can receive its mapping first and send a QUIC Initial while
	// we are still waiting. A short buffer triggers WSAEMSGSIZE on Windows.
	var reply [2048]byte
	defer socket.SetReadDeadline(time.Time{})
	for range 6 {
		if ctx.Err() != nil {
			return netip.AddrPort{}, ctx.Err()
		}
		if _, err := socket.WriteToUDPAddrPort(req[:], relay); err != nil {
			return netip.AddrPort{}, err
		}
		if trace != nil {
			trace.DiscoverySent++
		}
		_ = socket.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		for {
			n, src, err := socket.ReadFromUDPAddrPort(reply[:])
			if err != nil {
				if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
					break
				}
				return netip.AddrPort{}, err
			}
			if n != packetSize || src != relay || ticket(reply[:32]) != key {
				continue
			}
			ip := netip.AddrFrom16([16]byte(reply[32:48])).Unmap()
			port := binary.BigEndian.Uint16(reply[48:])
			if port == 0 || ip.Is4() != relay.Addr().Is4() || !validPeer(ip, relay.Addr()) {
				return netip.AddrPort{}, errInvalidCandidate
			}
			return netip.AddrPortFrom(ip, port), nil
		}
	}
	return netip.AddrPort{}, errDiscoveryTimeout
}

func validPeer(ip, relay netip.Addr) bool {
	if ip.IsLoopback() {
		return relay.IsLoopback()
	}
	return ip.IsGlobalUnicast() && (!ip.IsPrivate() || relay.IsPrivate())
}
