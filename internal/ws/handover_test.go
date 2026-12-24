package ws

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func handoverSockets(t *testing.T) (*Conn, *Conn) {
	t.Helper()
	recv := make(chan *Conn, 1)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Upgrade(w, r)
		if err != nil {
			t.Error(err)
			return
		}
		recv <- c
	}))
	defer s.Close()
	a, err := Dial(t.Context(), "ws"+strings.TrimPrefix(s.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	b := <-recv
	t.Cleanup(func() { a.Close(); b.Close() })
	return a, b
}

func TestPathConnOrdersFramesAcrossSwitch(t *testing.T) {
	a, b := handoverSockets(t)
	client, server := NewPathConn(a, ""), NewPathConn(b, "session")
	defer server.Close()
	defer client.Close()
	x, y := handoverSockets(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	results := make(chan error, 4)
	progress := make(chan struct{}, 2)
	var count = 160
	frame := func(i int) []byte {
		if i%2 == 0 {
			return []byte(fmt.Sprintf("{\"n\":%d}", i))
		}
		return bytes.Repeat([]byte{byte(i)}, 64<<10)
	}
	for _, c := range []*PathConn{client, server} {
		_ = c.SetReadDeadline(time.Now().Add(8 * time.Second))
		_ = c.SetWriteDeadline(time.Now().Add(8 * time.Second))
		go func() {
			for i := 0; i < count; i++ {
				if i == 12 {
					progress <- struct{}{}
				}
				var err error
				if i%2 == 0 {
					err = c.WriteText(frame(i))
				} else {
					err = c.WriteBinary(frame(i))
				}
				if err != nil {
					results <- err
					return
				}
				if i%8 == 0 {
					time.Sleep(time.Millisecond)
				}
			}
			results <- nil
		}()
		go func() {
			for i := 0; i < count; i++ {
				got, bin, err := c.ReadPacket()
				if err != nil || bin != (i%2 != 0) || !bytes.Equal(got, frame(i)) {
					results <- fmt.Errorf("frame %d order/type/content: %v", i, err)
					return
				}
			}
			results <- nil
		}()
	}
	for range 2 {
		select {
		case <-progress:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if err := server.Offer(y, nil); err != nil {
		t.Fatal(err)
	}
	if err := client.Promote(ctx, x); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		select {
		case err := <-results:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if !server.Switched() || !client.Switched() {
		t.Fatal("missing handover")
	}
}

func TestRejectedPathKeepsOldSocket(t *testing.T) {
	a, b := handoverSockets(t)
	client, server := NewPathConn(a, ""), NewPathConn(b, "test")
	defer server.Close()
	defer client.Close()
	x, y := handoverSockets(t)
	y.Close()
	if err := client.Promote(t.Context(), x); err == nil {
		t.Fatal("accepted closed candidate")
	}
	if err := server.WriteText([]byte("still online")); err != nil {
		t.Fatal(err)
	}
	if data, err := client.ReadText(); err != nil || string(data) != "still online" {
		t.Fatal("original stream unavailable")
	}
}
