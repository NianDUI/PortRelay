package core

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"portrelay/internal/lan"
	"testing"
	"time"
)

func TestLANAssistedTransport(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	a, b := testKeys(t), testKeys(t)
	srv, e := identity(a, "server")
	must(e)
	mesh, e := loadMesh(a, srv)
	must(e)
	h := mesh.hub
	left, e := identity(a, "client")
	must(e)
	right, e := identity(b, "client")
	must(e)
	ca, cb := left.Certificates[0], right.Certificates[0]
	aid, bid := fingerprint(ca.Certificate[0]), fingerprint(cb.Certificate[0])
	ka, e := lan.Key(filepath.Join(a, "lan.key"))
	must(e)
	kb, e := lan.Key(filepath.Join(b, "lan.key"))
	must(e)
	const x, y = "10.91.1.1", "10.91.1.2"
	server, q := dualTestListener(t, func(addr string) (*quicServer, error) { return startQUIC(ctx, addr, config{}, srv, mesh) })
	defer q.Close()
	node := syncNode{Host: "127.0.0.1", Control: server.Addr().(*net.TCPAddr).Port, Cert: h.self}
	rule := lanRule{From: bid, To: aid, Port: 8000}
	h.Lock()
	h.data = registry{Sequence: 1, Nodes: []syncNode{node}, Devices: map[string]device{bid: {ID: bid, Cert: cb.Certificate[0]}}, Addresses: map[string]string{aid: x, bid: y}, LANKeys: map[string]string{aid: lan.Public(ka), bid: lan.Public(kb)}, LANRules: []lanRule{rule}}
	udpRule := rule
	udpRule.UDP = true
	h.data.LANRules = append(h.data.LANRules, udpRule)
	pa, pb := h.policyFor(aid, false), h.policyFor(bid, false)
	h.Unlock()
	go func() {
		for {
			c, e := server.Accept()
			if e != nil {
				return
			}
			go serveLeaseGraph(c, config{}, srv, nil, mesh)
		}
	}()
	if _, err := exchange(ctx, node, ca, syncReq{Op: "lanLink", ID: aid}); err == nil {
		t.Fatal("self relay accepted")
	}
	if _, err := exchange(ctx, node, cb, syncReq{Op: "lanLink", ID: "unknown"}); err == nil {
		t.Fatal("unregistered target accepted")
	}
	backend, udpBackend := dualTestListener(t, func(addr string) (net.PacketConn, error) { return net.ListenPacket("udp4", addr) })
	defer udpBackend.Close()
	go func() {
		var b [1500]byte
		for {
			n, peer, err := udpBackend.ReadFrom(b[:])
			if err != nil {
				return
			}
			udpBackend.WriteTo(b[:n], peer)
		}
	}()
	go func() {
		c, e := backend.Accept()
		if e == nil {
			defer c.Close()
			io.Copy(c, c)
		}
	}()
	front, udpFront := dualTestListener(t, func(addr string) (net.PacketConn, error) { return net.ListenPacket("udp4", addr) })
	udpFront.Close()
	local := front.Addr().String()
	front.Close()
	start := func(dir, ip, peer, key string, policy *lanPolicy, port int, share bool) *manager {
		must(save(filepath.Join(dir, "sync-local.json"), localSync{Nodes: []syncNode{node}}))
		m := &manager{ctx: ctx, path: filepath.Join(dir, "client.json")}
		u, e := net.ListenPacket("udp4", "127.0.0.1:0")
		must(e)
		m.lan.cfg = lan.Config{IP: ip, Managed: true, Assist: true, Enabled: true, Listen: uint16(u.LocalAddr().(*net.UDPAddr).Port), Peers: []lan.Peer{{IP: peer, PublicKey: key}}, Ports: []lan.Port{{Peer: peer, Local: uint16(port), Remote: 8000, Share: share}}}
		u.Close()
		udpPort := m.lan.cfg.Ports[0]
		udpPort.UDP = true
		m.lan.cfg.Ports = append(m.lan.cfg.Ports, udpPort)
		m.setLANPolicy(policy)
		if m.lan.active == nil {
			t.Fatal(m.lan.lastError)
		}
		t.Cleanup(func() { m.setLANPolicy(nil) })
		return m
	}
	s := start(a, x, y, lan.Public(kb), pa, backend.Addr().(*net.TCPAddr).Port, true)
	c := start(b, y, x, lan.Public(ka), pb, front.Addr().(*net.TCPAddr).Port, false)
	wait := func(label string, pred func(*lanLink) bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); ; {
			if pred(s.lan.links[y]) && pred(c.lan.links[x]) {
				return
			}
			if time.Now().After(end) {
				t.Fatal(label, s.lan.linkStatus(), c.lan.linkStatus())
			}
			time.Sleep(40 * time.Millisecond)
		}
	}
	wait("relay", func(l *lanLink) bool { return l.relayed.Load() })
	wait("direct", func(l *lanLink) bool { d := l.direct.Load(); return d != nil && d.ready() })
	conn, e := net.DialTimeout("tcp", local, time.Second)
	must(e)
	defer conn.Close()
	udp, e := net.Dial("udp4", local)
	must(e)
	defer udp.Close()
	echo := func(label string) {
		t.Helper()
		conn.SetDeadline(time.Now().Add(8 * time.Second))
		_, err := fmt.Fprint(conn, label)
		must(err)
		got := make([]byte, len(label))
		_, err = io.ReadFull(conn, got)
		must(err)
		if string(got) != label {
			t.Fatal("bad echo")
		}
		udp.SetDeadline(time.Now().Add(3 * time.Second))
		_, err = udp.Write([]byte(label))
		must(err)
		n, err := udp.Read(got)
		must(err)
		if string(got[:n]) != label {
			t.Fatal("UDP echo mismatch")
		}
	}
	// WireGuard handshake packets can precede direct reachability. Compare
	// counter deltas over the echo itself, not the lifetime of the link.
	checkDirect := func(label string) {
		t.Helper()
		a, b := s.lan.links[y], c.lan.links[x]
		tx, rx := a.directBytes.Load(), b.directBytes.Load()
		ra, rb := a.relayBytes.Load(), b.relayBytes.Load()
		echo(label)
		if a.directBytes.Load() <= tx || b.directBytes.Load() <= rx || a.relayBytes.Load() != ra || b.relayBytes.Load() != rb {
			t.Fatal(label, "expected bidirectional direct traffic only")
		}
	}
	checkDirect("direct")
	// A short outage can recover on the same UDP endpoint. No application
	// traffic between outages should be required to re-arm fallback.
	for attempt := 1; attempt <= 2; attempt++ {
		left, right := c.lan.links[x], s.lan.links[y]
		before := right.relayBytes.Load()
		left.direct.Load().last.Store(0)
		echo(fmt.Sprintf("transient-loss-%d", attempt))
		if right.relayBytes.Load() <= before {
			t.Fatalf("outage %d: reply did not use relay", attempt)
		}
		wait("same-endpoint recovery", func(l *lanLink) bool { d := l.direct.Load(); return d != nil && d.ready() })
	}
	// Only one endpoint loses its UDP socket. The other one still has a
	// recent direct probe and must return traffic via the relay immediately.
	clientLink := c.lan.links[x]
	oldTx, oldRx := clientLink.relayBytes.Load(), s.lan.links[y].relayBytes.Load()
	old := clientLink.direct.Load()
	must(old.transport.Close())
	until := time.Now().Add(time.Second)
	for clientLink.direct.Load() == old && time.Now().Before(until) {
		time.Sleep(10 * time.Millisecond)
	}
	if clientLink.direct.Load() == old || !clientLink.relayed.Load() {
		t.Fatal("client did not fall back")
	}
	echo("one-sided-loss")
	if clientLink.relayBytes.Load() <= oldTx || s.lan.links[y].relayBytes.Load() <= oldRx {
		t.Fatal("one-sided loss: reply did not cross relay")
	}
	wait("rediscovery", func(l *lanLink) bool { d := l.direct.Load(); return d != nil && d.ready() })
	if clientLink.direct.Load() == old {
		t.Fatal("reused closed transport")
	}
	checkDirect("direct-again")
	// Now stop both transports and discovery.
	for _, link := range []*lanLink{s.lan.links[y], c.lan.links[x]} {
		if d := link.direct.Load(); d != nil {
			d.transport.Close()
		}
	}
	q.Close()
	wait("fallback", func(l *lanLink) bool { return l.direct.Load() == nil && l.relayed.Load() })
	echo("same-connection")
	for _, link := range []*lanLink{s.lan.links[y], c.lan.links[x]} {
		if link.relayBytes.Load() == 0 {
			t.Fatal("no payload sent via relay")
		}
	}
	_, err := exchange(ctx, node, ca, syncReq{Op: "lanDeny", Rule: rule})
	must(err)
	if !c.lan.links[x].relayed.Load() {
		t.Fatal("relay for UDP should still be available")
	}
	_, err = exchange(ctx, node, ca, syncReq{Op: "lanDeny", Rule: udpRule, Base: 1})
	must(err)
	wait("relay not closed", func(l *lanLink) bool { return !l.relayed.Load() })
}
