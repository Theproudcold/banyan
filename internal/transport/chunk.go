package transport

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"
	"unicode/utf8"
)

// Each direction has a single ordered stream. The receiver acknowledges
// cumulative offsets. A reconnect offers the same digest and starts at the
// last received boundary. Nothing is delivered until the full hash matches.
const (
	beginFrame byte = 1
	dataFrame  byte = 2
	ackFrame   byte = 3
	headerSize      = 1 + sha256.Size + 4
	window          = 4
	partialTTL      = 5 * time.Minute
	cacheLimit      = 128 << 20
)

var errChunk = errors.New("invalid binary transfer")

type packetConn interface {
	ReadPacket() ([]byte, bool, error)
	WriteBinary([]byte) error
}

func SupportsBinary(c Conn) bool { _, ok := c.(packetConn); return ok }

type digest = [sha256.Size]byte
type partialKey struct {
	Owner  string
	Digest digest
}
type partial struct {
	key   partialKey
	total int
	data  []byte
	stamp time.Time
}
type cached struct {
	*partial
	timer *time.Timer
}

// ResumeCache holds only disconnected transfers. Active buffers are owned
// exclusively by their reader. Entries are scoped to the authenticated peer.
type ResumeCache struct {
	mu      sync.Mutex
	entries map[partialKey]*cached
	bytes   int
}

func (c *ResumeCache) take(key partialKey) *partial {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry := c.entries[key]; entry != nil {
		c.remove(entry)
		return entry.partial
	}
	return nil
}
func (c *ResumeCache) remove(e *cached) {
	e.timer.Stop()
	delete(c.entries, e.key)
	c.bytes -= cap(e.data)
}
func (c *ResumeCache) keep(p *partial) {
	if len(p.data) == 0 || len(p.data) >= p.total {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[partialKey]*cached)
	}
	if old := c.entries[p.key]; old != nil {
		if len(old.data) >= len(p.data) {
			return
		}
		c.remove(old)
	}
	if c.bytes+cap(p.data) > cacheLimit || len(c.entries) >= 128 {
		return
	}
	e := &cached{partial: p}
	e.timer = time.AfterFunc(partialTTL, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.entries[p.key] == e {
			c.remove(e)
		}
	})
	c.entries[p.key] = e
	c.bytes += cap(p.data)
}

func frame(kind byte, id digest, offset int) []byte {
	buf := make([]byte, headerSize)
	buf[0] = kind
	copy(buf[1:], id[:])
	binary.BigEndian.PutUint32(buf[headerSize-4:], uint32(offset))
	return buf
}

func nextUnescapedQuote(data []byte, from int) int {
	for i := from; i < len(data); i++ {
		switch data[i] {
		case '\\':
			i++
		case '"':
			return i
		}
	}
	return -1
}

// JSON cannot contain 0xff. Use it to mark long base64 strings, so the
// existing job and artifact schemas can travel as binary without a second
// base64 layer. Keep non-canonical values byte-for-byte unchanged.
func pack(raw []byte) []byte {
	var out []byte
	start := 0
	for pos := 0; pos < len(raw); {
		i := bytes.IndexByte(raw[pos:], '"')
		if i < 0 {
			break
		}
		i += pos + 1
		j := nextUnescapedQuote(raw, i)
		if j < 0 {
			break
		}
		pos = j + 1
		if j-i < 1024 || (j-i)%4 != 0 {
			continue
		}
		value := raw[i:j]
		// json.Marshal cannot emit unescaped CR/LF inside a string.
		buf, err := base64.StdEncoding.Strict().AppendDecode(nil, value)
		if err != nil {
			continue
		}
		out = append(out, raw[start:i]...)
		out = append(out, 0xff)
		out = binary.BigEndian.AppendUint32(out, uint32(len(buf)))
		out = append(out, buf...)
		start = j
	}
	if out == nil {
		return raw
	}
	return append(out, raw[start:]...)
}

func unpack(data []byte) ([]byte, error) {
	var out []byte
	for {
		i := bytes.IndexByte(data, 0xff)
		if i < 0 {
			break
		}
		if len(data)-i < 5 {
			return nil, errChunk
		}
		n := int(binary.BigEndian.Uint32(data[i+1:]))
		if n < 1 || n > len(data)-i-5 || len(out)+i+base64.StdEncoding.EncodedLen(n) > MaxMessageSize {
			return nil, errChunk
		}
		out = append(out, data[:i]...)
		out = base64.StdEncoding.AppendEncode(out, data[i+5:i+5+n])
		data = data[i+5+n:]
	}
	if len(out)+len(data) > MaxMessageSize {
		return nil, errChunk
	}
	if out != nil {
		data = append(out, data...)
	}
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("%w: invalid utf8", errChunk)
	}
	return data, nil
}
