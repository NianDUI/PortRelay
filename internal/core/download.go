package core

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

// A second, authenticated path carries only numbered downstream data.
// The original TLS connection keeps uploads and the single TCP target alive.
const downloadPrefix = "\x00portrelay-download-v1/"
const downloadBlock = 32 << 10
const downloadWindow = 16
const ackTimeout = 3 * time.Second

type downloadKeys struct {
	id string
	cipher.AEAD
	ackKey []byte
}

func keysForDownload(conn net.Conn) (downloadKeys, error) {
	var k downloadKeys
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return k, fmt.Errorf("下载通道需要 TLS")
	}
	state := tlsConn.ConnectionState()
	secret, err := state.ExportKeyingMaterial("EXPORTER-PortRelay-download-v1", nil, 64)
	if err != nil {
		return k, err
	}
	k.id = downloadPrefix + fingerprint(secret)
	k.ackKey = secret[32:]
	block, err := aes.NewCipher(secret[:32])
	if err != nil {
		return k, err
	}
	k.AEAD, err = cipher.NewGCM(block)
	return k, err
}
func (k downloadKeys) ack(seq uint64) []byte {
	mac := hmac.New(sha256.New, k.ackKey)
	mac.Write(binary.BigEndian.AppendUint64(nil, seq))
	return mac.Sum(nil)
}

type chunk struct {
	seq  uint64
	data []byte
}

func (c chunk) packet(keys *downloadKeys) []byte {
	h := make([]byte, 12, 12+len(c.data)+16)
	binary.BigEndian.PutUint64(h, c.seq)
	binary.BigEndian.PutUint32(h[8:], uint32(len(c.data)))
	if keys != nil {
		return keys.Seal(h, h, c.data, nil)
	}
	return append(h, c.data...)
}
func readChunk(r io.Reader, k *downloadKeys) (chunk, error) {
	var hdr [12]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return chunk{}, err
	}
	n := binary.BigEndian.Uint32(hdr[8:])
	if n > downloadBlock || n == 0 && k != nil {
		return chunk{}, fmt.Errorf("下载数据块长度无效")
	}
	if k != nil {
		n += uint32(k.Overhead())
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(r, data); err != nil {
		return chunk{}, err
	}
	if k != nil {
		var err error
		data, err = k.Open(data[:0], hdr[:], data, nil)
		if err != nil {
			return chunk{}, err
		}
	}
	return chunk{binary.BigEndian.Uint64(hdr[:]), data}, nil
}

type downloadSender struct {
	net.Conn
	keys     downloadKeys
	owner    string
	mu       sync.Mutex
	seq      uint64
	side     net.Conn
	queue    chan chunk
	pending  []chunk
	finished bool
	parallel bool
}

// Exactly one goroutine writes to the primary at a time, including replay.
func (s *downloadSender) Write(b []byte) (int, error) {
	total := 0
	for len(b) > 0 {
		n := min(len(b), downloadBlock)
		s.mu.Lock()
		c := chunk{s.seq, b[:n]}
		s.seq++
		if len(s.pending) > 0 && c.seq-s.pending[0].seq >= 64 {
			s.replayLocked()
		}
		useSide := s.side != nil && len(s.pending) < downloadWindow && n >= 2048 && (!s.parallel || c.seq%3 != 0)
		var err error
		if useSide {
			c.data = append([]byte(nil), c.data...)
			if len(s.pending) == 0 {
				s.side.SetReadDeadline(time.Now().Add(ackTimeout))
			}
			s.pending = append(s.pending, c)
			s.queue <- c
		} else {
			_, err = s.Conn.Write(c.packet(nil))
		}
		s.mu.Unlock()
		if err != nil {
			return total, err
		}
		total += n
		b = b[n:]
	}
	return total, nil
}
func (s *downloadSender) replayLocked() {
	if s.side == nil {
		return
	}
	s.side.Close()
	s.side = nil
	close(s.queue)
	for _, c := range s.pending {
		if _, err := s.Conn.Write(c.packet(nil)); err != nil {
			s.Conn.Close()
			break
		}
	}
	s.pending = nil
}
func (s *downloadSender) CloseWrite() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finished = true
	s.replayLocked()
	if _, err := s.Conn.Write((chunk{seq: s.seq}).packet(nil)); err != nil {
		return err
	}
	return s.Conn.(interface{ CloseWrite() error }).CloseWrite()
}
func (s *downloadSender) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finished = true
	s.pending = nil
	s.replayLocked()
}
func (s *downloadSender) attach(conn net.Conn) {
	s.mu.Lock()
	if s.finished || s.queue != nil {
		s.mu.Unlock()
		return
	}
	if sendFrame(conn, meshReply{Download: true}) != nil {
		s.mu.Unlock()
		return
	}
	conn.SetDeadline(time.Time{})
	queue := make(chan chunk, downloadWindow)
	s.side = conn
	s.queue = queue
	s.mu.Unlock()
	go func() {
		for c := range queue {
			conn.SetWriteDeadline(time.Now().Add(ackTimeout))
			if _, err := conn.Write(c.packet(&s.keys)); err != nil {
				conn.Close()
				return
			}
		}
	}()
	defer func() { s.mu.Lock(); s.replayLocked(); s.mu.Unlock() }()
	var ack [sha256.Size]byte
	for {
		if _, err := io.ReadFull(conn, ack[:]); err != nil {
			return
		}
		s.mu.Lock()
		if len(s.pending) == 0 || !hmac.Equal(ack[:], s.keys.ack(s.pending[0].seq)) {
			s.mu.Unlock()
			return
		}
		s.pending[0] = chunk{}
		s.pending = s.pending[1:]
		if len(s.pending) > 0 {
			conn.SetReadDeadline(time.Now().Add(ackTimeout))
		} else {
			conn.SetReadDeadline(time.Time{})
		}
		s.mu.Unlock()
	}
}

// The reserved operation is signed as its own route. Older peers reject it
// before dialing a target, rather than opening a second application connection.
func (m *mesh) joinDownload(conn net.Conn, q meshRequest) {
	if len(q.Exits) != 1 || q.Probe || q.Target != "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for _, e := range m.candidates(q) {
		if e.host == "" {
			continue
		}
		peer, err := m.dialPeer(ctx, e, q, &pathStat{})
		if err != nil {
			sendFrame(conn, meshReply{Error: "节点间下载通道不可用"})
			return
		}
		defer peer.Close()
		if sendFrame(conn, meshReply{Download: true}) != nil {
			return
		}
		conn.SetDeadline(time.Time{})
		bridge(conn, peer)
		return
	}
}
func (m *mesh) downloadOwner(q meshRequest) *downloadSender {
	if q.Probe || q.Target != "" || len(q.Exits) > 0 || !strings.HasPrefix(q.Route, downloadPrefix) {
		return nil
	}
	v, ok := m.downloads.Load(q.Route)
	if !ok {
		return nil
	}
	s := v.(*downloadSender)
	if q.Signer != s.owner {
		return nil
	}
	return s
}

type received struct {
	chunk
	side  net.Conn
	meter *capacity
	err   error
}
type downloadReader struct {
	net.Conn
	ctx     context.Context
	cancel  context.CancelFunc
	keys    downloadKeys
	inbox   chan received
	waiting map[uint64]received
	seq     uint64
	tail    []byte
	eof     bool
	f       *flow
	primary *pool
	once    sync.Once
}

func downloadStream(ctx context.Context, conn net.Conn, primary *pool, f *flow) (*downloadReader, error) {
	keys, err := keysForDownload(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	r := &downloadReader{Conn: conn, ctx: ctx, cancel: cancel, primary: primary, keys: keys, f: f, inbox: make(chan received), waiting: make(map[uint64]received)}
	go r.receive(conn, nil, primary.meter)
	return r, nil
}
func (r *downloadReader) CloseWrite() error {
	return r.Conn.(interface{ CloseWrite() error }).CloseWrite()
}
func (r *downloadReader) Close() error { r.cancel(); return r.Conn.Close() }
func (r *downloadReader) receive(conn net.Conn, key *downloadKeys, meter *capacity) {
	for {
		c, err := readChunk(conn, key)
		part := received{chunk: c, meter: meter, err: err}
		if key != nil {
			if err != nil {
				return
			}
			part.side = conn
		}
		select {
		case r.inbox <- part:
		case <-r.ctx.Done():
			return
		}
		if err != nil || len(c.data) == 0 {
			return
		}
	}
}
func (r *downloadReader) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	if r.eof {
		return 0, io.EOF
	}
	for len(r.tail) == 0 {
		part, ok := r.waiting[r.seq]
		if !ok {
			select {
			case part = <-r.inbox:
			case <-r.ctx.Done():
				return 0, r.ctx.Err()
			}
			if part.err != nil {
				if part.err == io.EOF {
					return 0, io.ErrUnexpectedEOF
				}
				return 0, part.err
			}
			if part.seq < r.seq {
				continue
			}
			if part.seq > r.seq {
				if part.seq-r.seq > 128 {
					return 0, fmt.Errorf("下载重排窗口溢出")
				}
				r.waiting[part.seq] = part
				continue
			}
		}
		delete(r.waiting, r.seq)
		if len(part.data) == 0 {
			r.eof = true
			return 0, io.EOF
		}
		if part.side != nil {
			if r.f != nil {
				r.f.sideBytes.Add(int64(len(part.data)))
			}
			part.side.SetWriteDeadline(time.Now().Add(time.Second))
			if _, err := part.side.Write(r.keys.ack(part.seq)); err != nil {
				part.side.Close()
			}
		}
		part.meter.add(time.Now().Unix(), len(part.data), false)
		r.seq++
		r.tail = part.data
	}
	n := copy(b, r.tail)
	r.tail = r.tail[n:]
	return n, nil
}

func (r *downloadReader) promote() {
	r.once.Do(func() { go r.connectSide() })
}
func worthwhileSide(initial, helper utilization, parallel bool) bool {
	if helper.Busy || helper.Forced || helper.Penalty >= 0.25 || helper.available() <= 0 {
		return false
	}
	return parallel || helper.available() > max(initial.available()*1.1, initial.Limit*0.35)
}

func (r *downloadReader) connectSide() {
	route := r.f.route
	first := r.primary
	ranked, _ := route.choose(int64(route.Policy.Threshold) << 20)
	now := time.Now()
	initial := first.usage(now.Unix())
	for _, node := range ranked {
		if r.ctx.Err() != nil {
			return
		}
		if node.Host == first.Host || node.Type == "tcp" || node.Control == 0 || len(node.pin) == 0 || node.client.lease == nil || node.Mode == "off" {
			continue
		}
		if route.Policy.LargeNode != "" && route.Policy.LargeNode != "auto" && node.Host != route.Policy.LargeNode {
			continue
		}
		load := node.usage(now.Unix())
		if !worthwhileSide(initial, load, route.Policy.Download == "parallel") {
			continue
		}
		stats := route.stats
		stats.Lock()
		fail := stats.failed[node.Host]
		path := stats.paths[node.Host][first.Host]
		stats.Unlock()
		if now.Sub(fail) < route.penalty || path.Error != "" && now.Unix()-path.At < runningRules.Load().CooldownSeconds {
			continue
		}
		if first.client.lease.ctx.Err() != nil || node.client.lease.ctx.Err() != nil {
			return
		}
		// Use an independent short-lived lease. A slow helper cannot block the
		// normal lease mutex or delay data on the existing connection.
		ctx, cancel := context.WithTimeout(r.ctx, 10*time.Second)
		l := lease{ctx: ctx, node: node.relay}
		aux, err := l.acquire(node.client)
		var conn net.Conn
		var response meshReply
		if err == nil {
			q := meshRequest{Route: r.keys.id, entryPin: node.pin, Exits: []candidate{{Host: first.Host, Port: first.Control, ControlBackup: first.ControlBackup, Ports: first.Ports, Cert: first.pin}}}
			conn, response, err = aux.connectMesh(ctx, 0, q)
		}
		l.release()
		cancel()
		if err != nil || !response.Download {
			if conn != nil {
				conn.Close()
			}
			continue
		}
		r.f.mu.Lock()
		r.f.sideHost = node.Host
		r.f.sideActive = true
		r.f.mu.Unlock()
		stop := context.AfterFunc(r.ctx, func() { conn.Close() })
		r.receive(conn, &r.keys, node.meter)
		stop()
		conn.Close()
		r.f.mu.Lock()
		r.f.sideActive = false
		r.f.mu.Unlock()
		return
	}
}
