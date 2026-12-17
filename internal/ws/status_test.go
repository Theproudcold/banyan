package ws

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHandshakeAndCloseDiagnostics(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	if retryAfter(now.Add(time.Minute).Format(http.TimeFormat), now) != time.Minute || retryAfter("-1", now) != 0 {
		t.Fatal("Retry-After parsing")
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/limited" {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(429)
			return
		}
		c, err := Upgrade(w, r)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		if err := c.WriteCloseCode(CloseReplaced); err != nil {
			t.Error(err)
		}
	}))
	defer s.Close()
	url := "ws" + strings.TrimPrefix(s.URL, "http")
	_, err := Dial(t.Context(), url+"/limited", nil)
	var rejected *HandshakeError
	if !errors.As(err, &rejected) || rejected.Status != 429 || rejected.RetryAfter != time.Minute {
		t.Fatalf("rejection: %v", err)
	}
	conn, err := Dial(t.Context(), url+"/ok", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, err = conn.ReadText()
	var closed *CloseError
	if !errors.As(err, &closed) || closed.Code != CloseReplaced || !errors.Is(err, io.EOF) {
		t.Fatalf("close: %v", err)
	}
}
