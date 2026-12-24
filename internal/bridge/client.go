package bridge

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"banyan/internal/config"
	"banyan/internal/tlsutil"
)

const UpgradePath = "/api/link"

// The inner protocol stays HTTP/1.1. Updated endpoints recognize this
// additional ClientHello capability; older Hubs keep their inline probe.
const backgroundHint = "banyan-worker-paths/1"
const addressHint = "banyan-addresses/1"

func dialOuter(ctx context.Context, addr, ca string, punch bool) (*tls.Conn, error) {
	outer, err := tlsutil.ClientConfig(ca)
	if err != nil {
		return nil, err
	}
	if outer == nil {
		outer = &tls.Config{}
	}
	outer.MinVersion = tls.VersionTLS13
	if punch {
		// Older autocert relays advertise HTTP ALPN but still expect H/J.
		outer.NextProtos = []string{punchProtocol, "http/1.1"}
	}
	// Keep the persistent registration cancellable, but bound each new
	// connection even if a region accepts TCP and stalls during outer TLS.
	handshake, cancel := context.WithTimeout(ctx, 8*time.Second)
	socket, err := (&tls.Dialer{Config: outer}).DialContext(handshake, "tcp", addr)
	cancel()
	if err != nil {
		return nil, err
	}
	return socket.(*tls.Conn), nil
}

// Probe checks the TLS endpoint without registering a Hub or claiming a slot.
// ALPN indicates support, not whether UDP will reach a particular peer.
func Probe(ctx context.Context, addr, ca string) (bool, error) {
	conn, err := dialOuter(ctx, addr, ca, true)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	return supportsPunch(conn), nil
}

func dialRelay(ctx context.Context, addr, ca string, id *Identity, pin string, onReady func() func(), punch bool) (net.Conn, error) {
	conn, err := dialOuter(ctx, addr, ca, punch)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	var hello []byte
	if id != nil {
		key := id.cert.PrivateKey.(ed25519.PrivateKey)
		challenge, err := proof(conn.ConnectionState())
		if err != nil {
			conn.Close()
			return nil, err
		}
		hello = append([]byte{hostMode}, key.Public().(ed25519.PublicKey)...)
		hello = append(hello, ed25519.Sign(key, challenge)...)
	} else {
		if !ValidPin(pin) {
			conn.Close()
			return nil, errors.New("missing Hub fingerprint")
		}
		b, _ := hex.DecodeString(pin)
		hello = append([]byte{joinMode}, b...)
	}
	if _, err := conn.Write(hello); err != nil {
		conn.Close()
		return nil, err
	}
	var status [1]byte
	registered := false
	for {
		if _, err = io.ReadFull(conn, status[:]); err != nil {
			conn.Close()
			return nil, fmt.Errorf("bridge unavailable: %w", err)
		}
		if status[0] == ready {
			break
		}
		if status[0] == punchReady && supportsPunch(conn) {
			p := &punchRoute{Conn: conn}
			if _, err = io.ReadFull(conn, p.key[:]); err != nil {
				conn.Close()
				return nil, err
			}
			_ = conn.SetDeadline(time.Time{})
			return p, nil
		}
		if id == nil || status[0] != waiting {
			conn.Close()
			return nil, errors.New("invalid bridge response")
		}
		if !registered && onReady != nil {
			registered = true
			defer onReady()()
		}
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func direct(ctx context.Context, cfg config.Config) (net.Conn, error) {
	return directAt(ctx, cfg, "")
}

func directAt(ctx context.Context, cfg config.Config, target string) (net.Conn, error) {
	u, err := url.Parse(cfg.HubURL)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return nil, errors.New("invalid Hub address")
	}
	secure := u.Scheme == "https" || u.Scheme == "wss"
	port := u.Port()
	if port == "" {
		port = "80"
		if secure {
			port = "443"
		}
	}
	addr := net.JoinHostPort(u.Hostname(), port)
	if target != "" {
		addr = target
	}
	var socket net.Conn
	if secure {
		tc, e := tlsutil.ClientConfig(cfg.TLSCA)
		if e != nil {
			return nil, e
		}
		if tc == nil {
			tc = &tls.Config{}
		}
		tc.ServerName = u.Hostname()
		socket, err = (&tls.Dialer{Config: tc}).DialContext(ctx, "tcp", addr)
	} else {
		socket, err = (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { socket.Close() })
	defer stop()
	_ = socket.SetDeadline(time.Now().Add(5 * time.Second))
	req := &http.Request{Method: "GET", Host: u.Host, URL: &url.URL{Path: UpgradePath}, Header: http.Header{"Connection": {"Upgrade"}, "Upgrade": {"banyan/1"}}}
	if err = req.Write(socket); err == nil {
		var response *http.Response
		br := bufio.NewReader(socket)
		response, err = http.ReadResponse(br, req)
		if err == nil && response.StatusCode == 101 && response.Header.Get("Upgrade") == "banyan/1" {
			return wrapBufferedConn(socket, br), nil
		}
	}
	socket.Close()
	return nil, errors.New("Hub does not accept secure links")
}

// Dial never sends the device bearer token on either outer connection.
// Retry a failed direct path via the configured relay, always with the same pin.
func Dial(ctx context.Context, cfg config.Config) (net.Conn, error) {
	return dial(ctx, cfg, false)
}

func DialWorker(ctx context.Context, cfg config.Config) (net.Conn, error) {
	return dial(ctx, cfg, true)
}

func dial(ctx context.Context, cfg config.Config, worker bool) (net.Conn, error) {
	if !ValidPin(cfg.HubPin) {
		return nil, errors.New("invalid Hub fingerprint")
	}
	id, err := LoadIdentity(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	regions, err := cfg.Regions()
	if err != nil {
		return nil, err
	}
	connect := func(ctx context.Context, addr string) (net.Conn, error) {
		var raw net.Conn
		var err error
		if addr != "" {
			raw, err = dialRelay(ctx, addr, cfg.BridgeCA, nil, cfg.HubPin, nil, !cfg.DisablePunch)
		} else {
			raw, err = direct(ctx, cfg)
		}
		if err != nil {
			return nil, err
		}
		hint := addressHint
		if worker {
			hint = backgroundHint
		}
		c, err := authenticate(ctx, cfg, id, raw, hint)
		if err != nil {
			return nil, err
		}
		return c, nil
	}
	if len(regions) == 0 {
		return connect(ctx, "")
	}
	return dialWithFallback(ctx, regions, connect)
}

func dialWithFallback(ctx context.Context, regions []config.BridgeRegion, connect func(context.Context, string) (net.Conn, error)) (net.Conn, error) {
	dialCtx, cancelAll := context.WithCancel(ctx)
	defer cancelAll()
	type dialResult struct {
		conn   net.Conn
		direct bool
		err    error
	}
	results := make(chan dialResult, 2)
	go func() {
		probe, cancel := context.WithTimeout(dialCtx, 1500*time.Millisecond)
		c, err := connect(probe, "")
		cancel()
		select {
		case results <- dialResult{conn: c, direct: true, err: err}:
		case <-dialCtx.Done():
			if c != nil {
				c.Close()
			}
		}
	}()
	relayStarted := false
	startRelay := func() {
		if relayStarted {
			return
		}
		relayStarted = true
		go func() {
			c, err := raceRegions(dialCtx, regions, connect)
			select {
			case results <- dialResult{conn: c, err: err}:
			case <-dialCtx.Done():
				if c != nil {
					c.Close()
				}
			}
		}()
	}
	stagger := time.NewTimer(250 * time.Millisecond)
	defer stagger.Stop()
	var directErr, relayErr error
	finished := 0
	for finished < 2 {
		select {
		case <-stagger.C:
			startRelay()
		case res := <-results:
			finished++
			if res.err == nil {
				cancelAll()
				return res.conn, nil
			}
			if res.direct {
				directErr = res.err
				stagger.Stop()
				startRelay()
			} else {
				relayErr = res.err
			}
		}
	}
	if relayErr != nil {
		return nil, relayErr
	}
	return nil, directErr
}

func authenticate(ctx context.Context, cfg config.Config, id *Identity, raw net.Conn, hint string) (*tls.Conn, error) {
	var err error
	_ = raw.SetDeadline(time.Now().Add(8 * time.Second))
	tc := id.clientTLS(cfg.HubPin)
	p, punch := raw.(*punchRoute)
	if punch {
		tc.NextProtos = []string{"http/1.1"}
		if hint != "" {
			tc.NextProtos = append(tc.NextProtos, hint)
		}
	}
	inner := tls.Client(raw, tc)
	if err = inner.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	if punch {
		better, err := p.clientUpgrade(ctx, inner, id, cfg, hint == addressHint)
		if err != nil {
			raw.Close()
			return nil, err
		}
		if better != nil {
			raw.Close()
			return better, nil
		}
	}
	_ = raw.SetDeadline(time.Time{})
	return inner, nil
}

// Only race the transport handshake. A request, including an invitation
// claim or dispatch, is written exactly once, on the authenticated winner.
func raceRegions(parent context.Context, regions []config.BridgeRegion, dial func(context.Context, string) (net.Conn, error)) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(parent, 8*time.Second)
	defer cancel()
	type result struct {
		c   net.Conn
		err error
	}
	results := make(chan result)
	var failures []error
	pending := 0
	timer := time.NewTimer(0)
	defer timer.Stop()
	for len(regions) > 0 || pending > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			if len(regions) == 0 {
				continue
			}
			tier := regions[0].Priority
			for len(regions) > 0 && regions[0].Priority == tier {
				region := regions[0]
				regions = regions[1:]
				pending++
				go func() {
					c, err := dial(ctx, region.Addr)
					if err != nil {
						err = fmt.Errorf("region %s: %w", region.Name, err)
					}
					select {
					case results <- result{c, err}:
					case <-ctx.Done():
						if c != nil {
							c.Close()
						}
					}
				}()
			}
			if len(regions) > 0 {
				timer.Reset(350 * time.Millisecond)
			}
		case res := <-results:
			pending--
			if res.err == nil {
				return res.c, nil
			}
			failures = append(failures, res.err)
			if pending == 0 && len(regions) > 0 {
				timer.Reset(0)
			}
		}
	}
	return nil, errors.Join(failures...)
}

// Use the configured transport for all requests, including SSE and MCP.
// Requests keep their original logical URL; no proxies or redirects are used.
func Configure(client *http.Client, cfg config.Config) error {
	if cfg.HubPin == "" {
		return nil
	}
	if !ValidPin(cfg.HubPin) {
		return errors.New("invalid Hub fingerprint")
	}
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) { return Dial(ctx, cfg) }
	client.Transport = &http.Transport{DialContext: dial, DialTLSContext: dial, IdleConnTimeout: 50 * time.Second}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return nil
}

func HTTPClient(cfg config.Config, timeout time.Duration, noRedirect bool) (*http.Client, error) {
	client, err := tlsutil.HTTPClient(timeout, cfg.TLSCA, noRedirect)
	if err != nil {
		return nil, err
	}
	return client, Configure(client, cfg)
}
