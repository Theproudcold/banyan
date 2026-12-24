package bridge

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"time"

	"banyan/internal/config"
)

// Only the end-to-end TLS session negotiates this protocol. The public
// relay needs no new ports, unauthenticated echo service or protocol changes.
const diagnosticProtocol = "banyan-diagnostic/1"
const diagnosticProtocolV2 = "banyan-diagnostic/2"

type attempt struct {
	// Candidate is the other side as seen by the relay. Seen is the endpoint
	// observed directly after a mutually authenticated QUIC handshake.
	Candidate netip.AddrPort
	Seen      netip.AddrPort
	UDPMillis int64
	Failure   string
	Trace     *PunchTrace `json:",omitempty"`
	probes    *probePair
}

func (p *punchRoute) discover(ctx context.Context, socket *net.UDPConn, a *attempt) (netip.AddrPort, error) {
	start := time.Now()
	addr, err := discoverPeer(ctx, socket, p.relayAddr(), p.key, a.Trace)
	if a.Trace != nil {
		a.Trace.DiscoveryMS = elapsedMS(start)
		a.Trace.MappingOK = err == nil
	}
	switch {
	case errors.Is(err, errDiscoveryTimeout):
		a.Failure = "udp_timeout"
	case errors.Is(err, errInvalidCandidate):
		a.Failure = "invalid_candidate"
	case err != nil:
		a.Failure = "udp_io"
	default:
		a.Candidate = addr
		a.UDPMillis = max(1, time.Since(start).Milliseconds())
	}
	return addr, err
}

// Diagnostic is an in-memory observation. It is never part of the cluster
// status, saved configuration, job history or exported logs.
type Diagnostic struct {
	Region                            string
	Address                           string
	HubSelf                           bool
	TLSMillis, UDPMillis, TotalMillis int64
	UDP                               bool
	Local, Mapped, OtherMapping       netip.AddrPort
	SameExit                          bool
	Failure, PeerFailure              string
	Route                             RouteInfo
	STUN                              []STUNResult
	Trace, PeerTrace                  *PunchTrace
}

func (d Diagnostic) MappingKind() string {
	if !d.Local.IsValid() {
		return "unknown"
	}
	first, compared := d.Mapped, false
	compare := func(addr netip.AddrPort) bool {
		if !addr.IsValid() {
			return false
		}
		if !first.IsValid() {
			first = addr
			return false
		}
		compared = true
		return addr != first
	}
	if compare(d.OtherMapping) {
		return "varies"
	}
	for _, s := range d.STUN {
		if s.Independent && compare(s.Mapped) {
			return "varies"
		}
	}
	if !first.IsValid() {
		return "unknown"
	}
	if d.Local == first {
		return "unchanged"
	}
	if compared {
		return "stable"
	}
	if d.Local.Port() == first.Port() {
		return "port_preserved"
	}
	return "port_changed"
}

func (e *Endpoint) answerDiagnostic(inner *tls.Conn, p *punchRoute) {
	state := inner.ConnectionState()
	pin := PeerPin(&state)
	allowed := pin != "" && (pin == e.id.Pin || e.paired != nil && e.paired(pin))
	if writeDecision(inner, allowed) != nil || !allowed {
		return
	}
	mappingOnly, err := readDecision(inner)
	if err != nil {
		return
	}
	result := p.diagnosticAttempt(e.ctx, inner, e.id, true, mappingOnly, nil)
	_ = json.NewEncoder(inner).Encode(result)
}

func (p *punchRoute) diagnosticAttempt(parent context.Context, inner *tls.Conn, id *Identity, host, mappingOnly bool, socket *net.UDPConn) (a attempt) {
	state := inner.ConnectionState()
	budget := 2 * time.Second
	if !mappingOnly && state.NegotiatedProtocol == diagnosticProtocolV2 {
		pair, err := newProbePair(state, host)
		if err != nil {
			a.Failure = "session_binding"
			return
		}
		a.Trace = &PunchTrace{}
		a.probes = &pair
		budget += probeRounds * probeInterval
	}
	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()
	if mappingOnly {
		if socket == nil {
			var err error
			socket, err = p.listenUDP()
			if err != nil {
				a.Failure = "udp_bind"
				return
			}
			defer socket.Close()
		}
		_, _ = p.discover(ctx, socket, &a)
		return
	}
	binding, err := state.ExportKeyingMaterial("EXPORTER-Banyan-Punch-v1", nil, 32)
	if err != nil {
		a.Failure = "session_binding"
		return
	}
	c, err := p.connect(ctx, id, PeerPin(&state), host, binding, socket, &a)
	if err == nil {
		defer c.Close()
	}
	return
}

type diagnosticSession struct {
	route *punchRoute
	inner *tls.Conn
	stop  func() bool
}

func (s *diagnosticSession) close() { s.stop(); s.route.Close() }

func openDiagnostic(ctx context.Context, addr, ca, pin string, id *Identity) (*diagnosticSession, string) {
	raw, err := dialRelay(ctx, addr, ca, nil, pin, nil, true)
	if err != nil {
		return nil, "relay_pair"
	}
	p, ok := raw.(*punchRoute)
	if !ok {
		raw.Close()
		return nil, "not_negotiated"
	}
	tc := id.clientTLS(pin)
	tc.NextProtos = []string{diagnosticProtocolV2, diagnosticProtocol, "http/1.1"}
	inner := tls.Client(raw, tc)
	s := &diagnosticSession{p, inner, context.AfterFunc(ctx, func() { raw.Close() })}
	_ = raw.SetDeadline(time.Now().Add(8 * time.Second))
	if inner.HandshakeContext(ctx) != nil {
		s.close()
		return nil, "hub_tls"
	}
	if protocol := inner.ConnectionState().NegotiatedProtocol; protocol != diagnosticProtocol && protocol != diagnosticProtocolV2 {
		s.close()
		return nil, "old_hub"
	}
	allowed, err := readDecision(inner)
	if err != nil {
		s.close()
		return nil, "control"
	}
	if !allowed {
		s.close()
		return nil, "unpaired"
	}
	return s, ""
}

func (s *diagnosticSession) measure(ctx context.Context, id *Identity, socket *net.UDPConn, mappingOnly bool) (local, remote attempt) {
	if writeDecision(s.inner, mappingOnly) != nil {
		local.Failure = "control"
		return
	}
	local = s.route.diagnosticAttempt(ctx, s.inner, id, false, mappingOnly, socket)
	if json.NewDecoder(io.LimitReader(s.inner, 1024)).Decode(&remote) != nil {
		remote = attempt{Failure: "control"}
	}
	return
}

// Compare observations from distinct destinations using the very same UDP
// socket. Two independently allocated local ports cannot classify a NAT.
func alternateMapping(parent context.Context, regions []config.BridgeRegion, primary *punchRoute, ca, pin string, id *Identity, socket *net.UDPConn) netip.AddrPort {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	for _, r := range regions {
		if ctx.Err() != nil {
			break
		}
		s, _ := openDiagnostic(ctx, r.Addr, ca, pin, id)
		if s == nil {
			continue
		}
		other := s.route.relayAddr().Addr()
		first := primary.relayAddr().Addr()
		if other == first || other.Is4() != first.Is4() || !s.route.LocalAddr().(*net.TCPAddr).IP.Equal(socket.LocalAddr().(*net.UDPAddr).IP) {
			s.close()
			continue
		}
		_, obs := s.measure(ctx, id, socket, true)
		s.close()
		if obs.Candidate.IsValid() {
			return obs.Candidate
		}
	}
	return netip.AddrPort{}
}

// Diagnose makes a separate test connection via the configured relay. A Hub
// connects to its own endpoint, testing NAT loopback, not a remote worker.
func Diagnose(parent context.Context, cfg config.Config) Diagnostic {
	return DiagnoseNetwork(parent, cfg, false)
}

// Public STUN is opt-in for each run and only sent by the requesting machine.
func DiagnoseNetwork(parent context.Context, cfg config.Config, publicSTUN bool) (d Diagnostic) {
	start := time.Now()
	defer func() { d.TotalMillis = max(1, time.Since(start).Milliseconds()) }()
	ctx, cancel := context.WithTimeout(parent, 12*time.Second)
	defer cancel()
	regions, err := cfg.Regions()
	if err != nil || len(regions) == 0 {
		d.Failure = "no_relay"
		return
	}
	d.HubSelf = cfg.HubPin == ""
	d.Region, d.Address = regions[0].Name, regions[0].Addr
	supported, err := Probe(ctx, d.Address, cfg.BridgeCA)
	if err != nil {
		d.Failure = "relay_tls"
		return
	}
	d.TLSMillis = max(1, time.Since(start).Milliseconds())
	if cfg.DisablePunch {
		d.Failure = "disabled"
		return
	}
	if !supported {
		d.Failure = "relay_unsupported"
		return
	}
	id, err := LoadIdentity(cfg.DataDir)
	if err != nil {
		d.Failure = "identity"
		return
	}
	pin := cfg.HubPin
	if d.HubSelf {
		pin = id.Pin
	}
	s, reason := openDiagnostic(ctx, d.Address, cfg.BridgeCA, pin, id)
	// A just-restarted Hub can leave its two old, idle registrations at
	// the front of the relay queue until the next keepalive. Retire only
	// those early failures, before starting any UDP test.
	for range 2 {
		if !d.HubSelf || s != nil || time.Since(start) > 2*time.Second ||
			(reason != "not_negotiated" && reason != "hub_tls" && reason != "relay_pair") {
			break
		}
		s, reason = openDiagnostic(ctx, d.Address, cfg.BridgeCA, pin, id)
	}
	if s == nil {
		d.Failure = reason
		return
	}
	defer s.close()
	socket, err := s.route.listenUDP()
	if err != nil {
		d.Failure = "udp_bind"
		return
	}
	defer socket.Close()
	local := socket.LocalAddr().(*net.UDPAddr).AddrPort()
	d.Local = netip.AddrPortFrom(local.Addr().Unmap(), local.Port())
	d.Route = routeInfo(d.Local.Addr())
	if publicSTUN {
		d.STUN = publicMappings(ctx, socket, s.route.relayAddr())
	}
	d.OtherMapping = alternateMapping(ctx, regions[1:], s.route, cfg.BridgeCA, pin, id, socket)
	localResult, remote := s.measure(ctx, id, socket, false)
	d.Trace, d.PeerTrace = localResult.Trace, remote.Trace
	d.Failure, d.PeerFailure = localResult.Failure, remote.Failure
	d.Mapped = remote.Candidate
	d.UDP = localResult.Candidate.IsValid()
	d.UDPMillis = localResult.UDPMillis
	d.SameExit = d.Mapped.IsValid() && localResult.Candidate.Addr() == d.Mapped.Addr()
	if !d.OtherMapping.IsValid() && remote.Seen.IsValid() && localResult.Candidate.Addr() != s.route.relayAddr().Addr() {
		d.OtherMapping = remote.Seen
	}
	if d.Failure == "" && d.PeerFailure != "" {
		d.Failure = "peer_failed"
	}
	return
}
