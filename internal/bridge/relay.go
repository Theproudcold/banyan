package bridge

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	hostMode   byte = 'H'
	mobileMode byte = 'M'
	joinMode   byte = 'J'
	waiting    byte = 'W'
	ready      byte = 'R'
)

type route struct {
	enabled atomic.Bool
	clients chan net.Conn
	mobile  chan net.Conn
	slots   chan struct{}
}
type Relay struct {
	routes                map[string]*route
	mu                    sync.Mutex
	ips                   map[string]int
	total, maximum, perIP int
}

func NewRelay(pins []string, maximum, perIP, perHub int) (*Relay, error) {
	if len(pins) == 0 || maximum < 2 || perIP < 1 || perHub < 1 || perHub > maximum {
		return nil, errors.New("invalid bridge allowlist or capacity")
	}
	r := &Relay{routes: make(map[string]*route), ips: make(map[string]int), maximum: maximum, perIP: perIP}
	for _, pin := range pins {
		if !ValidPin(pin) {
			return nil, errors.New("expected Hub fingerprint in --allow-hub")
		}
		r.routes[pin] = &route{clients: make(chan net.Conn), mobile: make(chan net.Conn), slots: make(chan struct{}, perHub)}
	}
	return r, nil
}

func (r *Relay) reserve(ip string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.total >= r.maximum || r.ips[ip] >= r.perIP {
		return false
	}
	r.total++
	r.ips[ip]++
	return true
}
func (r *Relay) release(ip string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.total--
	r.ips[ip]--
	if r.ips[ip] == 0 {
		delete(r.ips, ip)
	}
}

func (r *Relay) Serve(ctx context.Context, ln net.Listener, cfg *tls.Config) error {
	return r.accept(ctx, ln, func(ctx context.Context, raw net.Conn) {
		c := tls.Server(raw, cfg)
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		if c.HandshakeContext(ctx) == nil {
			r.handle(ctx, c)
		}
	})
}

// ServeMobile passes TLS bytes to one allowlisted Hub. The relay never
// terminates browser TLS or parses cookies, HTTP paths or commands.
func (r *Relay) ServeMobile(ctx context.Context, ln net.Listener, pin string) error {
	rt := r.routes[pin]
	if rt == nil {
		ln.Close()
		return errors.New("mobile Hub not on allowlist")
	}
	rt.enabled.Store(true)
	defer rt.enabled.Store(false)
	return r.accept(ctx, ln, func(ctx context.Context, conn net.Conn) {
		r.join(ctx, conn, rt, rt.mobile)
	})
}

func (r *Relay) accept(ctx context.Context, ln net.Listener, serve func(context.Context, net.Conn)) error {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	var wg sync.WaitGroup
	defer func() { cancel(); _ = ln.Close(); stop(); wg.Wait() }()
	for {
		raw, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		ip, _, _ := net.SplitHostPort(raw.RemoteAddr().String())
		if !r.reserve(ip) {
			_ = raw.Close()
			continue
		}
		wg.Go(func() {
			defer r.release(ip)
			defer raw.Close()
			interrupt := context.AfterFunc(ctx, func() { _ = raw.Close() })
			defer interrupt()
			serve(ctx, raw)
		})
	}
}

func proof(state tls.ConnectionState) ([]byte, error) {
	return hostProof(state, hostMode)
}
func hostProof(state tls.ConnectionState, mode byte) ([]byte, error) {
	if mode == mobileMode {
		return state.ExportKeyingMaterial("EXPORTER-Banyan-Mobile-Host-v1", nil, 32)
	}
	return state.ExportKeyingMaterial("EXPORTER-Banyan-Bridge-Host-v1", nil, 32)
}

func (r *Relay) handle(ctx context.Context, c *tls.Conn) {
	var hello [33]byte
	if _, err := io.ReadFull(c, hello[:]); err != nil {
		return
	}
	switch hello[0] {
	case hostMode, mobileMode:
		pub := ed25519.PublicKey(hello[1:])
		rt := r.routes[fingerprint(pub)]
		if rt == nil {
			return
		}
		clients := rt.clients
		if hello[0] == mobileMode {
			if !rt.enabled.Load() {
				return
			}
			clients = rt.mobile
		}
		challenge, err := hostProof(c.ConnectionState(), hello[0])
		var sig [64]byte
		if err != nil {
			return
		}
		if _, err = io.ReadFull(c, sig[:]); err != nil || !ed25519.Verify(pub, challenge, sig[:]) {
			return
		}
		// A host reserves a small pool of outbound sockets. Each one accepts
		// exactly one client, with keepalives only until pairing.
		ticker := time.NewTicker(12 * time.Second)
		defer ticker.Stop()
		for {
			_ = c.SetDeadline(time.Now().Add(20 * time.Second))
			if _, err := c.Write([]byte{waiting}); err != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				continue
			case client := <-clients:
				defer client.Close()
				if _, err := c.Write([]byte{ready}); err != nil {
					return
				}
				if hello[0] == hostMode {
					if _, err := client.Write([]byte{ready}); err != nil {
						return
					}
				}
				_ = c.SetDeadline(time.Time{})
				_ = client.SetDeadline(time.Time{})
				done := make(chan struct{})
				go func() { defer close(done); _, _ = io.Copy(client, c); _ = client.Close() }()
				_, _ = io.Copy(c, client)
				_ = c.Close()
				<-done
				return
			}
		}
	case joinMode:
		rt := r.routes[hex.EncodeToString(hello[1:])]
		if rt == nil {
			return
		}
		r.join(ctx, c, rt, rt.clients)
	}
}

func (r *Relay) join(ctx context.Context, c net.Conn, rt *route, clients chan net.Conn) {
	select {
	case rt.slots <- struct{}{}:
	default:
		return
	}
	defer func() { <-rt.slots }()
	paired := &pairedConn{Conn: c, done: make(chan struct{})}
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
		return
	case clients <- paired:
	}
	select {
	case <-paired.done:
	case <-ctx.Done():
	}
}

type pairedConn struct {
	net.Conn
	done chan struct{}
	once sync.Once
}

func (p *pairedConn) Close() error {
	p.once.Do(func() { close(p.done) })
	return nil // the joining goroutine owns the underlying socket
}
