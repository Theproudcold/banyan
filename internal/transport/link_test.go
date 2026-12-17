package transport

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"banyan/internal/protocol"
)

func largeMessage(t *testing.T) protocol.Envelope {
	t.Helper()
	msg, err := protocol.NewEnvelope(protocol.DispatchJob, "one", "runner", map[string]any{"data": bytes.Repeat([]byte{255, 0, 127, 55}, 512<<10)})
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

type testEndpoint struct {
	*Link
	messages chan protocol.Envelope
	errors   chan error
}

func endpoints(t *testing.T, n protocol.Negotiation, cache *ResumeCache) (*testEndpoint, *testEndpoint, func()) {
	a, b := net.Pipe()
	var wg sync.WaitGroup
	done := make(chan struct{})
	launch := func(c net.Conn) *testEndpoint {
		st := &StdioConn{reader: bufio.NewReader(c), writer: c, closer: c.Close}
		link := NewLink(st, n, cache, "runner")
		ep := &testEndpoint{link, make(chan protocol.Envelope, 8), make(chan error, 2)}
		wg.Go(func() { ep.errors <- link.WriteLoop(done, nil) })
		wg.Go(func() {
			r := Reader{Link: link}
			defer r.Release()
			for {
				msg, err := r.Read()
				if err != nil {
					ep.errors <- err
					return
				}
				select {
				case ep.messages <- msg:
				case <-done:
					return
				}
			}
		})
		return ep
	}
	stop := sync.OnceFunc(func() { close(done); a.Close(); b.Close(); wg.Wait() })
	t.Cleanup(stop)
	return launch(a), launch(b), stop
}

func (ep *testEndpoint) expect(t *testing.T, msg protocol.Envelope) {
	t.Helper()
	select {
	case got := <-ep.messages:
		if got.Type != msg.Type || !bytes.Equal(got.Payload, msg.Payload) || !got.Timestamp.Equal(msg.Timestamp) {
			t.Fatalf("unexpected %s (%d bytes)", got.Type, len(got.Payload))
		}
	case err := <-ep.errors:
		t.Fatal(err)
	case <-time.After(4 * time.Second):
		t.Fatal("transfer stalled")
	}
}

func TestDuplexAndLegacy(t *testing.T) {
	msg := largeMessage(t)
	for _, n := range []protocol.Negotiation{protocol.Offer(), {}} {
		a, b, stop := endpoints(t, n, new(ResumeCache))
		if err := a.Send(msg); err != nil {
			t.Fatal(err)
		}
		if err := b.Send(msg); err != nil {
			t.Fatal(err)
		}
		b.expect(t, msg)
		a.expect(t, msg)
		stop()
		if (a.Stats().SentChunks > 0) != (n.ChunkSize > 0) {
			t.Fatalf("unexpected framing: %+v", a.Stats())
		}
	}
}

func TestResumeAcrossRegistrations(t *testing.T) {
	msg := largeMessage(t)
	n := protocol.Offer()
	cache := new(ResumeCache)
	stable := msg
	stable.Timestamp = time.Time{}
	raw, _ := json.Marshal(stable)
	data := pack(raw)
	if len(data) >= len(raw) {
		t.Fatal("base64 data was not packed")
	}
	hash := sha256.Sum256(data)
	// Drop the first connection after one received, acknowledged chunk.
	start := binary.BigEndian.AppendUint64(frame(beginFrame, hash, len(data)), 0)
	first := append(frame(dataFrame, hash, 0), data[:n.ChunkSize]...)
	fake := &packetSource{frames: [][]byte{start, first}}
	reader := Reader{Link: NewLink(fake, n, cache, "runner")}
	if _, err := reader.Read(); !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}
	reader.Release()
	if p := cache.take(partialKey{"other", hash}); p != nil {
		t.Fatal("partial crossed peers")
	}
	msg.Timestamp = time.Now().UTC()
	a, b, stop := endpoints(t, n, cache)
	if err := a.Send(msg); err != nil {
		t.Fatal(err)
	}
	b.expect(t, msg)
	stop()
	if got := a.Stats().ResumedBytes; got != uint64(n.ChunkSize) {
		t.Fatalf("resumed %d", got)
	}
}

type packetSource struct {
	Conn
	frames [][]byte
}

func (s *packetSource) ReadPacket() ([]byte, bool, error) {
	if len(s.frames) == 0 {
		return nil, false, net.ErrClosed
	}
	data := s.frames[0]
	s.frames = s.frames[1:]
	return data, true, nil
}
func (s *packetSource) WriteBinary([]byte) error { return nil }

func TestRejectCorruptOrOutOfOrder(t *testing.T) {
	hash := sha256.Sum256([]byte("abc"))
	start := binary.BigEndian.AppendUint64(frame(beginFrame, hash, 3), 0)
	for _, frames := range [][][]byte{
		{start, append(frame(dataFrame, hash, 0), "bad"...)},
		{start, append(frame(dataFrame, hash, 1), "bc"...)},
		{start, start},
		{frame(ackFrame, hash, 0)[:6]},
		{binary.BigEndian.AppendUint64(frame(beginFrame, hash, MaxMessageSize+1), 0)},
	} {
		r := Reader{Link: NewLink(&packetSource{frames: frames}, protocol.Offer(), new(ResumeCache), "a")}
		if _, err := r.Read(); !errors.Is(err, errChunk) {
			t.Fatalf("invalid transfer accepted: %v", err)
		}
	}
}

func TestQueueReservationAndAckOrder(t *testing.T) {
	l := NewLink(nil, protocol.Negotiation{}, nil, "")
	l.regular.limit = 256
	if err := l.Send(protocol.Envelope{Type: protocol.DispatchJob}); err != nil {
		t.Fatal(err)
	}
	if err := l.Send(protocol.Envelope{Type: protocol.DispatchJob}); !errors.Is(err, ErrFull) {
		t.Fatal("queue over budget")
	}
	if err := l.Send(protocol.Envelope{Type: protocol.CancelJob}); err != nil {
		t.Fatal(err)
	}
	if err := l.Send(protocol.Envelope{Type: protocol.JobLogChunk}); err != nil {
		t.Fatal(err)
	}
	if l.Stats().Drops != 2 || len(l.control.items) != 1 {
		t.Fatal(l.Stats())
	}
	l.regular.limit = 1024
	if err := l.Send(protocol.Envelope{Type: protocol.JobAckMessage}); err != nil {
		t.Fatal(err)
	}
	if len(l.regular.items) != 2 {
		t.Fatal("result ACK bypassed pending dispatch")
	}
}

func TestControlDeliveryDuringStalledTransfer(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	conn := &StdioConn{reader: bufio.NewReader(a), writer: a, closer: a.Close}
	remote := &StdioConn{reader: bufio.NewReader(b), writer: b, closer: b.Close}
	link := NewLink(conn, protocol.Offer(), new(ResumeCache), "runner")
	done := make(chan struct{})
	stopped := make(chan error, 1)
	go func() { stopped <- link.WriteLoop(done, nil) }()
	defer func() { close(done); a.Close(); <-stopped }()
	if err := link.Send(largeMessage(t)); err != nil {
		t.Fatal(err)
	}
	_ = b.SetReadDeadline(time.Now().Add(3 * time.Second))
	start, bin, err := remote.ReadPacket()
	if err != nil || !bin || start[0] != beginFrame {
		t.Fatalf("begin: %v", err)
	}
	// Withhold the first ACK. The data writer must still service controls.
	for _, kind := range []protocol.MessageType{protocol.CancelJob, protocol.Heartbeat, protocol.KillSwitch} {
		if err := link.Send(protocol.Envelope{Type: kind}); err != nil {
			t.Fatal(err)
		}
		_ = b.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		raw, err := remote.ReadText()
		var got protocol.Envelope
		if err != nil || json.Unmarshal(raw, &got) != nil || got.Type != kind {
			t.Fatalf("blocked %s: %v", kind, err)
		}
	}
}

func TestPackedStrings(t *testing.T) {
	s := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xff}, 4097))
	raw, _ := json.Marshal([]string{s, s, "quoted \"text\"", "中文"})
	got, err := unpack(pack(raw))
	if err != nil || !bytes.Equal(got, raw) {
		t.Fatal("packing changed the message")
	}
	for _, bad := range [][]byte{{0xff}, {0xff, 255, 255, 255, 255}, {0xff, 0, 0, 0, 1}} {
		if _, err := unpack(bad); err == nil {
			t.Fatal("malformed packet accepted")
		}
	}
}
