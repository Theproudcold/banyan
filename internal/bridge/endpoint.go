package bridge

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"banyan/internal/config"
)

type endpointKey struct{}
type routed struct {
	net.Conn
	path   string
	region string
}

type regionKey struct{}
type failureKey struct{}

func PunchFailure(ctx context.Context) string {
	v, _ := ctx.Value(failureKey{}).(string)
	return v
}

func Region(ctx context.Context) string { v, _ := ctx.Value(regionKey{}).(string); return v }

type RegionStatus struct {
	config.BridgeRegion
	Ready       bool   `json:"ready"`
	HandshakeMS int64  `json:"handshake_ms,omitempty"`
	Failures    uint64 `json:"failures,omitempty"`
}
type regionPool struct {
	entry    config.BridgeRegion
	active   atomic.Int32
	latency  atomic.Int64
	failures atomic.Uint64
}

func Path(r *http.Request) string {
	return ContextPath(r.Context())
}
func ContextPath(ctx context.Context) string {
	path, _ := ctx.Value(endpointKey{}).(string)
	return path
}

type Endpoint struct {
	id           *Identity
	ctx          context.Context
	cancel       context.CancelFunc
	server       *http.Server
	incoming     chan net.Conn
	wg           sync.WaitGroup
	pools        []*regionPool
	serverTLS    *tls.Config
	paired       func(string) bool
	listen       string
	outerTLS     bool
	disablePunch bool
}

func NewEndpoint(cfg config.Config) (*Endpoint, error) {
	regions, err := cfg.Regions()
	if err != nil {
		return nil, err
	}
	id, err := LoadIdentity(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &Endpoint{id: id, ctx: ctx, cancel: cancel, incoming: make(chan net.Conn)}
	e.listen, e.outerTLS, e.disablePunch = cfg.ListenAddr, cfg.TLSCert != "", cfg.DisablePunch
	for _, r := range regions {
		e.pools = append(e.pools, &regionPool{entry: r})
	}
	return e, nil
}
func (e *Endpoint) Pin() string { return e.id.Pin }
func (e *Endpoint) Ready() bool {
	return slices.ContainsFunc(e.pools, func(p *regionPool) bool { return p.active.Load() > 0 })
}
func (e *Endpoint) Regions() []config.BridgeRegion {
	var list []config.BridgeRegion
	for _, p := range e.pools {
		list = append(list, p.entry)
	}
	return list
}
func (e *Endpoint) Status() []RegionStatus {
	var list []RegionStatus
	for _, p := range e.pools {
		list = append(list, RegionStatus{BridgeRegion: p.entry, Ready: p.active.Load() > 0, HandshakeMS: p.latency.Load(), Failures: p.failures.Load()})
	}
	return list
}
func (e *Endpoint) Start(cfg config.Config, handler http.Handler, paired func(string) bool) {
	e.paired = paired
	tc := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{e.id.cert}, ClientAuth: tls.RequireAnyClientCert, SessionTicketsDisabled: true}
	tc.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		if raw, ok := hello.Conn.(*routed); ok && raw.path == "bridge" {
			if p, ok := raw.Conn.(*punchRoute); ok {
				p.background = slices.Contains(hello.SupportedProtos, backgroundHint)
				p.addresses = slices.Contains(hello.SupportedProtos, addressHint)
			}
		}
		return nil, nil
	}
	e.server = &http.Server{Handler: handler, ReadHeaderTimeout: 8 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			raw := c.(*tls.Conn).NetConn().(*routed)
			if raw.path == "bridge" {
				failure := "not_negotiated"
				if cfg.DisablePunch {
					failure = "disabled"
				} else if p, ok := raw.Conn.(*punchRoute); ok {
					failure = p.failure
				}
				ctx = context.WithValue(ctx, failureKey{}, failure)
			}
			return context.WithValue(context.WithValue(ctx, endpointKey{}, raw.path), regionKey{}, raw.region)
		}}
	e.serverTLS = tc
	e.wg.Go(func() { _ = e.server.Serve(e) })
	for _, pool := range e.pools {
		for range 2 {
			e.wg.Go(func() { e.listenRelay(cfg, pool) })
		}
	}
}

func (e *Endpoint) listenRelay(cfg config.Config, p *regionPool) {
	wait := time.Second
	for e.ctx.Err() == nil {
		start := time.Now()
		c, err := dialRelay(e.ctx, p.entry.Addr, cfg.BridgeCA, e.id, "", func() func() {
			p.latency.Store(max(1, time.Since(start).Milliseconds()))
			p.active.Add(1)
			wait = time.Second
			return func() { p.active.Add(-1) }
		}, !cfg.DisablePunch)
		if err == nil {
			if _, ok := c.(*punchRoute); ok {
				// Refill the registration pool while this pair probes UDP.
				e.wg.Go(func() { e.offer(c, "bridge", p.entry.Name) })
			} else {
				e.offer(c, "bridge", p.entry.Name)
			}
			wait = time.Second
			continue
		}
		p.failures.Add(1)
		select {
		case <-e.ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(15*time.Second, 2*wait)
	}
}
func (e *Endpoint) offer(c net.Conn, path, region string) {
	raw := &routed{c, path, region}
	tc := e.serverTLS
	p, punch := c.(*punchRoute)
	if punch {
		tc = tc.Clone()
		tc.NextProtos = []string{diagnosticProtocolV2, diagnosticProtocol, "http/1.1"}
	}
	inner := tls.Server(raw, tc)
	if punch {
		_ = c.SetDeadline(time.Now().Add(8 * time.Second))
		if inner.HandshakeContext(e.ctx) != nil {
			c.Close()
			return
		}
		if protocol := inner.ConnectionState().NegotiatedProtocol; protocol == diagnosticProtocol || protocol == diagnosticProtocolV2 {
			defer c.Close()
			e.answerDiagnostic(inner, p)
			return
		}
		if p.hostUpgrade(e, inner) != nil {
			c.Close()
			return
		}
		_ = c.SetDeadline(time.Time{})
		if p.direct {
			raw.path = "p2p"
			raw.region = ""
		}
	}
	select {
	case e.incoming <- inner:
	case <-e.ctx.Done():
		c.Close()
	}
}
func (e *Endpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hijack, ok := w.(http.Hijacker)
	if !ok || Path(r) != "" || r.Header.Get("Upgrade") != "banyan/1" || r.Method != "GET" {
		http.Error(w, "upgrade required", 426)
		return
	}
	conn, rw, err := hijack.Hijack()
	if err != nil {
		return
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: banyan/1\r\n\r\n"); err != nil || rw.Flush() != nil {
		conn.Close()
		return
	}
	_ = conn.SetDeadline(time.Time{})
	e.offer(wrapBufferedConn(conn, rw.Reader), "direct", "")
}
func (e *Endpoint) Accept() (net.Conn, error) {
	select {
	case conn := <-e.incoming:
		return conn, nil
	case <-e.ctx.Done():
		return nil, net.ErrClosed
	}
}
func (e *Endpoint) Addr() net.Addr { return &net.TCPAddr{} }
func (e *Endpoint) Close() error   { e.cancel(); return nil }
func (e *Endpoint) Stop() {
	e.cancel()
	if e.server != nil {
		_ = e.server.Close()
	}
	e.wg.Wait()
}
