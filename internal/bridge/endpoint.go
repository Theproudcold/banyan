package bridge

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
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

func Region(ctx context.Context) string { v, _ := ctx.Value(regionKey{}).(string); return v }

type RegionStatus struct {
	config.BridgeRegion
	Ready       bool   `json:"ready"`
	MobileReady bool   `json:"mobile_ready,omitempty"`
	HandshakeMS int64  `json:"handshake_ms,omitempty"`
	Failures    uint64 `json:"failures,omitempty"`
}
type regionPool struct {
	entry          config.BridgeRegion
	active, mobile atomic.Int32
	latency        atomic.Int64
	failures       atomic.Uint64
}

func Path(r *http.Request) string {
	return ContextPath(r.Context())
}
func ContextPath(ctx context.Context) string {
	path, _ := ctx.Value(endpointKey{}).(string)
	return path
}

type Endpoint struct {
	id        *Identity
	ctx       context.Context
	cancel    context.CancelFunc
	server    *http.Server
	incoming  chan net.Conn
	wg        sync.WaitGroup
	pools     []*regionPool
	mobileTLS *tls.Config
}

func NewEndpoint(cfg config.Config) (*Endpoint, error) {
	regions, err := cfg.Regions()
	if err != nil {
		return nil, err
	}
	var mobileTLS *tls.Config
	if cfg.MobileURL != "" {
		cert, key := cfg.MobileCert, cfg.MobileKey
		if cert == "" && key == "" {
			cert, key = cfg.TLSCert, cfg.TLSKey
		}
		if cert == "" || key == "" {
			return nil, errors.New("mobile_url requires mobile_cert and mobile_key, or Hub TLS")
		}
		if len(regions) == 0 && (cfg.TLSCert == "" || cfg.TLSKey == "") {
			return nil, errors.New("configure Hub HTTPS or a bridge for mobile access")
		}
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return nil, err
		}
		origin, err := url.Parse(cfg.MobileURL)
		if err != nil || pair.Leaf == nil || pair.Leaf.VerifyHostname(origin.Hostname()) != nil {
			return nil, errors.New("mobile certificate does not cover mobile_url")
		}
		if time.Now().Before(pair.Leaf.NotBefore) || time.Now().After(pair.Leaf.NotAfter) {
			return nil, errors.New("mobile certificate is outside its validity period")
		}
		mobileTLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}, SessionTicketsDisabled: true}
	}
	id, err := LoadIdentity(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &Endpoint{id: id, ctx: ctx, cancel: cancel, incoming: make(chan net.Conn), mobileTLS: mobileTLS}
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
		list = append(list, RegionStatus{BridgeRegion: p.entry, Ready: p.active.Load() > 0, MobileReady: p.mobile.Load() > 0, HandshakeMS: p.latency.Load(), Failures: p.failures.Load()})
	}
	return list
}
func (e *Endpoint) Start(cfg config.Config, handler http.Handler) {
	tc := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{e.id.cert}, ClientAuth: tls.RequireAnyClientCert, SessionTicketsDisabled: true}
	tc.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		if raw, ok := hello.Conn.(*routed); ok && raw.path == "mobile" {
			return e.mobileTLS, nil
		}
		return nil, nil
	}
	limited := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if Path(r) == "mobile" && !strings.HasPrefix(r.URL.Path, "/mobile/") {
			http.NotFound(w, r)
			return
		}
		handler.ServeHTTP(w, r)
	})
	e.server = &http.Server{Handler: limited, ReadHeaderTimeout: 8 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			raw := c.(*tls.Conn).NetConn().(*routed)
			return context.WithValue(context.WithValue(ctx, endpointKey{}, raw.path), regionKey{}, raw.region)
		}}
	e.wg.Go(func() { _ = e.server.Serve(tls.NewListener(e, tc)) })
	for _, pool := range e.pools {
		for range 2 {
			e.wg.Go(func() { e.listenRelay(cfg, pool, hostMode) })
			if e.mobileTLS != nil {
				e.wg.Go(func() { e.listenRelay(cfg, pool, mobileMode) })
			}
		}
	}
}

func (e *Endpoint) listenRelay(cfg config.Config, p *regionPool, mode byte) {
	active, path := &p.active, "bridge"
	if mode == mobileMode {
		active, path = &p.mobile, "mobile"
	}
	wait := time.Second
	for e.ctx.Err() == nil {
		start := time.Now()
		c, err := dialRoute(e.ctx, p.entry.Addr, cfg.BridgeCA, e.id, "", func() func() {
			if mode == hostMode {
				p.latency.Store(max(1, time.Since(start).Milliseconds()))
			}
			active.Add(1)
			wait = time.Second
			return func() { active.Add(-1) }
		}, mode)
		if err == nil {
			e.offer(c, path, p.entry.Name)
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
	select {
	case e.incoming <- &routed{c, path, region}:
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
	e.offer(conn, "direct", "")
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
