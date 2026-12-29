//go:build (linux && !android) || hoptest

package core

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	quic "github.com/apernet/quic-go"
	"github.com/apernet/quic-go/congestion"
	"portrelay/internal/linkcc/bbr"
)

// An optional, separately authenticated transport for the opaque client-to-exit
// TLS stream. Its only destination is the existing local bond listener.
const hopALPN = "portrelay-hop/1"
const hopProbeBytes = 128 << 10
const (
	hopTCP = iota
	hopQUIC
	hopBBR
)

var hopNames = [...]string{"tcp", "quic", "quic-bbr"}
var relayHop atomic.Pointer[hopLink]
var hopSlots = make(chan struct{}, 64)

type hopLink struct {
	ctx      context.Context
	target   string
	tls      *tls.Config
	mu       sync.Mutex
	mode     int
	next     time.Time
	revision uint64
	results  [3]hopResult
	rates    [3]float64
	updated  [3]time.Time
	failedAt [3]time.Time
	strike   time.Time
	failures int
	testing  bool
	backoff  time.Time
	slots    chan struct{}
}

func forwardHop(c net.Conn, target string) bool {
	h := relayHop.Load()
	return h != nil && h.target == target && h.forward(c)
}
func acceptHop(c net.Conn, state tls.ConnectionState) bool {
	if state.NegotiatedProtocol != hopALPN {
		return false
	}
	serveHop(c, state)
	return true
}

func setupHop(ctx context.Context, dir string, c config, cfg *tls.Config, targets map[string]string, endpoints []string) {
	dir = filepath.Join(dir, "link")
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return
	}
	role := "client"
	if c.BondExit {
		role = "server"
	} else if targets[bondRoute] == "" {
		return
	}
	tc, err := identity(dir, role)
	if err != nil {
		log.Printf("节点传输证书不可用，保留原 TCP: %v", err)
		return
	}
	tc.NextProtos = []string{hopALPN}
	if !c.BondExit {
		h := &hopLink{ctx: ctx, target: targets[bondRoute], tls: tc, slots: make(chan struct{}, 16)}
		relayHop.Store(h)
		h.refresh()
		return
	}
	if len(endpoints) != 1 {
		log.Print("节点传输仅支持单一出口端口")
		return
	}
	cfg.GetConfigForClient = func(hi *tls.ClientHelloInfo) (*tls.Config, error) {
		if len(hi.SupportedProtos) == 1 && hi.SupportedProtos[0] == hopALPN {
			return tc, nil
		}
		return nil, nil
	}
	ln, err := quic.ListenAddr(endpoints[0], tc, hopQUICConfig())
	if err != nil {
		log.Printf("节点 QUIC 监听失败，保留 TCP: %v", err)
		return
	}
	log.Printf("已启用节点传输 TCP/QUIC %s", endpoints[0])
	go func() {
		defer ln.Close()
		for {
			q, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			go func() {
				deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				s, err := q.AcceptStream(deadline)
				if err != nil {
					q.CloseWithError(0, "")
					return
				}
				stream := &hopStream{Stream: s, q: q}
				defer stream.Close()
				serveHop(stream, q.ConnectionState().TLS)
			}()
		}
	}()
}

func hopQUICConfig() *quic.Config {
	return &quic.Config{HandshakeIdleTimeout: 2 * time.Second, MaxIdleTimeout: 45 * time.Second, KeepAlivePeriod: 15 * time.Second, MaxIncomingStreams: 1, MaxIncomingUniStreams: -1}
}

// quic-go's default sender increments ConnectionStats.PacketsLost itself.
// Mirror those notifications for the custom sender, keeping the extended
// batch ACK/loss callback intact. Do not count that batch a second time.
type hopBBRStats struct {
	congestion.CongestionControlEx
	lost atomic.Uint64
}

func (c *hopBBRStats) OnCongestionEvent(pn congestion.PacketNumber, n, prior congestion.ByteCount) {
	c.lost.Add(1)
	c.CongestionControlEx.OnCongestionEvent(pn, n, prior)
}

type hopStream struct {
	bbrStats *hopBBRStats
	*quic.Stream
	q       *quic.Conn
	writeMu sync.Mutex
	once    sync.Once
}

func (s *hopStream) LocalAddr() net.Addr  { return s.q.LocalAddr() }
func (s *hopStream) RemoteAddr() net.Addr { return s.q.RemoteAddr() }
func (s *hopStream) Write(b []byte) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.Stream.Write(b)
}
func (s *hopStream) Close() error {
	s.once.Do(func() {
		s.CancelRead(0)
		if s.writeMu.TryLock() {
			s.Stream.Close()
			s.writeMu.Unlock()
		} else {
			s.CancelWrite(0)
		}
		// Allow FIN and the final application ACK to leave before closing the QUIC connection.
		time.AfterFunc(2*time.Second, func() { s.q.CloseWithError(0, "") })
	})
	return nil
}

func serveHop(c net.Conn, state tls.ConnectionState) {
	if state.NegotiatedProtocol != hopALPN || len(state.VerifiedChains) == 0 {
		return
	}
	select {
	case hopSlots <- struct{}{}:
		defer func() { <-hopSlots }()
	default:
		return
	}
	c.SetDeadline(time.Now().Add(8 * time.Second))
	var op [1]byte
	if _, err := io.ReadFull(c, op[:]); err != nil {
		return
	}
	switch op[0] {
	case 0:
		if _, err := io.CopyN(io.Discard, c, hopProbeBytes); err == nil {
			c.Write([]byte{1})
		}
	case 1:
		host, port, err := net.SplitHostPort(c.LocalAddr().String())
		if err != nil {
			return
		}
		if net.ParseIP(host).IsUnspecified() {
			host = "127.0.0.1"
		}
		serveBondStream(c, "hop:"+fingerprint(state.PeerCertificates[0].Raw), map[string]string{hopALPN: net.JoinHostPort(host, port)})
	}
}

func (h *hopLink) dial(ctx context.Context, mode int) (net.Conn, error) {
	if mode == hopTCP {
		d := tls.Dialer{Config: h.tls}
		c, err := d.DialContext(ctx, "tcp", h.target)
		if err != nil {
			return nil, err
		}
		if c.(*tls.Conn).ConnectionState().NegotiatedProtocol != hopALPN {
			c.Close()
			return nil, errors.New("出口未支持节点传输")
		}
		return c, nil
	}
	q, err := quic.DialAddr(ctx, h.target, h.tls, hopQUICConfig())
	if err != nil {
		return nil, err
	}
	var stats *hopBBRStats
	if mode == hopBBR {
		stats = &hopBBRStats{CongestionControlEx: bbr.NewBbrSender(bbr.DefaultClock{}, min(q.InitialPacketSize(), bbr.GetInitialPacketSize(q.RemoteAddr())), bbr.ProfileStandard)}
		q.SetCongestionControl(stats)
	}
	s, err := q.OpenStreamSync(ctx)
	if err != nil {
		q.CloseWithError(0, "")
		return nil, err
	}
	return &hopStream{Stream: s, q: q, bbrStats: stats}, nil
}

func (h *hopLink) open(ctx context.Context, mode int, hello bondHello) (*bondLane, error) {
	ctx, cancel := context.WithTimeout(ctx, 2200*time.Millisecond)
	defer cancel()
	c, err := h.dial(ctx, mode)
	if err != nil {
		return nil, err
	}
	end, _ := ctx.Deadline()
	c.SetDeadline(end)
	var ok bool
	if _, err = c.Write([]byte{1}); err == nil {
		err = sendFrame(c, hello)
	}
	if err == nil {
		err = readFrame(c, &ok)
	}
	if err != nil || !ok {
		c.Close()
		if err == nil {
			err = errSessionEnded
		}
		return nil, err
	}
	c.SetDeadline(time.Time{})
	lane := newLane(c, hello, nil)
	// Bound the initial queue while the path learns its delivery rate.
	lane.credit = 6 * bondBlock
	return lane, nil
}

// Never replay a client stream into a second session. Once accepted, a failed
// path is replaced using the same session ID and sequence space.
func (h *hopLink) forward(c net.Conn) bool {
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		return false
	}
	h.refresh()
	h.mu.Lock()
	mode, blocked, revision := h.mode, time.Now().Before(h.backoff), h.revision
	h.mu.Unlock()
	if blocked {
		return false
	}
	var id [32]byte
	if _, err := rand.Read(id[:]); err != nil {
		return false
	}
	hello := bondHello{Host: "primary", ID: hex.EncodeToString(id[:]), Route: hopALPN}
	first, err := h.open(h.ctx, mode, hello)
	if err != nil {
		h.failed(mode, revision, err, true)
		return false
	}
	if _, err = c.Write([]byte{0}); err != nil {
		first.Close()
		return true
	}
	c.SetDeadline(time.Time{})
	s := newBond(context.Background(), c, nil)
	// Only count time with payload outstanding. Small control exchanges,
	// helper ACKs and idle connections must not bias protocol selection.
	var delivered int
	var busy time.Duration
	s.hop = func(n int, elapsed time.Duration, failure error) {
		if failure != nil {
			h.failed(mode, revision, failure, false)
			return
		}
		delivered += n
		busy += elapsed
		if delivered >= 128<<10 && busy >= 500*time.Millisecond {
			h.observe(mode, float64(delivered)/busy.Seconds())
			delivered, busy = 0, 0
		}
	}
	log.Printf("节点传输使用 %s", hopNames[mode])
	hello.Join = true
	go func() {
		for i := 0; i < 3; {
			select {
			case <-s.ctx.Done():
				return
			case demand := <-s.demand:
				if demand == 1 {
					log.Printf("节点 %s 请求 TCP 补路，保留当前协议", hopNames[mode])
				}
				if demand == 2 && mode != hopTCP {
					continue
				}
			}
			hello.Host = "helper" + string(rune('0'+i))
			i++
			next, e := h.open(s.ctx, hopTCP, hello)
			if e != nil {
				if s.ctx.Err() == nil {
					log.Printf("节点 TCP 补路失败: %v", e)
					if errors.Is(e, errSessionEnded) {
						// An exit cannot restore a deleted session by joining the same ID.
						return
					}
				}
				continue
			}
			select {
			case s.joins <- next:
				log.Printf("节点传输已加入 TCP 辅助连接")
			case <-s.ctx.Done():
				next.Close()
				return
			}
		}
	}()
	s.run(first)
	return true
}
