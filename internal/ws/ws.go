// Package ws implements the RFC 6455 text transport used by Banyan.
package ws

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	guid            = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	MaxMessageSize  = 64 << 20
	frameBufferSize = 64 << 10
	smallFrameLimit = 4096
	maxFrameHeader  = 14

	continuation = 0
	textFrame    = 1
	binaryFrame  = 2
	closeFrame   = 8
	pingFrame    = 9
	pongFrame    = 10
)

var maskBuffers = sync.Pool{New: func() any { return new([frameBufferSize]byte) }}

// Conn permits one reader and multiple concurrent writers.
type Conn struct {
	socket net.Conn
	reader *bufio.Reader
	client bool

	writeMu       sync.Mutex
	writeDeadline time.Time
	sentClose     bool
	// Keep the fixed write buffer on the connection so each Write can reuse it.
	writeBuffer [maxFrameHeader + smallFrameLimit]byte
}

func acceptKey(key string) string {
	hash := sha1.Sum([]byte(key + guid))
	return base64.StdEncoding.EncodeToString(hash[:])
}

func hasToken(header http.Header, field, value string) bool {
	for _, line := range header.Values(field) {
		for part := range strings.SplitSeq(line, ",") {
			if strings.EqualFold(strings.TrimSpace(part), value) {
				return true
			}
		}
	}
	return false
}

func Upgrade(w http.ResponseWriter, r *http.Request) (*Conn, error) {
	badRequest := func(message string) (*Conn, error) {
		http.Error(w, message, http.StatusBadRequest)
		return nil, errors.New(message)
	}
	if r.Method != http.MethodGet || r.ProtoMajor != 1 || r.ProtoMinor < 1 ||
		!hasToken(r.Header, "Connection", "upgrade") || !hasToken(r.Header, "Upgrade", "websocket") {
		return badRequest("invalid WebSocket upgrade request")
	}
	if r.Header.Get("Sec-WebSocket-Version") != "13" || len(r.Header.Values("Sec-WebSocket-Version")) != 1 {
		w.Header().Set("Sec-WebSocket-Version", "13")
		http.Error(w, "WebSocket version 13 required", http.StatusUpgradeRequired)
		return nil, errors.New("unsupported WebSocket version")
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	decoded, err := base64.StdEncoding.Strict().DecodeString(key)
	if err != nil || len(decoded) != 16 || len(r.Header.Values("Sec-WebSocket-Key")) != 1 {
		return badRequest("invalid WebSocket key")
	}

	socket, buffer, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "WebSocket upgrade unavailable", http.StatusInternalServerError)
		return nil, err
	}
	if _, err = fmt.Fprintf(buffer, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", acceptKey(key)); err == nil {
		err = buffer.Flush()
	}
	if err != nil {
		_ = socket.Close()
		return nil, err
	}
	_ = socket.SetDeadline(time.Time{})
	reader := buffer.Reader
	if reader.Buffered() == 0 && reader.Size() < frameBufferSize {
		reader = bufio.NewReaderSize(socket, frameBufferSize)
	}
	return &Conn{socket: socket, reader: reader}, nil
}

// Dial accepts ws and wss URLs. The context controls the handshake.
func Dial(ctx context.Context, address string, headers http.Header) (*Conn, error) {
	return DialWithTLS(ctx, address, headers, nil)
}

// DialWithTLS accepts a custom TLS configuration for wss URLs.
func DialWithTLS(ctx context.Context, address string, headers http.Header, tlsCfg *tls.Config) (*Conn, error) {
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" ||
		(u.Scheme != "ws" && u.Scheme != "wss") {
		return nil, errors.New("invalid WebSocket URL")
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "wss" {
			port = "443"
		}
	}
	target := net.JoinHostPort(u.Hostname(), port)
	var socket net.Conn
	if u.Scheme == "wss" {
		cfg := &tls.Config{}
		if tlsCfg != nil {
			cfg = tlsCfg.Clone()
		}
		cfg.ServerName = u.Hostname()
		cfg.MinVersion = max(cfg.MinVersion, tls.VersionTLS12)
		dialer := tls.Dialer{Config: cfg}
		socket, err = dialer.DialContext(ctx, "tcp", target)
	} else {
		socket, err = (&net.Dialer{}).DialContext(ctx, "tcp", target)
	}
	if err != nil {
		return nil, err
	}
	return upgradeClient(ctx, socket, u, headers)
}

// DialSecure upgrades an already authenticated end-to-end tunnel.
func DialSecure(ctx context.Context, socket net.Conn, headers http.Header) (*Conn, error) {
	return upgradeClient(ctx, socket, &url.URL{Scheme: "wss", Host: "banyan", Path: "/ws/worker"}, headers)
}

func upgradeClient(ctx context.Context, socket net.Conn, u *url.URL, headers http.Header) (*Conn, error) {
	stop := context.AfterFunc(ctx, func() { _ = socket.Close() })
	defer stop()
	connected := false
	defer func() {
		if !connected {
			_ = socket.Close()
		}
	}()
	if deadline, ok := ctx.Deadline(); ok {
		_ = socket.SetDeadline(deadline)
	}

	var nonce [16]byte
	rand.Read(nonce[:])
	key := base64.StdEncoding.EncodeToString(nonce[:])
	request := &http.Request{Method: http.MethodGet, URL: u, Host: u.Host, Header: make(http.Header)}
	for name, values := range headers {
		for _, value := range values {
			request.Header.Add(name, value)
		}
	}
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "websocket")
	request.Header.Set("Sec-WebSocket-Version", "13")
	request.Header.Set("Sec-WebSocket-Key", key)
	request.Header.Del("Sec-WebSocket-Extensions")
	request.Header.Del("Sec-WebSocket-Protocol")
	if err := request.Write(socket); err != nil {
		return nil, err
	}
	reader := bufio.NewReaderSize(socket, frameBufferSize)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		return nil, &HandshakeError{Status: response.StatusCode, RetryAfter: retryAfter(response.Header.Get("Retry-After"), time.Now())}
	}
	if response.ProtoMajor != 1 || response.ProtoMinor < 1 ||
		!hasToken(response.Header, "Connection", "upgrade") || !hasToken(response.Header, "Upgrade", "websocket") ||
		len(response.Header.Values("Sec-WebSocket-Accept")) != 1 ||
		response.Header.Get("Sec-WebSocket-Accept") != acceptKey(key) ||
		response.Header.Get("Sec-WebSocket-Extensions") != "" || response.Header.Get("Sec-WebSocket-Protocol") != "" {
		return nil, errors.New("invalid WebSocket handshake response")
	}
	if !stop() {
		return nil, ctx.Err()
	}
	_ = socket.SetDeadline(time.Time{})
	connected = true
	return &Conn{socket: socket, reader: reader, client: true}, nil
}

func (c *Conn) SetReadDeadline(deadline time.Time) error {
	return c.socket.SetReadDeadline(deadline)
}

func (c *Conn) SetWriteDeadline(deadline time.Time) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.writeDeadline = deadline
	return c.socket.SetWriteDeadline(deadline)
}

func (c *Conn) WriteText(payload []byte) error {
	if len(payload) > MaxMessageSize || !utf8.Valid(payload) {
		return errors.New("invalid WebSocket text payload")
	}
	return c.writeFrame(textFrame, payload)
}

func (c *Conn) WritePing(payload []byte) error {
	return c.writeFrame(pingFrame, payload)
}

// WriteClose starts a normal closing handshake. The reader can receive the reply.
func (c *Conn) WriteClose() error {
	return c.WriteCloseCode(1000)
}

func (c *Conn) WriteCloseCode(code uint16) error {
	if !validCloseCode(code) {
		return errors.New("invalid WebSocket close code")
	}
	return c.writeFrame(closeFrame, binary.BigEndian.AppendUint16(nil, code))
}

// Close terminates the transport and immediately unblocks pending I/O.
func (c *Conn) Close() error {
	return c.socket.Close()
}

func (c *Conn) writeFrame(opcode byte, payload []byte) error {
	if opcode >= closeFrame && len(payload) > 125 {
		return errors.New("WebSocket control payload exceeds 125 bytes")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.writeFrameLocked(opcode, payload)
}

func (c *Conn) writeControlFrame(opcode byte, payload []byte, timeout time.Duration) error {
	if len(payload) > 125 {
		return errors.New("WebSocket control payload exceeds 125 bytes")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.socket.SetWriteDeadline(time.Now().Add(timeout))
	err := c.writeFrameLocked(opcode, payload)
	_ = c.socket.SetWriteDeadline(c.writeDeadline)
	return err
}

func (c *Conn) writeFrameLocked(opcode byte, payload []byte) error {
	if c.sentClose && opcode != pongFrame {
		if opcode != closeFrame {
			return net.ErrClosed
		}
		return nil
	}
	if opcode == closeFrame {
		c.sentClose = true
	}
	header := c.writeBuffer[:maxFrameHeader]
	header[0] = 0x80 | opcode
	size := 2
	switch {
	case len(payload) <= 125:
		header[1] = byte(len(payload))
	case len(payload) <= 65535:
		header[1] = 126
		binary.BigEndian.PutUint16(header[2:], uint16(len(payload)))
		size += 2
	default:
		header[1] = 127
		binary.BigEndian.PutUint64(header[2:], uint64(len(payload)))
		size += 8
	}
	var mask [4]byte
	if c.client {
		header[1] |= 0x80
		rand.Read(mask[:])
		copy(header[size:], mask[:])
		size += 4
	}
	if len(payload) <= smallFrameLimit {
		frame := c.writeBuffer[:size+len(payload)]
		if c.client {
			maskBytes(frame[size:], payload, mask, 0)
		} else {
			copy(frame[size:], payload)
		}
		_, err := c.socket.Write(frame)
		return err
	}
	if !c.client {
		buffers := net.Buffers{header[:size], payload}
		_, err := buffers.WriteTo(c.socket)
		return err
	}
	buffer := maskBuffers.Get().(*[frameBufferSize]byte)
	defer maskBuffers.Put(buffer)
	if _, err := c.socket.Write(header[:size]); err != nil {
		return err
	}
	for offset := 0; offset < len(payload); offset += frameBufferSize {
		chunk := payload[offset:min(offset+frameBufferSize, len(payload))]
		masked := buffer[:len(chunk)]
		maskBytes(masked, chunk, mask, offset&3)
		if _, err := c.socket.Write(masked); err != nil {
			return err
		}
	}
	return nil
}

func maskBytes(dst, src []byte, mask [4]byte, offset int) {
	rotated := [4]byte{mask[offset&3], mask[(offset+1)&3], mask[(offset+2)&3], mask[(offset+3)&3]}
	word := uint64(binary.NativeEndian.Uint32(rotated[:]))
	word |= word << 32
	for len(src) >= 8 {
		binary.NativeEndian.PutUint64(dst, binary.NativeEndian.Uint64(src)^word)
		dst, src = dst[8:], src[8:]
	}
	for i, value := range src {
		dst[i] = value ^ mask[(offset+i)&3]
	}
}

func (c *Conn) fail(code uint16, message string) error {
	var payload [2]byte
	binary.BigEndian.PutUint16(payload[:], code)
	_ = c.writeControlFrame(closeFrame, payload[:], time.Second)
	_ = c.Close()
	return errors.New(message)
}

func (c *Conn) readFrame() (fin bool, opcode byte, payload []byte, err error) {
	var header [8]byte
	if _, err = io.ReadFull(c.reader, header[:2]); err != nil {
		return
	}
	fin, opcode = header[0]&0x80 != 0, header[0]&0xf
	masked := header[1]&0x80 != 0
	length := uint64(header[1] & 0x7f)
	if header[0]&0x70 != 0 || masked == c.client ||
		(opcode >= closeFrame && (!fin || length > 125)) {
		err = c.fail(1002, "invalid WebSocket frame header")
		return
	}
	switch opcode {
	case continuation, textFrame, binaryFrame, closeFrame, pingFrame, pongFrame:
	default:
		err = c.fail(1002, "unknown WebSocket opcode")
		return
	}
	if length == 126 {
		if _, err = io.ReadFull(c.reader, header[:2]); err != nil {
			return
		}
		length = uint64(binary.BigEndian.Uint16(header[:2]))
		if length < 126 {
			err = c.fail(1002, "non-minimal WebSocket frame length")
			return
		}
	} else if length == 127 {
		if _, err = io.ReadFull(c.reader, header[:]); err != nil {
			return
		}
		length = binary.BigEndian.Uint64(header[:])
		if length <= 65535 || length>>63 != 0 {
			err = c.fail(1002, "invalid WebSocket frame length")
			return
		}
	}
	if length > MaxMessageSize {
		err = c.fail(1009, "WebSocket message too large")
		return
	}
	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(c.reader, mask[:]); err != nil {
			return
		}
	}
	payload = make([]byte, int(length))
	if _, err = io.ReadFull(c.reader, payload); err != nil {
		return
	}
	if masked {
		maskBytes(payload, payload, mask, 0)
	}
	return
}

// ReadText returns one complete UTF-8 message, handling control frames in flight.
// A received close is acknowledged and reported as io.EOF.
func (c *Conn) ReadText() ([]byte, error) {
	return c.readMessage(nil)
}

func (c *Conn) WriteBinary(payload []byte) error {
	if len(payload) > MaxMessageSize {
		return errors.New("oversized binary message")
	}
	return c.writeFrame(binaryFrame, payload)
}

func (c *Conn) ReadPacket() ([]byte, bool, error) {
	var isBinary bool
	data, err := c.readMessage(&isBinary)
	return data, isBinary, err
}

func (c *Conn) readMessage(isBinary *bool) ([]byte, error) {
	var message []byte
	fragmented := false
	for {
		fin, opcode, payload, err := c.readFrame()
		if err != nil {
			return nil, err
		}
		switch opcode {
		case closeFrame:
			if len(payload) == 1 || (len(payload) >= 2 && !validCloseCode(binary.BigEndian.Uint16(payload))) {
				return nil, c.fail(1002, "invalid WebSocket close code")
			}
			if len(payload) > 2 && !utf8.Valid(payload[2:]) {
				return nil, c.fail(1007, "invalid WebSocket close reason")
			}
			_ = c.writeControlFrame(closeFrame, payload, time.Second)
			_ = c.Close()
			if len(payload) >= 2 {
				return nil, &CloseError{Code: binary.BigEndian.Uint16(payload), Reason: string(payload[2:])}
			}
			return nil, io.EOF
		case pingFrame:
			if err := c.writeControlFrame(pongFrame, payload, time.Second); err != nil && !errors.Is(err, net.ErrClosed) {
				return nil, err
			}
			continue
		case pongFrame:
			continue
		case textFrame, binaryFrame:
			if fragmented {
				return nil, c.fail(1002, "unexpected WebSocket data frame during fragmentation")
			}
			if opcode == binaryFrame && isBinary == nil {
				return nil, c.fail(1003, "WebSocket binary messages are unsupported")
			}
			if isBinary != nil {
				*isBinary = opcode == binaryFrame
			}
			message = payload
		case continuation:
			if !fragmented {
				return nil, c.fail(1002, "unexpected WebSocket continuation")
			}
			if len(message)+len(payload) > MaxMessageSize {
				return nil, c.fail(1009, "WebSocket message too large")
			}
			message = append(message, payload...)
		}
		if fin {
			if (isBinary == nil || !*isBinary) && !utf8.Valid(message) {
				return nil, c.fail(1007, "invalid WebSocket UTF-8 message")
			}
			return message, nil
		}
		fragmented = true
	}
}

func validCloseCode(code uint16) bool {
	return (code >= 1000 && code <= 1014 && code != 1004 && code != 1005 && code != 1006) ||
		(code >= 3000 && code <= 4999)
}
