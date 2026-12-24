package bridge

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
)

// punchRoute is private to the handshake until upgrade returns. Both sides
// pause the same inner TLS session at a record boundary before switching its
// underlying byte stream. No HTTP request or invitation is replayed.
type punchRoute struct {
	net.Conn
	key        ticket
	direct     bool
	background bool
	addresses  bool
	failure    string
}

func writeDecision(c net.Conn, yes bool) error {
	var b [1]byte
	if yes {
		b[0] = 1
	}
	_, err := c.Write(b[:])
	return err
}

func readDecision(c net.Conn) (bool, error) {
	var b [1]byte
	if _, err := io.ReadFull(c, b[:]); err != nil {
		return false, err
	}
	if b[0] > 1 {
		return false, errors.New("invalid punch decision")
	}
	return b[0] == 1, nil
}

func (p *punchRoute) upgrade(ctx context.Context, inner *tls.Conn, id *Identity, host bool) error {
	state := inner.ConnectionState()
	relay := p.Conn
	pin := PeerPin(&state)

	// Bind parallel attempts between the same two device keys to their
	// individual inner TLS sessions. This value only travels inside QUIC.
	binding, err := state.ExportKeyingMaterial("EXPORTER-Banyan-Punch-v1", nil, 32)
	if err != nil {
		return err
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var result attempt
	candidate, err := p.connect(probe, id, pin, host, binding, nil, &result)
	p.failure = result.Failure
	ok := err == nil
	if err = writeDecision(inner, ok); err == nil {
		var peerOK bool
		peerOK, err = readDecision(inner)
		if err == nil && ok && peerOK {
			p.Conn, p.direct = candidate, true
			_ = relay.Close()
			return nil
		}
	}
	if candidate != nil {
		p.failure = "peer_failed"
		candidate.Close()
	}
	return err
}

func (p *punchRoute) relayAddr() netip.AddrPort {
	remote := p.RemoteAddr().(*net.TCPAddr).AddrPort()
	return netip.AddrPortFrom(remote.Addr().Unmap(), remote.Port())
}

func (p *punchRoute) listenUDP() (*net.UDPConn, error) {
	local := p.LocalAddr().(*net.TCPAddr)
	network := "udp4"
	if !p.relayAddr().Addr().Is4() {
		network = "udp6"
	}
	return net.ListenUDP(network, &net.UDPAddr{IP: local.IP, Zone: local.Zone})
}

// connect takes ownership of the socket, including one already used for
// a second mapping observation during an explicit diagnostic.
func (p *punchRoute) connect(ctx context.Context, id *Identity, pin string, host bool, binding []byte, socket *net.UDPConn, result *attempt) (net.Conn, error) {
	if socket == nil {
		var err error
		socket, err = p.listenUDP()
		if err != nil {
			result.Failure = "udp_bind"
			return nil, err
		}
	}
	transport := &quic.Transport{Conn: socket}
	q := &quicStream{transport: transport, socket: socket}
	success := false
	defer func() {
		if !success {
			q.shutdown()
		}
	}()
	peer, err := p.discover(ctx, socket, result)
	if err != nil {
		return nil, err
	}
	// Diagnostic v2 only. Normal sessions do not wait for the probe window.
	if result.probes != nil {
		result.probes.exchange(ctx, socket, peer, result.Trace)
		start := time.Now()
		defer func() { result.Trace.QUICMS = elapsedMS(start); result.Trace.QUICOK = success }()
	}
	result.Failure = "quic_handshake"
	defer func() {
		if !success && result.Failure == "quic_handshake" && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			result.Failure = "quic_timeout"
		}
	}()
	addr := net.UDPAddrFromAddrPort(peer)
	tc := id.clientTLS(pin)
	tc.NextProtos = []string{punchProtocol}
	tc.SessionTicketsDisabled = true
	cfg := &quic.Config{MaxIncomingStreams: 1, MaxIncomingUniStreams: -1, KeepAlivePeriod: 15 * time.Second, MaxIdleTimeout: 60 * time.Second}
	if host {
		tc.ClientAuth = tls.RequireAnyClientCert
		listener, err := transport.Listen(tc, cfg)
		if err != nil {
			return nil, err
		}
		defer listener.Close()
		// Open the Hub's outbound NAT mapping before the client's Initial.
		// Retransmit while waiting in case the first probe was lost.
		wait, stop := context.WithCancel(ctx)
		defer stop()
		go func() {
			ticker := time.NewTicker(120 * time.Millisecond)
			defer ticker.Stop()
			for {
				_, _ = transport.WriteTo([]byte{0}, addr)
				select {
				case <-wait.Done():
					return
				case <-ticker.C:
				}
			}
		}()
		q.session, err = listener.Accept(ctx)
		stop()
		if err != nil {
			return nil, err
		}
		result.Failure = "quic_stream"
		q.Stream, err = q.session.AcceptStream(ctx)
		if err != nil {
			return nil, err
		}
	} else {
		q.session, err = transport.Dial(ctx, addr, tc, cfg)
		if err != nil {
			return nil, err
		}
		result.Failure = "quic_stream"
		q.Stream, err = q.session.OpenStreamSync(ctx)
		if err != nil {
			return nil, err
		}
	}
	result.Failure = "session_binding"
	deadline, _ := ctx.Deadline()
	_ = q.SetDeadline(deadline)
	if _, err = q.Write(binding); err != nil {
		return nil, err
	}
	var other [32]byte
	if _, err = io.ReadFull(q, other[:]); err != nil {
		return nil, err
	}
	if !bytes.Equal(binding, other[:]) {
		return nil, errors.New("mismatched punch session")
	}
	_ = q.SetDeadline(time.Time{})
	result.Seen = q.RemoteAddr().(*net.UDPAddr).AddrPort()
	result.Failure = ""
	success = true
	return q, nil
}

// Each upgraded connection owns one bidirectional QUIC stream and socket.
type quicStream struct {
	*quic.Stream
	session   *quic.Conn
	transport *quic.Transport
	socket    *net.UDPConn
	writeMu   sync.Mutex
	closed    atomic.Bool
}

func (q *quicStream) LocalAddr() net.Addr  { return q.session.LocalAddr() }
func (q *quicStream) RemoteAddr() net.Addr { return q.session.RemoteAddr() }
func (q *quicStream) shutdown() {
	if q.session != nil {
		_ = q.session.CloseWithError(0, "")
	}
	_ = q.transport.Close()
	_ = q.socket.Close()
}

func (q *quicStream) Write(b []byte) (int, error) {
	q.writeMu.Lock()
	defer q.writeMu.Unlock()
	if q.closed.Load() {
		return 0, net.ErrClosed
	}
	return q.Stream.Write(b)
}

func (q *quicStream) Close() error {
	if q.closed.Swap(true) {
		return nil
	}
	q.CancelRead(0)
	// net.Conn.Close must unblock a pending Write, but QUIC stream Close
	// must never run concurrently with Write.
	if !q.writeMu.TryLock() {
		q.CancelWrite(0)
		q.shutdown()
		return nil
	}
	_ = q.Stream.Close()
	q.writeMu.Unlock()
	// Allow the final TLS records and FIN to drain before tearing down UDP.
	go func() {
		select {
		case <-q.session.Context().Done():
		case <-time.After(2 * time.Second):
		}
		q.shutdown()
	}()
	return nil
}
