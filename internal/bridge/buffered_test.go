package bridge

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"sync"
	"testing"
)

func TestLoadIdentityConcurrentAndCached(t *testing.T) {
	dir := t.TempDir()
	const n = 12
	pins := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			id, err := LoadIdentity(dir)
			if err == nil {
				pins[i] = id.Pin
			}
			errs[i] = err
		})
	}
	wg.Wait()
	var want string
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("goroutine %d failed: %v", i, errs[i])
		}
		if want == "" {
			want = pins[i]
		} else if pins[i] != want {
			t.Fatalf("mismatched pins: %q vs %q", pins[i], want)
		}
	}
	// Cached hit returns same pin.
	again, err := LoadIdentity(dir)
	if err != nil || again.Pin != want {
		t.Fatalf("cached identity = %+v, %v; want %q", again, err, want)
	}
}

func TestBufferedConnPreservesPrefetchedBytes(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = b.Write([]byte("HEAD\r\n\r\nPIPELINED-PAYLOAD"))
	}()
	br := bufio.NewReader(a)
	head, err := br.ReadString('\n')
	if err != nil || head != "HEAD\r\n" {
		t.Fatalf("head = %q, %v", head, err)
	}
	sep, err := br.ReadString('\n')
	if err != nil || sep != "\r\n" {
		t.Fatalf("sep = %q, %v", sep, err)
	}
	if br.Buffered() == 0 {
		t.Fatal("expected buffered bytes after header read")
	}
	wrapped := wrapBufferedConn(a, br)
	got := make([]byte, len("PIPELINED-PAYLOAD"))
	if _, err := io.ReadFull(wrapped, got); err != nil || !bytes.Equal(got, []byte("PIPELINED-PAYLOAD")) {
		t.Fatalf("got %q (%v), want PIPELINED-PAYLOAD", got, err)
	}
	<-done
}
