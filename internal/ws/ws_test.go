package ws

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func startServer(t *testing.T, token string, handle func(*Conn) error) (string, <-chan error) {
	t.Helper()
	done := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token != "" && r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		conn, err := Upgrade(w, r)
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		done <- handle(conn)
	}))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http"), done
}

func dialTest(t *testing.T, address string, headers http.Header) *Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, err := Dial(ctx, address, headers)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return conn
}

func waitServer(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("server did not finish")
	}
}

func TestDialUpgradeTextAndAuth(t *testing.T) {
	sizes := []int{0, 10, 125, 126, 4096, 4097, 65535, 65536, 128*1024 + 7}
	address, done := startServer(t, "secret", func(conn *Conn) error {
		for range sizes {
			data, err := conn.ReadText()
			if err != nil {
				return err
			}
			if err := conn.WriteText(data); err != nil {
				return err
			}
		}
		return nil
	})
	for _, header := range []http.Header{nil, {"Authorization": {"Bearer invalid"}}} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		conn, err := Dial(ctx, address, header)
		cancel()
		if conn != nil || err == nil || !strings.Contains(err.Error(), "401") {
			t.Fatalf("wanted unauthorized handshake, got %v %v", conn, err)
		}
	}
	conn := dialTest(t, address, http.Header{"authorization": {"Bearer secret"}})
	for _, size := range sizes {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			payload := bytes.Repeat([]byte("abcd1234XYZ"), (size+10)/11)[:size]
			want := bytes.Clone(payload)
			if err := conn.WriteText(payload); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(payload, want) {
				t.Fatal("WriteText modified its input")
			}
			got, err := conn.ReadText()
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("expected %d payload bytes, got %d (%v)", len(want), len(got), err)
			}
		})
	}
	waitServer(t, done)
}

func TestMaskBytes(t *testing.T) {
	mask := [4]byte{0x13, 0x7e, 0x85, 0xc2}
	for _, length := range []int{0, 1, 2, 3, 4, 5, 7, 8, 9, 15, 16, 31, 65539} {
		for offset := range 4 {
			t.Run(fmt.Sprintf("length=%d/offset=%d", length, offset), func(t *testing.T) {
				src := make([]byte, length)
				want := make([]byte, length)
				for i := range src {
					src[i] = byte(i*31 + 17)
					want[i] = src[i] ^ mask[(offset+i)%4]
				}
				untouched := bytes.Clone(src)
				dst := make([]byte, length)
				maskBytes(dst, src, mask, offset)
				if !bytes.Equal(dst, want) || !bytes.Equal(src, untouched) {
					t.Fatal("out-of-place masking differs from reference or modified its input")
				}
				maskBytes(src, src, mask, offset)
				if !bytes.Equal(src, want) {
					t.Fatal("in-place masking differs from reference")
				}
			})
		}
	}
}

func TestUpgradeReadBuffer(t *testing.T) {
	for _, prebuffered := range []bool{false, true} {
		t.Run(fmt.Sprintf("prebuffered=%t", prebuffered), func(t *testing.T) {
			socket, remote := net.Pipe()
			defer socket.Close()
			defer remote.Close()
			deadline := time.Now().Add(5 * time.Second)
			_ = socket.SetDeadline(deadline)
			_ = remote.SetDeadline(deadline)
			reader := bufio.NewReader(socket)
			if prebuffered {
				frame := []byte{0x81, 0x81, 1, 2, 3, 4, 'x' ^ 1}
				reader.Reset(io.MultiReader(bytes.NewReader(frame), socket))
				if _, err := reader.Peek(len(frame)); err != nil {
					t.Fatal(err)
				}
			}
			writer := testUpgradeWriter{
				ResponseWriter: httptest.NewRecorder(), socket: socket,
				buffer: bufio.NewReadWriter(reader, bufio.NewWriter(socket)),
			}
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Sec-WebSocket-Version", "13")
			req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
			done := make(chan error, 1)
			go func() {
				_, err := http.ReadResponse(bufio.NewReader(remote), req)
				done <- err
			}()
			conn, err := Upgrade(writer, req)
			if err != nil {
				t.Fatal(err)
			}
			waitServer(t, done)
			if prebuffered {
				if conn.reader != reader {
					t.Fatal("Upgrade replaced a reader with buffered data")
				}
				got, err := conn.ReadText()
				if err != nil || string(got) != "x" {
					t.Fatalf("buffered frame = %q, %v", got, err)
				}
			} else if conn.reader.Size() != 64<<10 {
				t.Fatalf("read buffer size = %d, want 64 KiB", conn.reader.Size())
			}
		})
	}
}

type testUpgradeWriter struct {
	http.ResponseWriter
	socket net.Conn
	buffer *bufio.ReadWriter
}

func (w testUpgradeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.socket, w.buffer, nil
}

func TestConcurrentWrites(t *testing.T) {
	const count = 40
	address, done := startServer(t, "", func(conn *Conn) error {
		for range count {
			data, err := conn.ReadText()
			if err != nil {
				return err
			}
			if err := conn.WriteText(data); err != nil {
				return err
			}
		}
		return nil
	})
	conn := dialTest(t, address, nil)
	want := make(map[string]bool, count)
	errs := make(chan error, count)
	var writers sync.WaitGroup
	for i := range count {
		message := fmt.Sprintf("%02d%s", i, strings.Repeat("a", 2048))
		want[message] = true
		writers.Go(func() { errs <- conn.WriteText([]byte(message)) })
	}
	for range count {
		message, err := conn.ReadText()
		if err != nil {
			t.Fatal(err)
		}
		if !want[string(message)] {
			t.Fatalf("unexpected or duplicate message of size %d", len(message))
		}
		delete(want, string(message))
	}
	writers.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	waitServer(t, done)
}

func TestFragmentsWithInterleavedPing(t *testing.T) {
	socket, remote := net.Pipe()
	defer socket.Close()
	defer remote.Close()
	deadline := time.Now().Add(5 * time.Second)
	_ = socket.SetDeadline(deadline)
	_ = remote.SetDeadline(deadline)
	conn := &Conn{socket: socket, reader: bufio.NewReader(socket)}
	done := make(chan error, 1)
	go func() {
		message, err := conn.ReadText()
		if err == nil && string(message) != "hello 世界" {
			err = fmt.Errorf("unexpected fragments: %q", message)
		}
		done <- err
	}()
	message := []byte("hello 世界")
	writeMasked(t, remote, 0x01, message[:7])
	writeMasked(t, remote, 0x89, []byte("probe"))
	var pong [7]byte
	if _, err := io.ReadFull(remote, pong[:]); err != nil {
		t.Fatal(err)
	}
	if want := []byte("\x8a\x05probe"); !bytes.Equal(pong[:], want) {
		t.Fatalf("pong = %x, want %x", pong, want)
	}
	writeMasked(t, remote, 0x80, message[7:])
	waitServer(t, done)
}

func writeMasked(t *testing.T, remote net.Conn, opcode byte, payload []byte) {
	t.Helper()
	mask := [4]byte{1, 2, 3, 4}
	frame := append([]byte{opcode, 0x80 | byte(len(payload))}, mask[:]...)
	for i, value := range payload {
		frame = append(frame, value^mask[i%4])
	}
	if _, err := remote.Write(frame); err != nil {
		t.Fatal(err)
	}
}

func TestGracefulClose(t *testing.T) {
	address, done := startServer(t, "", func(conn *Conn) error {
		_, err := conn.ReadText()
		if !errors.Is(err, io.EOF) {
			return fmt.Errorf("expected client close, got %v", err)
		}
		return nil
	})
	conn := dialTest(t, address, nil)
	if err := conn.WriteClose(); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteText([]byte("after close")); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("write after close: %v", err)
	}
	fin, opcode, payload, err := conn.readFrame()
	if err != nil || !fin || opcode != closeFrame || !bytes.Equal(payload, []byte{3, 232}) {
		t.Fatalf("expected server close reply with status 1000, got %x %x (%v)", opcode, payload, err)
	}
	waitServer(t, done)
}

func TestInvalidFrameSendsProtocolClose(t *testing.T) {
	socket, remote := net.Pipe()
	defer socket.Close()
	defer remote.Close()
	deadline := time.Now().Add(5 * time.Second)
	_ = socket.SetDeadline(deadline)
	_ = remote.SetDeadline(deadline)
	conn := &Conn{socket: socket, reader: bufio.NewReader(socket)}
	done := make(chan error, 1)
	go func() {
		_, err := conn.ReadText()
		if err == nil || !strings.Contains(err.Error(), "invalid WebSocket frame header") {
			done <- fmt.Errorf("expected invalid frame header, got %v", err)
			return
		}
		done <- nil
	}()
	if _, err := remote.Write([]byte{0x81, 0}); err != nil { // Clients must mask even empty frames.
		t.Fatal(err)
	}
	var frame [4]byte
	if _, err := io.ReadFull(remote, frame[:]); err != nil {
		t.Fatal(err)
	}
	if frame != [4]byte{0x88, 2, 3, 234} {
		t.Fatalf("protocol close = %x", frame)
	}
	waitServer(t, done)
}

func TestRFC6455AcceptKey(t *testing.T) {
	if got := acceptKey("dGhlIHNhbXBsZSBub25jZQ=="); got != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("accept key = %q", got)
	}
}

func TestControlFrameWriteTimesOutOnBlockedSocket(t *testing.T) {
	socket, remote := net.Pipe()
	defer socket.Close()
	defer remote.Close()
	conn := &Conn{socket: socket, reader: bufio.NewReader(socket)}
	start := time.Now()
	// Peer never reads; writeControlFrame must time out instead of hanging forever.
	err := conn.writeControlFrame(pongFrame, []byte("hi"), 100*time.Millisecond)
	if err == nil {
		t.Fatal("expected write timeout on blocked socket")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("control frame write took too long: %s", elapsed)
	}
}
