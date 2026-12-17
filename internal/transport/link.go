package transport

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"time"

	"banyan/internal/protocol"
)

const (
	queueLimit   = MaxMessageSize
	controlLimit = 1 << 20
	writeTimeout = 60 * time.Second
)

var ErrFull = errors.New("transport queue full")

type queued struct {
	msg  protocol.Envelope
	at   time.Time
	size int64
}

type lane struct {
	items chan queued
	bytes atomic.Int64
	limit int64
}

type Link struct {
	conn                   Conn
	packets                packetConn
	chunkSize              int
	cache                  *ResumeCache
	owner                  string
	regular, control       lane
	ackIn, ackOut          chan []byte
	maxWait                atomic.Int64
	rate                   atomic.Uint64
	dispatches             atomic.Int64
	drops, chunks, resumed atomic.Uint64
}

func NewLink(c Conn, n protocol.Negotiation, cache *ResumeCache, owner string) *Link {
	l := &Link{conn: c, owner: owner,
		regular: lane{items: make(chan queued, 256), limit: queueLimit},
		control: lane{items: make(chan queued, 64), limit: controlLimit},
		ackIn:   make(chan []byte, window+1), ackOut: make(chan []byte, window+1),
	}
	if n.ChunkSize > 0 && SupportsBinary(c) {
		l.chunkSize = n.ChunkSize
		l.packets = c.(packetConn)
		if slices.Contains(n.Features, protocol.Resume) {
			l.cache = cache
		}
	}
	return l
}

func (l *Link) Stats() protocol.TransportStats {
	return protocol.TransportStats{
		BytesPerSec: l.rate.Load(),
		QueuedBytes: l.regular.bytes.Load() + l.control.bytes.Load(),
		MaxWaitMS:   l.maxWait.Load(), Drops: l.drops.Load(),
		SentChunks: l.chunks.Load(), ResumedBytes: l.resumed.Load(),
	}
}

// ReserveReplay accounts for lazy replay before publishing the connection.
func (l *Link) ReserveReplay(count int) { l.dispatches.Add(int64(count)) }

func isDispatch(kind protocol.MessageType) bool {
	return kind == protocol.DispatchJob || kind == protocol.PluginCall
}

// Send never waits on socket I/O. Callers must close on reliable queue
// exhaustion so normal registration recovery can reconcile durable work.
func (l *Link) Send(msg protocol.Envelope) error {
	q := &l.regular
	switch msg.Type {
	case protocol.Heartbeat, protocol.KillSwitch, protocol.CancelJob:
		q = &l.control
	case protocol.JobAckMessage:
		// A result ACK must not overtake a queued dispatch: it removes the
		// worker's deduplication record, including pre-execution cancellations.
		if l.dispatches.Load() == 0 {
			q = &l.control
		}
	}
	if isDispatch(msg.Type) {
		l.dispatches.Add(1)
	}
	size := int64(len(msg.Payload) + len(msg.NodeID) + len(msg.RequestID) + len(msg.Type) + 128)
	// Live logs are best effort. Leave room for the result and RPC replies.
	if msg.Type == protocol.JobLogChunk && (len(q.items) >= cap(q.items)/2 || q.bytes.Load()+size > q.limit/2) {
		l.drops.Add(1)
		return nil
	}
	if q.bytes.Add(size) <= q.limit {
		select {
		case q.items <- queued{msg, time.Now(), size}:
			return nil
		default:
		}
	}
	q.bytes.Add(-size)
	if isDispatch(msg.Type) {
		l.dispatches.Add(-1)
	}
	l.drops.Add(1)
	if msg.Type == protocol.JobLogChunk {
		return nil
	}
	return ErrFull
}

func (l *Link) take(q *lane, item queued) protocol.Envelope {
	q.bytes.Add(-item.size)
	wait := time.Since(item.at).Milliseconds()
	for old := l.maxWait.Load(); wait > old && !l.maxWait.CompareAndSwap(old, wait); old = l.maxWait.Load() {
	}
	return item.msg
}

func (l *Link) write(buf []byte, bin bool, timeout time.Duration) error {
	if len(buf) > MaxMessageSize {
		return errors.New("message exceeds transport limit")
	}
	if err := l.conn.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	defer l.conn.SetWriteDeadline(time.Time{})
	if bin {
		return l.packets.WriteBinary(buf)
	}
	return l.conn.WriteText(buf)
}

func (l *Link) text(msg protocol.Envelope) error {
	buf, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	timeout := writeTimeout
	if msg.Type == protocol.JobLogChunk {
		timeout = 2 * time.Second
	}
	return l.write(buf, false, timeout)
}

// WriteLoop is the only writer after registration. Replay is lazy and precedes
// the regular queue. The caller closes the underlying connection on failure.
func (l *Link) WriteLoop(done <-chan struct{}, replay func() (protocol.Envelope, bool, error)) error {
	for {
		select {
		case <-done:
			return nil
		case ack := <-l.ackOut:
			if err := l.write(ack, true, writeTimeout); err != nil {
				return err
			}
			continue
		case ctrl := <-l.control.items:
			if err := l.text(l.take(&l.control, ctrl)); err != nil {
				return err
			}
			continue
		default:
		}
		if replay != nil {
			msg, ok, err := replay()
			if err != nil {
				return err
			}
			if ok {
				if err = l.message(done, msg); err != nil {
					return err
				}
				continue
			}
			replay = nil
		}
		select {
		case <-done:
			return nil
		case ack := <-l.ackOut:
			if err := l.write(ack, true, writeTimeout); err != nil {
				return err
			}
		case ctrl := <-l.control.items:
			if err := l.text(l.take(&l.control, ctrl)); err != nil {
				return err
			}
		case item := <-l.regular.items:
			if err := l.message(done, l.take(&l.regular, item)); err != nil {
				return err
			}
		case <-l.ackIn:
			return errChunk
		}
	}
}

func (l *Link) message(done <-chan struct{}, msg protocol.Envelope) error {
	if isDispatch(msg.Type) {
		defer l.dispatches.Add(-1)
	}
	if l.packets == nil || len(msg.Payload) <= l.chunkSize {
		return l.text(msg)
	}
	// A replay has a new envelope timestamp. Hash the stable body only.
	stamp := msg.Timestamp
	msg.Timestamp = time.Time{}
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(raw) > MaxMessageSize {
		return errChunk
	}
	data := pack(raw)
	id := sha256.Sum256(data)
	start := binary.BigEndian.AppendUint64(frame(beginFrame, id, len(data)), uint64(stamp.UnixNano()))
	if err = l.write(start, true, writeTimeout); err != nil {
		return err
	}
	sent, acked := -1, -1
	started := time.Now()
	var offset int
	timer := time.NewTimer(writeTimeout)
	defer timer.Stop()
	for acked < len(data) {
		// Service urgent messages between bounded writes, even with a full window.
		select {
		case <-done:
			return io.EOF
		case <-timer.C:
			return errors.New("transfer acknowledgement timeout")
		case ack := <-l.ackOut:
			if err = l.write(ack, true, writeTimeout); err != nil {
				return err
			}
		case ctrl := <-l.control.items:
			if err = l.text(l.take(&l.control, ctrl)); err != nil {
				return err
			}
		case ack := <-l.ackIn:
			off := int(binary.BigEndian.Uint32(ack[headerSize-4:]))
			if digest(ack[1:]) != id || off <= acked || off > len(data) {
				return errChunk
			}
			if sent < 0 {
				if off >= len(data) || off > 0 && l.cache == nil {
					return errChunk
				}
				sent = off
				offset = off
				l.resumed.Add(uint64(off))
			} else if off > sent || off != min(len(data), acked+l.chunkSize) {
				return errChunk
			}
			acked = off
			timer.Reset(writeTimeout)
		case <-ready(sent >= 0 && sent < len(data) && sent-acked < window*l.chunkSize && len(l.control.items) == 0 && len(l.ackOut) == 0):
			end := min(len(data), sent+l.chunkSize)
			buf := append(frame(dataFrame, id, sent), data[sent:end]...)
			if err = l.write(buf, true, writeTimeout); err != nil {
				return err
			}
			l.chunks.Add(1)
			sent = end
		}
	}
	sample := uint64(float64(len(data)-offset) / max(time.Since(started).Seconds(), 0.000001))
	if old := l.rate.Load(); old != 0 {
		sample = (3*old + sample) / 4
	}
	l.rate.Store(sample)
	return nil
}

var immediate = func() chan struct{} { ch := make(chan struct{}); close(ch); return ch }()

func ready(ok bool) <-chan struct{} {
	if ok {
		return immediate
	}
	return nil
}

// Reader reassembles one incoming transfer while passing through controls.
// The session owns the reader and must call Release on exit.
type Reader struct {
	*Link
	current *partial
}

func (r *Reader) Release() {
	if r.current != nil && r.cache != nil {
		r.cache.keep(r.current)
	}
	r.current = nil
}

func (r *Reader) Read() (protocol.Envelope, error) {
	var msg protocol.Envelope
	for {
		var data []byte
		var bin bool
		var err error
		if r.packets == nil {
			data, err = r.conn.ReadText()
		} else {
			data, bin, err = r.packets.ReadPacket()
		}
		if err != nil {
			return msg, err
		}
		if !bin {
			err = json.Unmarshal(data, &msg)
			return msg, err
		}
		if len(data) < headerSize {
			return msg, errChunk
		}
		id := digest(data[1:])
		off := int(binary.BigEndian.Uint32(data[headerSize-4:]))
		body := data[headerSize:]
		switch data[0] {
		case ackFrame:
			if len(body) != 0 {
				return msg, errChunk
			}
			select {
			case r.ackIn <- data:
			default:
				return msg, errChunk
			}
			continue
		case beginFrame:
			if r.current != nil || len(body) != 8 || off <= 0 || off > MaxMessageSize {
				return msg, errChunk
			}
			key := partialKey{r.owner, id}
			if r.cache != nil {
				r.current = r.cache.take(key)
			}
			if r.current == nil || r.current.total != off {
				r.current = &partial{key: key, total: off}
			}
			r.current.stamp = time.Unix(0, int64(binary.BigEndian.Uint64(body))).UTC()
		case dataFrame:
			p := r.current
			if p == nil || p.key.Digest != id || off != len(p.data) || len(body) != min(r.chunkSize, p.total-off) {
				return msg, errChunk
			}
			p.data = append(p.data, body...)
		default:
			return msg, errChunk
		}
		p := r.current
		complete := len(p.data) == p.total
		if complete {
			r.current = nil
			if sha256.Sum256(p.data) != id {
				return msg, errChunk
			}
			raw, err := unpack(p.data)
			if err != nil {
				return msg, err
			}
			if err = json.Unmarshal(raw, &msg); err != nil {
				return msg, err
			}
			msg.Timestamp = p.stamp
		}
		select {
		case r.ackOut <- frame(ackFrame, id, len(p.data)):
		default:
			return msg, errChunk
		}
		if complete {
			return msg, nil
		}
	}
}
