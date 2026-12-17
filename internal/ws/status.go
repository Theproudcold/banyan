package ws

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	CloseMaintenance  = 1012
	CloseRevoked      = 4403
	CloseReplaced     = 4409
	CloseIncompatible = 4406
	CloseOverload     = 4429
)

type HandshakeError struct {
	Status     int
	RetryAfter time.Duration
}

func (e *HandshakeError) Error() string {
	return fmt.Sprintf("WebSocket handshake rejected: %d %s", e.Status, http.StatusText(e.Status))
}

func retryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseUint(value, 10, 32); err == nil {
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(0, date.Sub(now))
	}
	return 0
}

type CloseError struct {
	Code   uint16
	Reason string
}

// The peer controls Reason. Never include it in diagnostics or logs by default.
func (e *CloseError) Error() string { return fmt.Sprintf("WebSocket closed (%d)", e.Code) }
func (e *CloseError) Unwrap() error { return io.EOF }
