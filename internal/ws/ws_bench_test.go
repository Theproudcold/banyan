package ws

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func BenchmarkWriteReadTextSmall(b *testing.B) {
	benchmarkWriteReadText(b, 256)
}

func BenchmarkWriteReadTextLarge(b *testing.B) {
	benchmarkWriteReadText(b, 4<<20)
}

func benchmarkWriteReadText(b *testing.B, size int) {
	payload := bytes.Repeat([]byte{'x'}, size)
	read := make(chan error)
	stop := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := Upgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, err := conn.ReadText()
			select {
			case read <- err:
			case <-stop:
				return
			}
			if err != nil {
				return
			}
		}
	}))
	defer server.Close()
	defer close(stop)
	client, err := Dial(b.Context(), "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		b.Fatal(err)
	}
	defer client.Close()

	b.SetBytes(int64(size))
	for b.Loop() {
		if err := client.WriteText(payload); err != nil {
			b.Fatal(err)
		}
		if err := <-read; err != nil {
			b.Fatal(err)
		}
	}
}
