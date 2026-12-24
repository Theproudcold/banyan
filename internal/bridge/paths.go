package bridge

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"time"

	"banyan/internal/config"
	"banyan/internal/protocol"
)

const maxCandidates = 12

// Normal HTTP clients select a path before writing their first request.
// A worker instead gets refreshed addresses through its registration and
// heartbeats, so even slow or failed probes don't hold up job dispatch.
const addressPreface byte = 2

func (p *punchRoute) hostUpgrade(e *Endpoint, inner *tls.Conn) error {
	state := inner.ConnectionState()
	if state.NegotiatedProtocol != "http/1.1" {
		return errors.New("missing inner punch negotiation")
	}
	relay := p.Conn
	stop := context.AfterFunc(e.ctx, func() { relay.Close() })
	defer stop()
	if e.paired == nil || !e.paired(PeerPin(&state)) {
		p.failure = "unpaired"
		return writeDecision(inner, false)
	}
	if p.background {
		p.failure = "probing"
		return writeDecision(inner, false)
	}
	if p.addresses {
		offer := e.Paths("")
		if len(offer.Addresses) > 0 {
			data, err := json.Marshal(offer)
			if err != nil {
				return err
			}
			frame := binary.BigEndian.AppendUint16([]byte{addressPreface}, uint16(len(data)))
			if _, err = inner.Write(append(frame, data...)); err != nil {
				return err
			}
			proceed, err := readDecision(inner)
			if err != nil {
				return err
			}
			if !proceed {
				return errNoDirect
			}
			return p.upgrade(e.ctx, inner, e.id, true)
		}
	}
	if err := writeDecision(inner, true); err != nil {
		return err
	}
	return p.upgrade(e.ctx, inner, e.id, true)
}

func (p *punchRoute) clientUpgrade(ctx context.Context, inner *tls.Conn, id *Identity, cfg config.Config, acceptAddresses bool) (*tls.Conn, error) {
	if inner.ConnectionState().NegotiatedProtocol != "http/1.1" {
		return nil, errors.New("missing inner punch negotiation")
	}
	relay := p.Conn
	stop := context.AfterFunc(ctx, func() { relay.Close() })
	defer stop()
	var status [1]byte
	if _, err := io.ReadFull(inner, status[:]); err != nil {
		return nil, err
	}
	switch status[0] {
	case 0:
		return nil, nil
	case 1: // legacy or a probe that requested only QUIC
	case addressPreface:
		if !acceptAddresses {
			return nil, errors.New("unexpected address offer")
		}
		var size uint16
		if err := binary.Read(inner, binary.BigEndian, &size); err != nil {
			return nil, err
		}
		if size == 0 || size > 2048 {
			return nil, errors.New("invalid address offer length")
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(inner, data); err != nil {
			return nil, err
		}
		var offer protocol.PathOffer
		if json.Unmarshal(data, &offer) != nil || len(offer.Addresses) > maxCandidates {
			return nil, errors.New("invalid address offer")
		}
		attempt, cancel := context.WithTimeout(ctx, 550*time.Millisecond)
		direct, err := directCandidates(attempt, cfg, id, offer, false)
		cancel()
		if err == nil {
			// No request has been sent. Closing this unused relay wakes the
			// server waiting for our decision without delaying the direct path.
			return direct, nil
		}
		if err = writeDecision(inner, true); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("invalid punch decision")
	}
	return nil, p.upgrade(ctx, inner, id, false)
}

// Only advertise addresses actually assigned to the Hub. Never enumerate
// subnet destinations, send link-local zones, or synthesize public IPv4.
func localNetworks() []netip.Prefix {
	interfaces, _ := net.Interfaces()
	var physical, virtual []netip.Prefix
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, address := range addrs {
			prefix, err := netip.ParsePrefix(address.String())
			if err != nil || !usableIP(prefix.Addr()) {
				continue
			}
			if tunnelLike(iface) {
				virtual = append(virtual, prefix)
			} else {
				physical = append(physical, prefix)
			}
		}
	}
	return append(physical, virtual...)
}

func usableIP(ip netip.Addr) bool {
	return ip.IsGlobalUnicast() && !ip.Is4In6() && ip.Zone() == "" && !benchmark.Contains(ip)
}

func (e *Endpoint) Paths(session string) *protocol.PathOffer {
	offer := &protocol.PathOffer{Session: session, TLS: e.outerTLS, Punch: !e.disablePunch && len(e.pools) > 0}
	if !e.disablePunch {
		offer.Addresses = advertised(e.listen, localNetworks())
	}
	return offer
}

func advertised(listen string, networks []netip.Prefix) []string {
	host, port, err := net.SplitHostPort(listen)
	n, errPort := strconv.ParseUint(port, 10, 16)
	if err != nil || errPort != nil || n == 0 {
		return nil
	}
	bind, err := netip.ParseAddr(host)
	if host != "" && err != nil {
		return nil
	}
	var addrs []string
	for _, network := range networks {
		ip := network.Addr()
		if !usableIP(ip) || (bind.IsValid() && !bind.IsUnspecified() && bind != ip) {
			continue
		}
		addr := netip.AddrPortFrom(ip, uint16(n)).String()
		if !slices.Contains(addrs, addr) {
			addrs = append(addrs, addr)
		}
		if len(addrs) == maxCandidates {
			break
		}
	}
	return addrs
}

type candidate struct {
	addr  string
	delay time.Duration
}

// Treat private addresses as LAN candidates only on a shared connected
// prefix. A global IPv6 address is also eligible across networks. The OS
// selects the route; no proxy settings, interface metrics or routes change.
func candidates(addrs []string, networks []netip.Prefix) []candidate {
	var lan, v6 []candidate
	seen := map[string]bool{}
	for _, addr := range addrs[:min(len(addrs), maxCandidates)] {
		endpoint, err := netip.ParseAddrPort(addr)
		if err != nil || endpoint.Port() == 0 || !usableIP(endpoint.Addr()) || seen[endpoint.String()] {
			continue
		}
		ip := endpoint.Addr()
		seen[endpoint.String()] = true
		var own, shared, global6 bool
		for _, local := range networks {
			if local.Addr() == ip {
				own = true
				break
			}
			if local.Bits() > 0 && local.Contains(ip) {
				shared = true
			}
			if local.Addr().Is6() && publicAddress(local.Addr()) {
				global6 = true
			}
		}
		if own {
			continue
		}
		if shared {
			lan = append(lan, candidate{addr: addr})
		} else if ip.Is6() && global6 && publicAddress(ip) {
			v6 = append(v6, candidate{addr: addr})
		}
	}
	if len(lan) > 0 {
		for i := range v6 {
			v6[i].delay = 120 * time.Millisecond
		}
	}
	return append(lan, v6...)
}

var errNoDirect = errors.New("no authenticated direct route")

func raceCandidates(parent context.Context, all []candidate, dial func(context.Context, string) (net.Conn, error)) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(parent, 1500*time.Millisecond)
	defer cancel()
	results := make(chan net.Conn)
	for _, c := range all {
		go func() {
			if c.delay > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(c.delay):
				}
			}
			conn, err := dial(ctx, c.addr)
			if err != nil {
				if conn != nil {
					conn.Close()
				}
				conn = nil
			}
			select {
			case results <- conn:
			case <-ctx.Done():
				if conn != nil {
					conn.Close()
				}
			}
		}()
	}
	for range all {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case c := <-results:
			if c != nil {
				return c, nil
			}
		}
	}
	return nil, errNoDirect
}

func directCandidates(ctx context.Context, cfg config.Config, id *Identity, offer protocol.PathOffer, retry bool) (*tls.Conn, error) {
	var all []candidate
	if retry {
		all = append(all, candidate{})
	} // re-resolve the configured URL, including A and AAAA
	u, _ := url.Parse(cfg.HubURL)
	if !cfg.DisablePunch && u != nil && offer.TLS == (u.Scheme == "https" || u.Scheme == "wss") {
		all = append(all, candidates(offer.Addresses, localNetworks())...)
	}
	directConn, err := raceCandidates(ctx, all, func(ctx context.Context, target string) (net.Conn, error) {
		raw, err := directAt(ctx, cfg, target)
		if err != nil {
			return nil, err
		}
		c, err := authenticate(ctx, cfg, id, raw, "")
		if err != nil {
			return nil, err
		}
		return c, nil
	})
	if err != nil {
		return nil, err
	}
	return directConn.(*tls.Conn), nil
}

// BetterPath never returns a relay. Only the winning pinned connection
// gets the WebSocket request, so racing does not duplicate registration.
func BetterPath(ctx context.Context, cfg config.Config, offer protocol.PathOffer) (net.Conn, string, error) {
	if !ValidPin(cfg.HubPin) {
		return nil, "identity", errNoDirect
	}
	id, err := LoadIdentity(cfg.DataDir)
	if err != nil {
		return nil, "identity", err
	}
	if directConn, err := directCandidates(ctx, cfg, id, offer, true); err == nil {
		return directConn, "", nil
	}
	if cfg.DisablePunch || !offer.Punch {
		return nil, "disabled", errNoDirect
	}
	regions, err := cfg.Regions()
	if err != nil || len(regions) == 0 {
		return nil, "not_negotiated", errNoDirect
	}
	failures := make(chan string, len(regions))
	c, err := raceRegions(ctx, regions, func(ctx context.Context, addr string) (net.Conn, error) {
		raw, err := dialRelay(ctx, addr, cfg.BridgeCA, nil, cfg.HubPin, nil, true)
		if err != nil {
			return nil, err
		}
		p, ok := raw.(*punchRoute)
		if !ok {
			raw.Close()
			failures <- "not_negotiated"
			return nil, errNoDirect
		}
		c, err := authenticate(ctx, cfg, id, raw, "")
		if err != nil {
			return nil, err
		}
		if !p.direct {
			c.Close()
			failures <- p.failure
			return nil, errNoDirect
		}
		return c, nil
	})
	if err == nil {
		return c, "", nil
	}
	failure := "relay_pair"
	select {
	case f := <-failures:
		if f != "" {
			failure = f
		}
	default:
	}
	return nil, failure, err
}
