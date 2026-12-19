package core

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	packedTLS  = "portrelay-deflate/1"
	packedQUIC = "portrelay-quic-deflate/1"
	blockLimit = 32 << 10
)

var badBlock = errors.New("压缩块格式或长度无效")
var encoders = sync.Pool{New: func() any {
	w, _ := flate.NewWriter(io.Discard, flate.BestSpeed)
	return w
}}
var decoders = sync.Pool{New: func() any { return flate.NewReader(bytes.NewReader(nil)) }}

// Each record has independent DEFLATE state. Equal lengths mean literal data.
// Both lengths are checked before allocating and before delivering any bytes.
type packedConn struct {
	net.Conn
	saved           *atomic.Int64
	meter           *capacity
	framed          bool
	readMu, writeMu sync.Mutex
	pending         []byte
	skip            int
}

func pack(c net.Conn, saved *atomic.Int64) net.Conn { return &packedConn{Conn: c, saved: saved} }
func (c *packedConn) CloseWrite() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if w, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return w.CloseWrite()
	}
	return errors.New("传输不支持半关闭")
}
func (c *packedConn) account(plain, wire int, up bool) {
	if c.meter != nil && (up || !c.framed) {
		c.meter.add(time.Now().Unix(), wire+4, up)
	}
	if c.saved != nil {
		c.saved.Add(int64(plain - wire - 4))
	}
}
func (c *packedConn) Write(b []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	total := 0
	for len(b) > 0 {
		raw := b[:min(len(b), blockLimit)]
		var buf bytes.Buffer
		buf.Grow(len(raw) + 64)
		buf.Write([]byte{0, 0, 0, 0})
		if len(raw) >= 512 {
			if c.skip > 0 {
				c.skip--
			} else {
				w := encoders.Get().(*flate.Writer)
				w.Reset(&buf)
				_, err := w.Write(raw)
				if err == nil {
					err = w.Close()
				}
				w.Reset(io.Discard)
				encoders.Put(w)
				if err != nil {
					return total, err
				}
				if buf.Len() >= len(raw)+4 {
					buf.Truncate(4)
					c.skip = 8
				}
			}
		}
		if buf.Len() == 4 {
			buf.Write(raw)
		}
		frame := buf.Bytes()
		binary.BigEndian.PutUint16(frame, uint16(len(raw)))
		binary.BigEndian.PutUint16(frame[2:], uint16(len(frame)-4))
		n, err := c.Conn.Write(frame)
		if err != nil {
			return total, err
		}
		if n != len(frame) {
			return total, io.ErrShortWrite
		}
		c.account(len(raw), n-4, true)
		total += len(raw)
		b = b[len(raw):]
	}
	return total, nil
}
func readBlock(r io.Reader) ([]byte, int, error) {
	var h [4]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return nil, 0, err
	}
	size, n := int(binary.BigEndian.Uint16(h[:])), int(binary.BigEndian.Uint16(h[2:]))
	if n == 0 || n > size || size > blockLimit {
		return nil, 0, badBlock
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, 0, io.ErrUnexpectedEOF
	}
	if size == n {
		return payload, n, nil
	}
	src := bytes.NewReader(payload)
	out := make([]byte, size+1)
	decoder := decoders.Get().(io.ReadCloser)
	if err := decoder.(flate.Resetter).Reset(src, nil); err != nil {
		return nil, 0, badBlock
	}
	count, err := io.ReadFull(decoder, out)
	closeErr := decoder.Close()
	decoders.Put(decoder)
	if count != size || err != io.ErrUnexpectedEOF || closeErr != nil || src.Len() != 0 {
		return nil, 0, badBlock
	}
	return out[:size], n, nil
}
func (c *packedConn) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if len(c.pending) == 0 {
		raw, n, err := readBlock(c.Conn)
		if err != nil {
			return 0, err
		}
		c.account(len(raw), n, false)
		c.pending = raw
	}
	n := copy(b, c.pending)
	c.pending = c.pending[n:]
	if len(c.pending) == 0 {
		c.pending = nil
	}
	return n, nil
}
