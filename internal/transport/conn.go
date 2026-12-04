// Package transport carries protocol messages over worker connections.
package transport

import "time"

const MaxMessageSize = 64 << 20
const StdioMagic = "BANYAN-STDIO-V1"

// Conn supports one reader and concurrent writers. Close must unblock I/O and
// may be called repeatedly or concurrently.
type Conn interface {
	ReadText() ([]byte, error)
	WriteText(payload []byte) error
	SetReadDeadline(t time.Time) error
	SetWriteDeadline(t time.Time) error
	Close() error
}
