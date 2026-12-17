package core

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"
)

const (
	udpALPN   = "portrelay-udp-v1"
	quicALPN  = "portrelay-quic-v1"
	maxPacket = 65507
)

// A tunnel carries one TCP byte stream or one UDP source association. Route
// names are resolved exclusively against the authenticated server's config.
func serveTunnel(conn net.Conn, routes []route, udpOnly bool) {
	conn.SetDeadline(time.Now().Add(timeout))
	var header [2]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return
	}
	udp := header[0] == 17
	if (!udp && (udpOnly || header[0] != 6)) || header[1] == 0 {
		return
	}
	name := make([]byte, int(header[1]))
	if _, err := io.ReadFull(conn, name); err != nil {
		return
	}
	target := ""
	for _, r := range routes {
		if r.Name == string(name) && ((udp && r.udp()) || (!udp && r.tcp())) {
			target = r.Target
			break
		}
	}
	if target == "" {
		conn.Write([]byte{1})
		return
	}
	network := "tcp"
	if udp {
		network = "udp"
	}
	remote, err := net.DialTimeout(network, target, timeout)
	if err != nil {
		conn.Write([]byte{2})
		return
	}
	defer remote.Close()
	if _, err = conn.Write([]byte{0}); err != nil {
		return
	}
	conn.SetDeadline(time.Time{})
	if !udp {
		bridge(conn, remote)
		return
	}
	// Only activity on this association extends its lifetime.
	stream := &packetStream{conn}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer remote.Close()
		buf := make([]byte, maxPacket+1)
		for {
			n, err := remote.Read(buf)
			if err != nil || n > maxPacket {
				conn.Close()
				return
			}
			conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if _, err = stream.Write(buf[:n]); err != nil {
				conn.Close()
				return
			}
			conn.SetReadDeadline(time.Now().Add(6 * time.Minute))
		}
	}()
	buf := make([]byte, maxPacket)
	conn.SetReadDeadline(time.Now().Add(6 * time.Minute))
	for {
		n, err := stream.Read(buf)
		if err != nil {
			break
		}
		remote.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err = remote.Write(buf[:n]); err != nil {
			break
		}
		conn.SetReadDeadline(time.Now().Add(6 * time.Minute))
	}
	remote.Close()
	<-done
}

// Two-byte big endian lengths preserve empty packets and message boundaries
// even when TLS or QUIC splits or merges stream writes.
type packetStream struct{ net.Conn }

func (s *packetStream) Read(b []byte) (int, error) {
	var h [2]byte
	if _, e := io.ReadFull(s.Conn, h[:]); e != nil {
		return 0, e
	}
	n := int(binary.BigEndian.Uint16(h[:]))
	if n > maxPacket || n > len(b) {
		return 0, io.ErrShortBuffer
	}
	return io.ReadFull(s.Conn, b[:n])
}
func (s *packetStream) Write(b []byte) (int, error) {
	if len(b) > maxPacket {
		return 0, io.ErrShortBuffer
	}
	frame := make([]byte, len(b)+2)
	binary.BigEndian.PutUint16(frame, uint16(len(b)))
	copy(frame[2:], b)
	n, err := s.Conn.Write(frame)
	if err == nil && n != len(frame) {
		err = io.ErrShortWrite
	}
	return max(0, n-2), err
}

type quicStream struct {
	*quic.Stream
	session *quic.Conn
	socket  net.PacketConn
}

func (q *quicStream) LocalAddr() net.Addr  { return q.session.LocalAddr() }
func (q *quicStream) RemoteAddr() net.Addr { return q.session.RemoteAddr() }
func (q *quicStream) CloseWrite() error    { return q.Stream.Close() }
func (q *quicStream) Close() error {
	err := q.session.CloseWithError(0, "")
	if q.socket != nil {
		q.socket.Close()
	}
	return err
}
func tunnelConfig() *quic.Config {
	return &quic.Config{MaxIncomingStreams: 1, MaxIncomingUniStreams: -1, HandshakeIdleTimeout: timeout, MaxIdleTimeout: 6 * time.Minute}
}

// Own the packet socket so a retiring worker releases the port before the
// replacement worker starts, even if a QUIC peer is still connected.
type quicServer struct {
	transport *quic.Transport
	closed    atomic.Bool
}

func (s *quicServer) Close() error {
	if s.closed.Swap(true) {
		return nil
	}
	s.transport.Close()
	return s.transport.Conn.Close()
}

func startQUIC(ctx context.Context, addr string, c config, cfg *tls.Config, g *mesh) (*quicServer, error) {
	// Mesh peer and pairing ALPNs must never weaken the client certificate check.
	tc := cfg.Clone()
	tc.NextProtos = []string{quicALPN}
	tc.GetConfigForClient = nil
	tc.SessionTicketsDisabled = true
	if g != nil && g.hub != nil {
		tc.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) { return g.hub.clientConfig(tc), nil }
	}
	socket, err := net.ListenPacket(listenNetwork("udp", addr), addr)
	if err != nil {
		return nil, err
	}
	server := &quicServer{transport: &quic.Transport{Conn: socket}}
	l, err := server.transport.Listen(tc, tunnelConfig())
	if err != nil {
		socket.Close()
		return nil, err
	}
	business.Add(1)
	go func() {
		defer business.Done()
		for {
			session, err := l.Accept(ctx)
			if err != nil {
				return
			}
			business.Add(1)
			go func() {
				defer business.Done()
				defer session.CloseWithError(0, "")
				deadline, cancel := context.WithTimeout(ctx, timeout)
				stream, err := session.AcceptStream(deadline)
				cancel()
				if err != nil {
					return
				}
				conn := &quicStream{Stream: stream, session: session}
				serveTunnel(conn, c.Routes, false)
				// A QUIC connection close does not wait for outstanding stream data.
				conn.CloseWrite()
				select {
				case <-session.Context().Done():
				case <-time.After(timeout):
				}
			}()
		}
	}()
	return server, nil
}

func (p *pool) endpoint() string {
	if p.Control != 0 {
		return net.JoinHostPort(p.Host, strconv.Itoa(p.Control))
	}
	return p.client.endpoints[p.client.current.Load()]
}
func (p *pool) deferQUIC() { p.quicRetry.Store(time.Now().Add(30 * time.Second).UnixNano()) }

func (p *pool) dialQUIC(ctx context.Context, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("未找到 %s 的地址", host)
	}
	n, _ := strconv.Atoi(port)
	peer := &net.UDPAddr{IP: ips[0].IP, Zone: ips[0].Zone, Port: n}
	network := "udp4"
	if peer.IP.To4() == nil {
		network = "udp6"
	}
	lc := net.ListenConfig{}
	if bind := p.client.dialer.Control; bind != nil {
		lc.Control = func(network, _ string, fd syscall.RawConn) error { return bind(network, peer.String(), fd) }
	}
	socket, err := lc.ListenPacket(ctx, network, ":0")
	if err != nil {
		return nil, err
	}
	tc := p.client.cfg.Clone()
	tc.NextProtos = []string{quicALPN}
	session, err := quic.Dial(ctx, socket, peer, tc, tunnelConfig())
	if err != nil {
		socket.Close()
		return nil, err
	}
	stream, err := session.OpenStreamSync(ctx)
	if err != nil {
		session.CloseWithError(0, "")
		socket.Close()
		return nil, err
	}
	return &quicStream{stream, session, socket}, nil
}

func (p *pool) tunnel(ctx context.Context, key string, udp, useQUIC bool) (conn net.Conn, err error) {
	addr := p.endpoint()
	limit := p.client.dialer.Timeout
	if limit <= 0 {
		limit = timeout
	}
	transport := "TCP/TLS"
	if useQUIC {
		transport = "QUIC"
		limit = min(limit, 1800*time.Millisecond)
	}
	start := time.Now()
	defer func() { trace(ctx, transport+" "+addr, start, err) }()
	dial, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if useQUIC {
		conn, err = p.dialQUIC(dial, addr)
		if err != nil && ctx.Err() == nil {
			p.deferQUIC()
		}
	} else {
		tc := p.client.cfg.Clone()
		tc.NextProtos = []string{udpALPN}
		d := tls.Dialer{Config: tc, NetDialer: &p.client.dialer}
		conn, err = d.DialContext(dial, "tcp", addr)
		if err == nil && conn.(*tls.Conn).ConnectionState().NegotiatedProtocol != udpALPN {
			conn.Close()
			return nil, fmt.Errorf("中转不支持 UDP")
		}
	}
	if err != nil {
		return nil, err
	}
	active := conn
	stop := context.AfterFunc(ctx, func() { active.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(limit))
	proto := byte(6)
	if udp {
		proto = 17
	}
	var ack [1]byte
	if _, err = conn.Write(append([]byte{proto, byte(len(key))}, key...)); err == nil {
		_, err = io.ReadFull(conn, ack[:])
	}
	if err == nil && ack[0] != 0 {
		err = targetError(ack[0])
	}
	if err != nil {
		if _, denied := err.(targetError); useQUIC && !denied && ctx.Err() == nil {
			p.deferQUIC()
		}
		conn.Close()
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}
func (r *routeState) quicTCP(ctx context.Context, local net.Conn, p *pool) bool {
	if p.quicRetry.Load() > time.Now().UnixNano() {
		return false
	}
	start := time.Now()
	conn, err := p.tunnel(ctx, r.key(), false, true)
	r.stats.record("QUIC "+p.endpoint(), start, err)
	if err != nil {
		return false
	}
	defer conn.Close()
	r.stats.health(p.Host, true)
	r.pipe(ctx, local, conn, "中转 "+conn.RemoteAddr().String(), p.meter)
	return true
}
