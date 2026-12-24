package ws

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"sync"
	"time"
)

const PathHeader = "X-Banyan-Path"
const PathRequest = "offer-v1"
const barrier = "BANYAN-MOVE/1 "

// PathConn keeps a single transport.Link and reader across a handover.
// A reserved non-JSON text message is the last frame on each old stream.
// Writers never retransmit a frame. Each reader drains its old stream up
// to that barrier before reading anything from the new one.
type PathConn struct {
	session         string
	writers         sync.Mutex
	mu              sync.Mutex
	active          *Conn
	pending         *Conn
	marker          string
	sending         bool
	switched        bool
	closed          bool
	readBy, writeBy time.Time
	expire          *time.Timer
	onMove          func()
}

func NewPathConn(c *Conn, session string) *PathConn { return &PathConn{active: c, session: session} }
func (p *PathConn) Session() string                 { return p.session }
func (p *PathConn) Switched() bool                  { p.mu.Lock(); defer p.mu.Unlock(); return p.switched || p.closed }

func (p *PathConn) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	if p.expire != nil {
		p.expire.Stop()
	}
	old, next := p.active, p.pending
	p.mu.Unlock()
	if next != nil {
		next.Close()
	}
	return old.Close()
}

func (p *PathConn) SetReadDeadline(t time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.readBy = t
	return p.active.SetReadDeadline(t)
}

func (p *PathConn) SetWriteDeadline(t time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.writeBy = t
	if p.sending {
		return p.pending.SetWriteDeadline(t)
	}
	return p.active.SetWriteDeadline(t)
}

func (p *PathConn) write(send func(*Conn) error) error {
	p.writers.Lock()
	defer p.writers.Unlock()
	p.mu.Lock()
	c := p.active
	if p.sending {
		c = p.pending
	}
	p.mu.Unlock()
	return send(c)
}
func (p *PathConn) WriteText(b []byte) error {
	return p.write(func(c *Conn) error { return c.WriteText(b) })
}
func (p *PathConn) WriteBinary(b []byte) error {
	return p.write(func(c *Conn) error { return c.WriteBinary(b) })
}
func (p *PathConn) WriteCloseCode(code uint16) error {
	return p.write(func(c *Conn) error { return c.WriteCloseCode(code) })
}

// Offer is called on the Hub only after both the device credential and
// registration ID have been matched. A failed probe leaves active I/O alone.
func (p *PathConn) Offer(next *Conn, onMove func()) error {
	marker := barrier + rand.Text()
	p.mu.Lock()
	if p.closed || p.pending != nil || p.switched || p.active.client {
		p.mu.Unlock()
		return errors.New("path no longer eligible")
	}
	p.pending, p.marker, p.onMove = next, marker, onMove
	p.expire = time.AfterFunc(45*time.Second, func() { p.discard(next) })
	p.mu.Unlock()
	_ = next.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := next.WriteText([]byte(marker)); err != nil {
		p.discard(next)
		return err
	}
	return nil
}

func (p *PathConn) discard(next *Conn) {
	p.mu.Lock()
	if p.pending != next || p.sending {
		p.mu.Unlock()
		return
	}
	p.expire.Stop()
	p.pending, p.marker, p.onMove = nil, "", nil
	p.mu.Unlock()
	next.Close()
}

// Promote waits for proof that the Hub has attached this socket, then
// serializes the outgoing barrier with all regular writes.
func (p *PathConn) Promote(ctx context.Context, next *Conn) error {
	deadline := time.Now().Add(5 * time.Second)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	_ = next.SetReadDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { next.Close() })
	ready, err := next.ReadText()
	if !stop() || ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	marker := string(ready)
	if !strings.HasPrefix(marker, barrier) || len(marker) <= len(barrier) || len(marker) > 128 {
		return errors.New("invalid path acknowledgement")
	}
	p.writers.Lock()
	defer p.writers.Unlock()
	// A previous large write can outlive the candidate's dial budget.
	// Never commit a barrier for an expired offer.
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	if p.closed || p.pending != nil || p.switched || !p.active.client {
		p.mu.Unlock()
		return errors.New("path no longer eligible")
	}
	old := p.active
	p.pending, p.marker = next, marker
	p.mu.Unlock()
	_ = old.SetWriteDeadline(time.Now().Add(8 * time.Second))
	if err = old.WriteText(ready); err != nil {
		p.Close()
		return err
	}
	p.mu.Lock()
	p.sending = true
	_ = next.SetWriteDeadline(p.writeBy)
	p.mu.Unlock()
	return nil
}

func (p *PathConn) ReadText() ([]byte, error) {
	b, bin, err := p.ReadPacket()
	if bin {
		return nil, errors.New("unexpected binary packet")
	}
	return b, err
}

func (p *PathConn) ReadPacket() ([]byte, bool, error) {
	for {
		p.mu.Lock()
		current := p.active
		p.mu.Unlock()
		data, bin, err := current.ReadPacket()
		if err != nil || bin || len(data) < len(barrier) || string(data[:len(barrier)]) != barrier {
			return data, bin, err
		}
		if err = p.cross(current, string(data)); err != nil {
			p.Close()
			return nil, false, err
		}
	}
}

func (p *PathConn) cross(old *Conn, marker string) error {
	p.writers.Lock()
	defer p.writers.Unlock()
	p.mu.Lock()
	if p.closed || p.pending == nil || p.marker != marker || p.active != old || p.sending != old.client {
		p.mu.Unlock()
		return errors.New("unexpected path barrier")
	}
	if p.expire != nil {
		p.expire.Stop()
	}
	p.sending = true
	next, notify := p.pending, p.onMove
	p.mu.Unlock()
	if !old.client {
		_ = old.SetWriteDeadline(time.Now().Add(8 * time.Second))
		if err := old.WriteText([]byte(marker)); err != nil {
			return err
		}
	}
	p.mu.Lock()
	_ = next.SetReadDeadline(p.readBy)
	_ = next.SetWriteDeadline(p.writeBy)
	p.active, p.pending, p.marker, p.onMove = next, nil, "", nil
	p.sending, p.switched = false, true
	p.mu.Unlock()
	old.Close()
	if notify != nil {
		notify()
	}
	return nil
}
