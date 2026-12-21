package core

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

const (
	udpSessionLimit = 256
	udpQueueLimit   = 8 << 20
)

type udpSession struct {
	generation uint64
	ctx        context.Context
	flow       *flow
	peer       netip.AddrPort
	queue      chan []byte
	queued     *atomic.Int64
}

func (m *manager) acceptUDP(socket *net.UDPConn, listen string) {
	sessions := make(map[netip.AddrPort]*udpSession)
	var queued atomic.Int64
	defer func() {
		m.Lock()
		defer m.Unlock()
		for _, s := range sessions {
			s.flow.cancel()
		}
	}()
	buf := make([]byte, maxPacket+1)
	for {
		n, peer, err := socket.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		if n > maxPacket {
			continue
		}
		m.Lock()
		entry := m.entries[listen]
		if entry.packets != socket {
			m.Unlock()
			return
		}
		s := sessions[peer]
		if s != nil && s.generation != m.udpGeneration {
			s.flow.cancel()
		}
		if s == nil || s.ctx.Err() != nil {
			if s == nil && (len(sessions) >= udpSessionLimit || queued.Load()+int64(n) > udpQueueLimit) {
				m.Unlock()
				continue
			}
			ctx, finish := m.trackSource(m.sessions, peer.String(), "udp", entry.state)
			s = &udpSession{generation: m.udpGeneration, ctx: ctx, flow: currentFlow(ctx), peer: peer, queue: make(chan []byte, 16), queued: &queued}
			sessions[peer] = s
			base := m.base
			business.Add(1)
			go func() {
				defer business.Done()
				defer finish()
				s.run(socket, base)
				m.Lock()
				if sessions[peer] == s {
					delete(sessions, peer)
				}
				for len(s.queue) > 0 {
					s.flow.drops.Add(1)
					queued.Add(-int64(len(<-s.queue)))
				}
				m.Unlock()
			}()
		}
		if len(s.queue) == cap(s.queue) || queued.Load()+int64(n) > udpQueueLimit {
			s.flow.drops.Add(1)
		} else {
			queued.Add(int64(n))
			s.queue <- append([]byte(nil), buf[:n]...)
		}
		m.Unlock()
	}
}

type udpPath struct {
	net.Conn
	label, transport string
	node             *pool
}

func (s *udpSession) run(socket *net.UDPConn, base *client) {
	f := s.flow
	r := f.route
	idle := 60 * time.Second
	if r.UDPIdle != "" {
		idle, _ = time.ParseDuration(r.UDPIdle)
	}
	limit := base.directTimeout
	if r.DirectTimeout != "" {
		limit, _ = time.ParseDuration(r.DirectTimeout)
	}
	var pending []byte
	if r.Policy.Direct != "relay" {
		for i, target := range []string{r.Direct, r.Alternate} {
			if target == "" || s.ctx.Err() != nil {
				continue
			}
			d := base.dialer
			label := "直连"
			if i == 1 {
				label = "备用直连"
				d = net.Dialer{}
				configureDialer(&d, "auto")
			}
			d.Timeout = limit
			start := time.Now()
			conn, err := d.DialContext(s.ctx, "udp", target)
			trace(s.ctx, "UDP "+target, start, err)
			if err != nil {
				continue
			}
			// A connected UDP socket is not evidence of a reply. When an alternate
			// exists, only move subsequent packets, never replay the first request.
			wait := time.Duration(0)
			if (i == 0 && r.Alternate != "") || (r.Policy.Direct != "only" && r.hasUDPRelay()) {
				wait = limit
			}
			var retry bool
			pending, retry = s.exchange(socket, udpPath{conn, label, "UDP", nil}, idle, wait, pending)
			if !retry {
				return
			}
		}
	}
	if r.Policy.Direct == "only" || s.ctx.Err() != nil {
		return
	}
	_, n := r.stats.snapshot(time.Now().Unix())
	n = r.prediction(r.stats.recentPressure(time.Now().Unix(), n))
	ordered, spill := r.choose(n)
	eligible := ordered[:0]
	for _, p := range ordered {
		if p.Type != "tcp" {
			eligible = append(eligible, p)
		}
	}
	r.distribute(eligible, r.Policy.large(n) || spill)
	f.setDecision(r.Policy.large(n) || spill, spill)
	if r.UDPBalance && len(eligible) > 1 && r.Policy.preferredHost(n) == "auto" {
		r.balanceUDP(eligible)
	}
	r.rankUDP(eligible, n, spill)
	for idx, p := range eligible {
		var exits []candidate
		if r.Policy.Mesh == "adaptive" && p.Control != 0 && len(p.pin) > 0 {
			exits = r.meshQuery(p.Host, r.Policy.large(n) || spill).Exits
		}
		options := r.udpOptions(p.Host, exits)
		for hop, exit := range options {
			var q *meshRequest
			via := ""
			if exit.Host != "" {
				q = &meshRequest{Route: r.key(), entryPin: p.pin, Exits: []candidate{exit}}
				via = " → " + exit.Host
			}
			if s.ctx.Err() != nil {
				return
			}
			start := time.Now()
			var conn net.Conn
			var err error
			transport := "TCP/TLS"
			preferUDP := r.ingressTier(p, start.Unix()) < 2
			if preferUDP && r.Datagram && q == nil && p.nativeReady() {
				conn, err = p.native(s.ctx, r.key())
				trace(s.ctx, "QUIC DATAGRAM "+p.endpoint(), start, err)
				if s.ctx.Err() == nil {
					p.meter.observeTransport("DATAGRAM", start, err == nil)
				}
				if err == nil {
					transport = "QUIC DATAGRAM"
				}
			}
			if preferUDP && conn == nil && r.Transport == "auto" && p.preferQUIC() {
				conn, err = p.openTunnel(s.ctx, r.key(), true, true, q)
				if err == nil {
					transport = "QUIC"
				}
			}
			if conn == nil && s.ctx.Err() == nil {
				conn, err = p.openTunnel(s.ctx, r.key(), true, false, q)
			}
			r.stats.record("UDP 中转 "+p.Host, start, err)
			if s.ctx.Err() != nil {
				if conn != nil {
					conn.Close()
				}
				return
			}
			if err == nil || q == nil {
				r.stats.health(p.Host, err == nil)
			}
			if err != nil {
				r.recordUDP(p.Host, exit.Host, false)
				continue
			}
			path := udpPath{packetChannel(conn), "中转 " + conn.RemoteAddr().String() + via, transport, p}
			wait := time.Duration(0)
			if r.Policy.Mesh == "adaptive" && (hop+1 < len(options) || idx+1 < len(eligible)) {
				wait = limit
			}
			var retry bool
			pending, retry = s.exchange(socket, path, idle, wait, pending)
			if retry {
				r.recordUDP(p.Host, exit.Host, false)
			}
			if !retry {
				return
			}
		}

	}
	r.stats.status("无可用 UDP 线路")
}

func (r *routeState) hasUDPRelay() bool {
	for _, p := range r.pools {
		if p.Type != "tcp" {
			return true
		}
	}
	return false
}

// A non-nil pending packet was dequeued but never sent. Empty datagrams
// must remain distinguishable from this being the first association.
func (s *udpSession) exchange(socket *net.UDPConn, path udpPath, idle, wait time.Duration, pending []byte) ([]byte, bool) {
	f := s.flow
	r := f.route
	var meter *capacity
	if path.node != nil {
		meter = path.node.meter
	}
	defer r.stats.begin(path.label)()
	f.mu.Lock()
	f.label.Store(path.label)
	f.node = path.node
	f.transport = path.transport
	f.peer = path.RemoteAddr().String()
	if path.label == "备用直连" {
		f.target = r.Alternate
	} else {
		f.target = r.Direct
		if f.target == "" {
			f.target = r.Alternate
		}
	}
	if f.connected == 0 {
		f.connected = time.Now().UnixMilli()
	}
	f.class.last = time.Now()
	f.mu.Unlock()
	stop := context.AfterFunc(s.ctx, func() { path.Close() })
	defer stop()
	path.SetReadDeadline(time.Now().Add(idle))
	began := time.Now()
	var responded atomic.Bool
	done := make(chan error, 1)
	reader := make(chan struct{})
	go func() {
		defer close(reader)
		b := make([]byte, maxPacket+1)
		for {
			n, err := path.Read(b)
			if err != nil {
				done <- err
				return
			}
			if n > maxPacket {
				f.drops.Add(1)
				continue
			}
			if s.ctx.Err() != nil {
				return
			}
			if !responded.Swap(true) {
				meter.observeTransport("UDP", began, true)
				if path.node != nil {
					_, via, _ := strings.Cut(path.label, " → ")
					r.recordUDP(path.node.Host, via, true)
				}
			}
			path.SetReadDeadline(time.Now().Add(idle))
			if _, err = socket.WriteToUDPAddrPort(b[:n], s.peer); err != nil {
				done <- err
				return
			}
			f.download.Add(int64(n))
			f.received.Add(1)
			sec := time.Now().Unix()
			meter.add(sec, n, false)
			r.stats.add(sec, n, false)
		}
	}()
	defer func() { path.Close(); <-reader }()
	var first time.Time
	for {
		if pending == nil {
			select {
			case <-s.ctx.Done():
				return nil, false
			case err := <-done:
				if s.ctx.Err() == nil {
					if e, ok := err.(net.Error); ok && e.Timeout() {
						return nil, false
					}
					if path.transport == "QUIC" {
						path.node.deferQUIC()
					}
					trace(s.ctx, path.transport+" "+path.RemoteAddr().String(), time.Now(), err)
				}
				return nil, wait > 0 && !responded.Load()
			case pending = <-s.queue:
				s.queued.Add(-int64(len(pending)))
				if pending == nil {
					pending = []byte{}
				}
			}
		}
		if s.ctx.Err() != nil {
			return nil, false
		}
		if first.IsZero() {
			first = time.Now()
		} else if wait > 0 && !responded.Load() && time.Since(first) >= wait {
			meter.observeTransport("UDP", began, false)
			trace(s.ctx, "UDP "+path.RemoteAddr().String(), first, fmt.Errorf("未收到回包，后续报文换路"))
			return pending, true
		}
		path.SetReadDeadline(time.Now().Add(idle))
		path.SetWriteDeadline(time.Now().Add(min(idle, 10*time.Second)))
		n, err := path.Write(pending)
		if err != nil {
			f.drops.Add(1)
			if path.transport == "QUIC" && s.ctx.Err() == nil {
				path.node.deferQUIC()
			}
			trace(s.ctx, path.transport+" "+path.RemoteAddr().String(), time.Now(), err)
			return nil, false
		}
		f.upload.Add(int64(n))
		f.sent.Add(1)
		sec := time.Now().Unix()
		meter.add(sec, n, true)
		r.stats.add(sec, n, true)
		pending = nil
	}
}

// Keep observations scoped to the mapping and network. A failed exit is
// independent of an otherwise healthy entry. Retry the short path after 30s.
func (r *routeState) recordUDP(entry, via string, ok bool) {
	r.udpHistory.Store([2]string{entry, via}, transportSample{At: time.Now().Unix(), OK: ok})
}
func (r *routeState) udpOptions(entry string, exits []candidate) []candidate {
	options := append([]candidate{{}}, exits...)
	now := time.Now().Unix()
	weights := map[string]int{}
	for _, e := range options {
		v, ok := r.udpHistory.Load([2]string{entry, e.Host})
		if !ok {
			continue
		}
		s := v.(transportSample)
		if !s.OK && now-s.At < 30 {
			weights[e.Host] = 2
		} else if s.OK && now-s.At < 300 && e.Host != "" {
			weights[e.Host] = -1
		}
	}
	if weights[""] == 0 {
		weights[""] = -2
	}
	l := r.links.Load()
	if l.fresh(now) && r.Policy.Mode != "off" {
		target := targetHost(r.Direct)
		for _, option := range options {
			via := option.Host
			last := via
			if last == "" {
				last = entry
			}
			if weights[via] == 2 {
				weights[via] = 12
				continue
			}
			weights[via] += 3 * l.tier(last, target, now)
		}
	}
	sort.SliceStable(options, func(i, j int) bool { return weights[options[i].Host] < weights[options[j].Host] })
	return options
}
func (p *pool) nativeReady() bool {
	if p.meter == nil {
		return true
	}
	p.meter.Lock()
	defer p.meter.Unlock()
	v := p.meter.transports["DATAGRAM"]
	return v.OK || time.Now().Unix()-v.At >= 30
}
