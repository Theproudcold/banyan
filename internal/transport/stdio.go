package transport

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	stdioHandshakeTimeout = 10 * time.Second
	maxNoiseLines         = 128
	maxNoiseBytes         = 64 << 10
)

// StdioConn frames protocol messages on a pair of streams. The closer must
// interrupt pending reads and writes when the underlying streams can block.
type StdioConn struct {
	reader  *bufio.Reader
	writer  io.Writer
	closer  func() error
	writeMu sync.Mutex

	mu            sync.Mutex
	readDeadline  stdioDeadline
	writeDeadline stdioDeadline
	closed        bool
	closeOnce     sync.Once
	closeErr      error
}

type stdioDeadline struct {
	timer   *time.Timer
	expired bool
}

var _ Conn = (*StdioConn)(nil)

// NewStdioClientConn sends and flushes the stream preamble before returning.
func NewStdioClientConn(r io.Reader, w io.Writer, closer func() error) (*StdioConn, error) {
	return DialStdio(context.Background(), r, w, closer)
}

// DialStdio sends the preamble with a bounded timeout and caller cancellation.
func DialStdio(ctx context.Context, r io.Reader, w io.Writer, closer func() error) (*StdioConn, error) {
	conn := &StdioConn{reader: bufio.NewReader(r), writer: w, closer: closer}
	return conn.handshake(ctx, func() error {
		if err := conn.write([]byte(StdioMagic + "\n")); err != nil {
			return fmt.Errorf("write stdio preamble: %w", err)
		}
		return conn.flush()
	})
}

// NewStdioServerConn waits for the preamble with a bounded timeout.
func NewStdioServerConn(r io.Reader, w io.Writer, closer func() error) (*StdioConn, error) {
	return AcceptStdio(context.Background(), r, w, closer)
}

// AcceptStdio skips bounded shell noise and accepts the worker's preamble.
func AcceptStdio(ctx context.Context, r io.Reader, w io.Writer, closer func() error) (*StdioConn, error) {
	conn := &StdioConn{reader: bufio.NewReader(r), writer: w, closer: closer}
	return conn.handshake(ctx, conn.readMagic)
}

func (conn *StdioConn) handshake(ctx context.Context, exchange func() error) (*StdioConn, error) {
	ctx, cancel := context.WithTimeout(ctx, stdioHandshakeTimeout)
	defer cancel()
	err := ctx.Err()
	if err == nil {
		done := make(chan error, 1)
		go func() { done <- exchange() }()
		select {
		case err = <-done:
			if ctx.Err() != nil {
				err = ctx.Err()
			}
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func (conn *StdioConn) readMagic() error {
	var line []byte
	noiseLines, noiseBytes := 0, 0
	for {
		b, err := conn.reader.ReadByte()
		if err != nil {
			return fmt.Errorf("read stdio preamble: %w", err)
		}
		line = append(line, b)
		if b == '\n' {
			if string(line) == StdioMagic+"\n" || string(line) == StdioMagic+"\r\n" {
				return nil
			}
			noiseLines++
			noiseBytes += len(line)
			line = line[:0]
		}
		// Permit the preamble itself after the maximum amount of noise.
		if noiseLines > maxNoiseLines || noiseBytes > maxNoiseBytes || (noiseBytes+len(line) > maxNoiseBytes &&
			!strings.HasPrefix(StdioMagic+"\r\n", string(line))) {
			return errors.New("stdio preamble not found within shell noise limit")
		}
	}
}

func (conn *StdioConn) ReadText() ([]byte, error) {
	return conn.readMessage(nil)
}

func (conn *StdioConn) ReadPacket() ([]byte, bool, error) {
	var isBinary bool
	data, err := conn.readMessage(&isBinary)
	return data, isBinary, err
}

const binaryFlag uint32 = 1 << 31

func (conn *StdioConn) readMessage(isBinary *bool) ([]byte, error) {
	if err := conn.ready(&conn.readDeadline); err != nil {
		return nil, err
	}
	var header [4]byte
	if _, err := io.ReadFull(conn.reader, header[:]); err != nil {
		return nil, conn.ioError(&conn.readDeadline, err)
	}
	length := binary.BigEndian.Uint32(header[:])
	if isBinary != nil {
		*isBinary = length&binaryFlag != 0
		length &^= binaryFlag
	}
	if length > MaxMessageSize {
		_ = conn.Close()
		return nil, errors.New("stdio frame exceeds maximum message size")
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(conn.reader, payload); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, conn.ioError(&conn.readDeadline, err)
	}
	if (isBinary == nil || !*isBinary) && !utf8.Valid(payload) {
		_ = conn.Close()
		return nil, errors.New("stdio frame contains invalid UTF-8")
	}
	if err := conn.ioError(&conn.readDeadline, nil); err != nil {
		return nil, err
	}
	return payload, nil
}

func (conn *StdioConn) WriteText(payload []byte) error {
	return conn.writePacket(payload, 0)
}

func (conn *StdioConn) WriteBinary(payload []byte) error {
	return conn.writePacket(payload, binaryFlag)
}

func (conn *StdioConn) writePacket(payload []byte, flag uint32) error {
	if len(payload) > MaxMessageSize || flag == 0 && !utf8.Valid(payload) {
		return errors.New("invalid stdio text payload")
	}
	conn.writeMu.Lock()
	defer conn.writeMu.Unlock()
	if err := conn.ready(&conn.writeDeadline); err != nil {
		return err
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], flag|uint32(len(payload)))
	err := conn.write(header[:])
	if err == nil && len(payload) != 0 {
		err = conn.write(payload)
	}
	if err == nil {
		err = conn.flush()
	}
	if err != nil {
		_ = conn.Close()
	}
	return conn.ioError(&conn.writeDeadline, err)
}

func (conn *StdioConn) write(p []byte) error {
	n, err := conn.writer.Write(p)
	if err == nil && n != len(p) {
		return io.ErrShortWrite
	}
	return err
}

func (conn *StdioConn) flush() error {
	if writer, ok := conn.writer.(interface{ Flush() error }); ok {
		return writer.Flush()
	}
	return nil
}

func (conn *StdioConn) SetReadDeadline(t time.Time) error {
	return conn.setDeadline(&conn.readDeadline, t)
}

func (conn *StdioConn) SetWriteDeadline(t time.Time) error {
	return conn.setDeadline(&conn.writeDeadline, t)
}

func (conn *StdioConn) setDeadline(deadline *stdioDeadline, t time.Time) error {
	conn.mu.Lock()
	if conn.closed || deadline.expired {
		conn.mu.Unlock()
		return net.ErrClosed
	}
	if deadline.timer != nil {
		deadline.timer.Stop()
		deadline.timer = nil
	}
	if t.IsZero() {
		conn.mu.Unlock()
		return nil
	}
	delay := time.Until(t)
	if delay <= 0 {
		deadline.expired = true
		conn.mu.Unlock()
		_ = conn.Close()
		return nil
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		conn.mu.Lock()
		if conn.closed || deadline.timer != timer {
			conn.mu.Unlock()
			return
		}
		deadline.expired = true
		conn.mu.Unlock()
		_ = conn.Close()
	})
	deadline.timer = timer
	conn.mu.Unlock()
	return nil
}

func (conn *StdioConn) ready(deadline *stdioDeadline) error {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if deadline.expired {
		return os.ErrDeadlineExceeded
	}
	if conn.closed {
		return net.ErrClosed
	}
	return nil
}

func (conn *StdioConn) ioError(deadline *stdioDeadline, err error) error {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if deadline.expired {
		return os.ErrDeadlineExceeded
	}
	return err
}

func (conn *StdioConn) Close() error {
	conn.closeOnce.Do(func() {
		conn.mu.Lock()
		conn.closed = true
		for _, deadline := range []*stdioDeadline{&conn.readDeadline, &conn.writeDeadline} {
			if deadline.timer != nil {
				deadline.timer.Stop()
			}
		}
		conn.mu.Unlock()
		if conn.closer != nil {
			conn.closeErr = conn.closer()
		}
	})
	return conn.closeErr
}
