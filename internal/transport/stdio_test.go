package transport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestStdioRoundTrip(t *testing.T) {
	var toClient, toServer bytes.Buffer
	client, err := NewStdioClientConn(&toClient, bufio.NewWriter(&toServer), nil)
	if err != nil || toServer.String() != StdioMagic+"\n" {
		t.Fatalf("flushed preamble = %q, err = %v", toServer.String(), err)
	}
	defer client.Close()
	for _, want := range [][]byte{[]byte("你好 Banyan"), {}, bytes.Repeat([]byte("abc界"), 1<<20)} {
		if err := client.WriteText(want); err != nil {
			t.Fatal(err)
		}
	}
	server, err := NewStdioServerConn(&toServer, bufio.NewWriter(&toClient), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	for _, want := range [][]byte{[]byte("你好 Banyan"), {}, bytes.Repeat([]byte("abc界"), 1<<20)} {
		got, err := server.ReadText()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("got %d bytes, want %d bytes, err = %v", len(got), len(want), err)
		}
	}
	if err := server.WriteText([]byte("ack")); err != nil {
		t.Fatal(err)
	}
	if got, err := client.ReadText(); err != nil || string(got) != "ack" {
		t.Fatalf("reply = %q, err = %v", got, err)
	}
}

func TestStdioRejectsInvalidFrames(t *testing.T) {
	for _, tc := range []struct {
		name    string
		length  uint32
		payload []byte
	}{
		{name: "oversized", length: MaxMessageSize + 1},
		{name: "invalid UTF-8", length: 1, payload: []byte{0xff}},
		{name: "missing payload", length: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var header [4]byte
			binary.BigEndian.PutUint32(header[:], tc.length)
			wire := append([]byte(StdioMagic+"\n"), header[:]...)
			wire = append(wire, tc.payload...)
			conn, err := NewStdioServerConn(bytes.NewReader(wire), io.Discard, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := conn.ReadText(); err == nil || errors.Is(err, io.EOF) {
				t.Fatalf("malformed frame returned %v", err)
			}
		})
	}
	var output bytes.Buffer
	conn, err := NewStdioClientConn(strings.NewReader(""), &output, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, bad := range [][]byte{{0xff}, make([]byte, MaxMessageSize+1)} {
		if err := conn.WriteText(bad); err == nil {
			t.Fatal("invalid outgoing frame accepted")
		}
	}
	if output.String() != StdioMagic+"\n" {
		t.Fatal("invalid outgoing frame disturbed the stream")
	}
}

func TestStdioPreambleNoise(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		wantError   bool
		wantEOF     bool
	}{
		{name: "MOTD and exact magic", input: "Welcome!\r\n " + StdioMagic + "\n" + StdioMagic + "\r\n"},
		{name: "line limit", input: strings.Repeat("\n", maxNoiseLines) + StdioMagic + "\n"},
		{name: "byte limit", input: strings.Repeat("x", maxNoiseBytes-1) + "\n" + StdioMagic + "\n"},
		{name: "too many lines", input: strings.Repeat("\n", maxNoiseLines+1) + StdioMagic + "\n", wantError: true},
		{name: "too much noise", input: strings.Repeat("x", maxNoiseBytes+1) + "\n" + StdioMagic + "\n", wantError: true},
		{name: "missing newline", input: StdioMagic, wantError: true, wantEOF: true},
		{name: "EOF from shell", input: "MOTD\n", wantError: true, wantEOF: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var closed bool
			conn, err := NewStdioServerConn(strings.NewReader(tc.input), io.Discard, func() error {
				closed = true
				return nil
			})
			if (err != nil) != tc.wantError || errors.Is(err, io.EOF) != tc.wantEOF || closed != tc.wantError {
				t.Fatalf("err = %v, closed = %t", err, closed)
			}
			if conn != nil {
				_ = conn.Close()
			}
		})
	}
}

func TestStdioHandshakeTimeout(t *testing.T) {
	for _, server := range []bool{true, false} {
		t.Run(fmt.Sprintf("server=%t", server), func(t *testing.T) {
			r, w := io.Pipe()
			defer r.Close()
			defer w.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			closer := func() error { return errors.Join(r.Close(), w.Close()) }
			var err error
			if server {
				_, err = AcceptStdio(ctx, r, io.Discard, closer)
			} else {
				_, err = DialStdio(ctx, strings.NewReader(""), w, closer)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("handshake returned %v", err)
			}
			if _, err := w.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("handshake left the pipe open: %v", err)
			}
		})
	}
}

func TestStdioConcurrentWrites(t *testing.T) {
	var wire bytes.Buffer
	client, err := NewStdioClientConn(strings.NewReader(""), &wire, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	const count = 32
	var wg sync.WaitGroup
	for i := range count {
		wg.Go(func() {
			if err := client.WriteText(fmt.Appendf(nil, "%02d%s", i, strings.Repeat("frame", 1000))); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	server, err := NewStdioServerConn(&wire, io.Discard, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	got := make(map[string]bool)
	for range count {
		frame, err := server.ReadText()
		if err != nil {
			t.Fatal(err)
		}
		got[string(frame)] = true
	}
	for i := range count {
		if !got[fmt.Sprintf("%02d%s", i, strings.Repeat("frame", 1000))] {
			t.Fatalf("missing frame %d", i)
		}
	}
}

type signaledPipe struct {
	reader  *io.PipeReader
	writer  *io.PipeWriter
	started chan struct{}
}

func (pipe *signaledPipe) Read(p []byte) (int, error) {
	close(pipe.started)
	return pipe.reader.Read(p)
}

func (pipe *signaledPipe) Write(p []byte) (int, error) {
	close(pipe.started)
	return pipe.writer.Write(p)
}

func TestStdioDeadlinesUnblockIO(t *testing.T) {
	for _, read := range []bool{true, false} {
		t.Run(fmt.Sprintf("read=%t", read), func(t *testing.T) {
			r, w := io.Pipe()
			defer r.Close()
			defer w.Close()
			pipe := &signaledPipe{reader: r, writer: w, started: make(chan struct{})}
			conn, err := NewStdioServerConn(io.MultiReader(strings.NewReader(StdioMagic+"\n"), pipe), pipe, func() error {
				return errors.Join(r.Close(), w.Close())
			})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			done := make(chan error, 1)
			setDeadline := conn.SetWriteDeadline
			if read {
				setDeadline = conn.SetReadDeadline
				go func() { _, err := conn.ReadText(); done <- err }()
			} else {
				go func() { done <- conn.WriteText([]byte("blocked")) }()
			}
			select {
			case <-pipe.started:
			case <-time.After(2 * time.Second):
				t.Fatal("I/O did not start")
			}
			if err := setDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("I/O returned %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("deadline did not unblock I/O")
			}
		})
	}
}

func TestStdioClearDeadlineAndCloseOnce(t *testing.T) {
	var calls atomic.Int32
	want := errors.New("close sentinel")
	conn, err := NewStdioClientConn(strings.NewReader(""), io.Discard, func() error {
		calls.Add(1)
		return want
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(100 * time.Millisecond)
	for _, set := range []func(time.Time) error{conn.SetReadDeadline, conn.SetWriteDeadline} {
		if err := set(deadline); err != nil {
			t.Fatal(err)
		}
		if err := set(time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(time.Until(deadline) + 30*time.Millisecond)
	if err := conn.WriteText([]byte("open")); err != nil || calls.Load() != 0 {
		t.Fatalf("cleared deadline closed the connection: %v", err)
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if err := conn.Close(); !errors.Is(err, want) {
				t.Errorf("Close returned %v", err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("closer called %d times", calls.Load())
	}
}
