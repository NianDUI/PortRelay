package core

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"portrelay/internal/lan"
	"portrelay/internal/testutil"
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
	server, q := testutil.DualListener(t, func(addr string) (*quicServer, error) { return startQUIC(ctx, addr, config{}, srv, mesh) })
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
	// The primary control path can disappear without delivering FIN or
	// RST to the hub. Keep its hub-side pipes alive until test cleanup.
	type segment struct{ client, upstream net.Conn }
	segments := make(chan segment, 2)
	takeSegment := func() segment {
		t.Helper()
		select {
		case seg := <-segments:
			return seg
		case <-time.After(2 * time.Second):
			t.Fatal("missing primary relay connection")
			return segment{}
		}
	}
	serve := func(listener net.Listener, primary bool) {
		for {
			c, e := listener.Accept()
			if e != nil {
				return
			}
			if primary {
				wire, hub := net.Pipe()
				go io.Copy(wire, c)
				go io.Copy(c, wire)
				cleanup := segment{c, wire}
				context.AfterFunc(ctx, func() { cleanup.client.Close(); cleanup.upstream.Close() })
				select {
				case segments <- cleanup:
				case <-ctx.Done():
					hub.Close()
					return
				}
				c = hub
			}
			go serveLeaseGraph(c, config{}, srv, nil, mesh)
		}
	}
	// Exercise denial and duplicate waiting sessions without the outage proxy.
	validation := tcpTestListener(t)
	go serve(validation, false)
	verifyNode := node
	verifyNode.Control = validation.Addr().(*net.TCPAddr).Port
	if _, err := exchange(ctx, verifyNode, ca, syncReq{Op: "lanLink", ID: aid}); err == nil {
		t.Fatal("self relay accepted")
	}
	if _, err := exchange(ctx, verifyNode, cb, syncReq{Op: "lanLink", ID: "unknown"}); err == nil {
		t.Fatal("unregistered target accepted")
	}
	pending, err := openSync(ctx, verifyNode, ca)
	must(err)
	defer pending.Close()
	must(syncWrite(pending, syncReq{Op: "lanLink", ID: bid}))
	pair := lanPair{aid, bid}
	var waiting *lanWait
	for end := time.Now().Add(2 * time.Second); waiting == nil; {
		h.Lock()
		waiting = h.lanWait[pair]
		h.Unlock()
		if waiting != nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("missing pending session")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A request lacking current service authorization must not evict
	// a pending session, even if its client certificate is still valid.
	h.Lock()
	rules := h.data.LANRules
	h.data.LANRules = nil
	h.Unlock()
	_, err = exchange(ctx, verifyNode, ca, syncReq{Op: "lanLink", ID: bid})
	h.Lock()
	intact := h.lanWait[pair] == waiting
	h.data.LANRules = rules
	h.Unlock()
	if err == nil || !intact {
		t.Fatal("denied request replaced pending session")
	}
	go serve(server, true)
	backup, backupUDP := testutil.TCPUDP(t)
	node.ControlBackup = backup.Addr().(*net.TCPAddr).Port
	backend, udpBackend := testutil.TCPUDP(t)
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
	front, udpFront := testutil.TCPUDP(t)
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
	select {
	case <-waiting.replaced:
	case <-time.After(3 * time.Second):
		t.Fatal("pending session not replaced")
	}
	must(pending.SetReadDeadline(time.Now().Add(2 * time.Second)))
	if _, err := pending.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("superseded stream did not close: %v", err)
	}
	c := start(b, y, x, lan.Public(ka), pb, front.Addr().(*net.TCPAddr).Port, false)
	waitFor := func(label string, limit time.Duration, pred func(*lanLink) bool) {
		t.Helper()
		start := time.Now()
		for end := start.Add(limit); ; {
			if pred(s.lan.links[y]) && pred(c.lan.links[x]) {
				t.Log(label, time.Since(start))
				return
			}
			if time.Now().After(end) {
				t.Fatal(label, s.lan.linkStatus(), c.lan.linkStatus())
			}
			time.Sleep(40 * time.Millisecond)
		}
	}
	wait := func(label string, pred func(*lanLink) bool) {
		t.Helper()
		waitFor(label, 10*time.Second, pred)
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
	// Drop both direct sockets, discovery and both client-to-hub
	// connections. Preserve the stale half-open streams at the hub.
	h.Lock()
	stale := h.lanWait[pair]
	h.Unlock()
	if stale == nil {
		t.Fatal("no original pair")
	}
	must(server.Close())
	must(q.Close())
	for _, link := range []*lanLink{s.lan.links[y], c.lan.links[x]} {
		if d := link.direct.Load(); d != nil {
			d.transport.Close()
		}
		seg := takeSegment()
		defer seg.upstream.Close()
		// Make the outage bidirectional: even the first closing alert must
		// not be consumed by an io.Copy still waiting for hub data.
		must(seg.upstream.SetReadDeadline(time.Now()))
		must(seg.client.Close())
	}
	wait("both paths disconnected", func(l *lanLink) bool { return !l.relayed.Load() && l.direct.Load() == nil })
	h.Lock()
	stranded := h.lanWait[pair] == stale
	h.Unlock()
	if !stranded {
		t.Fatal("hub unexpectedly received connection shutdown")
	}
	go serve(backup, false)
	wait("reconnect via backup with stale sessions", func(l *lanLink) bool { return l.relayed.Load() })
	select {
	case <-stale.done:
	case <-time.After(3 * time.Second):
		t.Fatal("old relay handler did not exit")
	}
	h.Lock()
	fresh := h.lanWait[pair]
	paired := fresh != nil && fresh != stale && h.lanWait[lanPair{bid, aid}] == fresh
	h.Unlock()
	if !paired {
		t.Fatal("old handler removed the replacement")
	}
	beforeA, beforeB := s.lan.links[y].relayBytes.Load(), c.lan.links[x].relayBytes.Load()
	echo("repaired-relay")
	if s.lan.links[y].relayBytes.Load() <= beforeA || c.lan.links[x].relayBytes.Load() <= beforeB {
		t.Fatal("missing bidirectional relay traffic")
	}
	must(backupUDP.Close())
	recovered, err := startQUIC(ctx, backup.Addr().String(), config{}, srv, mesh)
	must(err)
	defer recovered.Close()
	// Discovery retries after 5s. The primary can consume another 3.5s
	// before the backup, then the hub checks for peer changes every 2s and
	// each endpoint probes every second. Allow one missed retry if the
	// backup was still down while we checked the repaired relay.
	waitFor("discovery on backup", 30*time.Second, func(l *lanLink) bool { d := l.direct.Load(); return d != nil && d.ready() })
	checkDirect("direct-after-total-loss")
	// A network notification must interrupt the old transports, even
	// before TCP keepalive or QUIC idle timeouts have elapsed.
	oldDirect := clientLink.direct.Load()
	originalSocket := clientLink.socket
	c.lan.networkChanged()
	select {
	case <-fresh.done:
	case <-time.After(5 * time.Second):
		t.Fatal("network change retained stale relay")
	}
	waitFor("network change", 20*time.Second, func(l *lanLink) bool {
		d := l.direct.Load()
		return l.relayed.Load() && d != nil && d != oldDirect && d.ready()
	})
	if clientLink.socket != originalSocket {
		t.Fatal("loopback listener replaced")
	}
	checkDirect("after-network-change")
	// Exercise the same background sync loop as an Android service.
	// Neither device shares status or manually extends its policy TTL.
	if os.Getenv("PORTRELAY_LAN_SOAK") == "1" {
		startSoak := time.Now()
		soakCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{}, 2)
		startAgent := func(m *manager, cert tls.Certificate, owner bool) {
			agent := newSyncAgent(m)
			agent.cert = cert
			agent.view.Owner = owner
			agent.background = true
			go func() {
				agent.run(soakCtx)
				done <- struct{}{}
			}()
		}
		startAgent(s, ca, true)
		startAgent(c, cb, false)
		finish := sync.OnceFunc(func() {
			stop()
			<-done
			<-done
		})
		defer finish()
		for i := 0; i < 150; i++ {
			if i == 30 || i == 90 {
				left, right := clientLink.direct.Load(), s.lan.links[y].direct.Load()
				c.lan.networkChanged()
				s.lan.networkChanged()
				waitFor("both endpoints reconnect", 25*time.Second, func(l *lanLink) bool {
					d := l.direct.Load()
					return d != nil && d != left && d != right && d.ready() && l.relayed.Load()
				})
			}
			echo(fmt.Sprintf("alive-%d", i))
			if i%15 == 0 {
				t.Log(i, time.Since(startSoak))
			}
			time.Sleep(time.Until(startSoak.Add(time.Duration(i+1) * 2 * time.Second)))
		}
		finish()
		for _, device := range []*manager{s, c} {
			device.Lock()
			until := device.lan.until
			device.Unlock()
			if !until.After(startSoak.Add(2 * policyTTL)) {
				t.Fatal("background did not renew LAN policy")
			}
		}
		t.Log("150 pairs on original sockets", time.Since(startSoak))
	}
	// Now stop both transports and discovery.
	for _, link := range []*lanLink{s.lan.links[y], c.lan.links[x]} {
		if d := link.direct.Load(); d != nil {
			d.transport.Close()
		}
	}
	recovered.Close()
	wait("fallback", func(l *lanLink) bool { return l.direct.Load() == nil && l.relayed.Load() })
	echo("same-connection")
	for _, link := range []*lanLink{s.lan.links[y], c.lan.links[x]} {
		if link.relayBytes.Load() == 0 {
			t.Fatal("no payload sent via relay")
		}
	}
	_, err = exchange(ctx, node, ca, syncReq{Op: "lanDeny", Rule: rule})
	must(err)
	if !c.lan.links[x].relayed.Load() {
		t.Fatal("relay for UDP should still be available")
	}
	_, err = exchange(ctx, node, ca, syncReq{Op: "lanDeny", Rule: udpRule, Base: 1})
	must(err)
	wait("relay not closed", func(l *lanLink) bool { return !l.relayed.Load() })
}

func TestDirectFallbackWindow(t *testing.T) {
	var d lanDirect
	now := time.Now()
	d.confirmed(0, now.Add(-25*time.Millisecond), now)
	last := now.UnixNano()
	if d.rttMicros.Load() != 25000 || !d.ready() {
		t.Fatal("missing RTT")
	}
	d.missed(last, true)
	if !d.ready() {
		t.Fatal("single loss forced relay")
	}
	d.missed(last, false)
	if !d.ready() {
		t.Fatal("early fallback without a relay")
	}
	d.missed(last, true)
	if d.ready() {
		t.Fatal("missed fallback")
	}
	d.confirmed(last, now, now.Add(time.Millisecond))
	if d.ready() {
		t.Fatal("stale probe restored direct")
	}
	d.confirmed(0, now, now.Add(time.Millisecond))
	if !d.ready() || d.misses.Load() != 0 {
		t.Fatal("fresh probe failed to restore direct")
	}
}
