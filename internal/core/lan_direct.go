package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/netip"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"
)

const rendezvousALPN = "portrelay-lan-discovery-v1"

// Address candidates are taken only from the authenticated QUIC transport.
// Clients cannot submit addresses. Both parties must be present for disclosure.
func (h *syncHub) rendezvous(ctx context.Context, q *quic.Conn) {
	certs := q.ConnectionState().TLS.PeerCertificates
	if len(certs) != 1 || !certValid(certs[0].Raw, false) {
		return
	}
	setup, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	stream, e := q.AcceptStream(setup)
	if e != nil {
		return
	}
	defer stream.Close()
	stream.SetDeadline(time.Now().Add(8 * time.Second))
	var req struct{ Peer string }
	if syncRead(stream, &req) != nil {
		return
	}
	p := lanPair{fingerprint(certs[0].Raw), req.Peer}
	inverse := lanPair{p.peer, p.local}
	h.Lock()
	if !h.canPair(p) {
		h.Unlock()
		return
	}
	if h.lanPresence == nil {
		h.lanPresence = map[lanPair]*quic.Conn{}
	}
	// A lost UDP socket cannot tell the hub to close its old session.
	// Only a freshly authenticated connection for this exact pair can
	// replace it. Never let the old handler remove its replacement.
	old := h.lanPresence[p]
	h.lanPresence[p] = q
	h.Unlock()
	if old != nil {
		old.CloseWithError(0, "")
	}
	defer func() {
		h.Lock()
		if h.lanPresence[p] == q {
			delete(h.lanPresence, p)
		}
		h.Unlock()
	}()
	var last string
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	sent := time.Time{}
	for {
		h.Lock()
		valid, changed, remote := h.lanPresence[p] == q && h.canPair(p), h.changed, h.lanPresence[inverse]
		h.Unlock()
		if !valid {
			return
		}
		addr := ""
		if remote != nil {
			addr = remote.RemoteAddr().String()
		}
		if addr != last || time.Since(sent) > 18*time.Second {
			stream.SetWriteDeadline(time.Now().Add(6 * time.Second))
			if syncWrite(stream, addr) != nil {
				return
			}
			sent = time.Now()
			last = addr
		}
		select {
		case <-ctx.Done():
			return
		case <-q.Context().Done():
			return
		case <-drain:
			return
		case <-changed:
		case <-ticker.C:
		}
	}
}

type lanDirect struct {
	transport *quic.Transport
	addr      *net.UDPAddr
	last      atomic.Int64
	rttMicros atomic.Int64
	misses    atomic.Uint32
}

func (d *lanDirect) ready() bool {
	return time.Since(time.Unix(0, d.last.Load())) < 12*time.Second
}
func (d *lanDirect) missed(previous int64, paired bool) {
	if previous == 0 || d.last.Load() != previous {
		return
	}
	// Avoid declaring a path dead on a single slow reply. A paired relay
	// allows earlier fallback; otherwise keep the original 12s grace period.
	if d.misses.Add(1) >= 2 && paired {
		d.last.CompareAndSwap(previous, 0)
	}
}
func (d *lanDirect) confirmed(previous int64, sent, now time.Time) {
	if !d.last.CompareAndSwap(previous, now.UnixNano()) {
		return
	}
	d.misses.Store(0)
	d.rttMicros.Store(max(1, now.Sub(sent).Microseconds()))
}
func (d *lanDirect) send(b []byte) bool {
	if !d.ready() {
		return false
	}
	_, e := d.transport.WriteTo(b, d.addr)
	if e != nil {
		d.last.Store(0)
	}
	return e == nil
}
func (l *lanLink) discover(ctx context.Context) {
	retry := 5 * time.Second
	for ctx.Err() == nil {
		if l.openDiscovery(ctx) {
			retry = 5 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retry):
		}
		retry = min(2*time.Minute, retry*2)
	}
}
func (l *lanLink) openDiscovery(ctx context.Context) bool {
	n := l.node
	c, err := x509.ParseCertificate(n.Cert)
	if err != nil {
		return false
	}
	roots := x509.NewCertPool()
	roots.AddCert(c)
	tc := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, ServerName: "server.portrelay", Certificates: []tls.Certificate{l.cert}, NextProtos: []string{rendezvousALPN}}
	addr := net.JoinHostPort(n.Host, strconv.Itoa(n.Control))
	var dialer net.Dialer
	if configureDialer(&dialer, "auto") != nil {
		return false
	}
	lc := net.ListenConfig{}
	if bind := dialer.Control; bind != nil {
		lc.Control = func(network, _ string, fd syscall.RawConn) error { return bind(network, addr, fd) }
	}
	network := "udp4"
	if net.ParseIP(n.Host).To4() == nil {
		network = "udp6"
	}
	sock, e := lc.ListenPacket(ctx, network, ":0")
	if e != nil {
		return false
	}
	defer sock.Close()
	t := &quic.Transport{Conn: sock}
	defer t.Close()
	q, e := dialWithBackup(ctx, addr, n.ControlBackup, 7*time.Second, func(d context.Context, a string) (*quic.Conn, error) {
		dst, err := net.ResolveUDPAddr(network, a)
		if err != nil {
			return nil, err
		}
		return t.Dial(d, dst, tc, &quic.Config{HandshakeIdleTimeout: 4 * time.Second, MaxIdleTimeout: 40 * time.Second, MaxIncomingStreams: -1, MaxIncomingUniStreams: -1})
	})
	if e != nil {
		return false
	}
	defer q.CloseWithError(0, "")
	cs := q.ConnectionState().TLS
	if cs.NegotiatedProtocol != rendezvousALPN || len(cs.PeerCertificates) == 0 || !bytes.Equal(cs.PeerCertificates[0].Raw, n.Cert) {
		return false
	}
	active, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(active, func() { q.CloseWithError(0, "") })
	defer func() { stop(); cancel() }()
	s, err := q.OpenStreamSync(active)
	if err != nil {
		return false
	}
	s.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if syncWrite(s, struct{ Peer string }{l.peer}) != nil {
		return false
	}
	done := make(chan struct{})
	go func() { defer close(done); l.directPackets(active, t) }()
	defer func() { cancel(); <-done; l.direct.Store(nil) }()
	for {
		var candidate string
		s.SetReadDeadline(time.Now().Add(30 * time.Second))
		if syncRead(s, &candidate) != nil {
			return true
		}
		if candidate == "" {
			l.direct.Store(nil)
			continue
		}
		ep, err := netip.ParseAddrPort(candidate)
		if err != nil || ep.Port() == 0 || ep.Addr().Zone() != "" || (!ep.Addr().IsGlobalUnicast() && !(ep.Addr().IsLoopback() && net.ParseIP(n.Host).IsLoopback())) {
			return false
		}
		if old := l.direct.Load(); old == nil || old.addr.AddrPort() != ep {
			l.direct.Store(&lanDirect{addr: net.UDPAddrFromAddrPort(ep), transport: t})
		}
	}
}

// A short challenge confirms reachability in both directions. The only data
// handed to WireGuard are opaque WireGuard messages from the observed peer.
func (l *lanLink) directPackets(ctx context.Context, t *quic.Transport) {
	for ctx.Err() == nil {
		d := l.direct.Load()
		interval := time.Second
		var previous int64
		var sent time.Time
		var probe [17]byte
		if d != nil {
			previous = d.last.Load()
			if d.ready() && d.misses.Load() == 0 {
				interval = 4 * time.Second
			}
			if _, err := rand.Read(probe[1:]); err != nil {
				return
			}
			probe[0] = 0x1a
			sent = time.Now()
			t.WriteTo(probe[:], d.addr)
		}
		wait, cancel := context.WithTimeout(ctx, interval)
		err := l.readDirect(wait, t, d, probe, previous, sent)
		cancel()
		if err == context.DeadlineExceeded && d != nil {
			d.missed(previous, l.relayed.Load())
		}
		if err != context.DeadlineExceeded {
			return
		}
	}
}
func (l *lanLink) readDirect(wait context.Context, t *quic.Transport, pending *lanDirect, probe [17]byte, previous int64, sent time.Time) error {
	var packet [1501]byte
	for {
		n, from, err := t.ReadNonQUICPacket(wait, packet[:])
		if err != nil {
			return err
		}
		d := l.direct.Load()
		src, ok := from.(*net.UDPAddr)
		if d == nil || !ok || src.AddrPort() != d.addr.AddrPort() {
			continue
		}
		if n == len(probe) {
			if packet[0] == 0x1a {
				packet[0] = 0x1b
				t.WriteTo(packet[:n], d.addr)
			} else if packet[0] == 0x1b && pending == d && bytes.Equal(packet[1:n], probe[1:]) {
				// A reply to a challenge sent before a fallback is stale.
				d.confirmed(previous, sent, time.Now())
				pending = nil
			}
			continue
		}
		if wirePacket(packet[:n]) {
			l.socket.WriteToUDP(packet[:n], l.local)
		}
	}
}
