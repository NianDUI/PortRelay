package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"portrelay/internal/testutil"
)

func tcpTestListener(t *testing.T) net.Listener {
	t.Helper()
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func dualEcho(t *testing.T) string {
	l, u := testutil.TCPUDP(t)
	go func() {
		for {
			c, e := l.Accept()
			if e != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	go func() {
		b := make([]byte, 65536)
		for {
			n, a, e := u.ReadFrom(b)
			if e != nil {
				return
			}
			u.WriteTo(b[:n], a)
		}
	}()
	return l.Addr().String()
}

func testKeys(t *testing.T) string {
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys")
	if e := os.Mkdir(keys, 0700); e != nil {
		t.Fatal(e)
	}
	for _, role := range []string{"client", "server"} {
		if e := createIdentity(keys, role); e != nil {
			t.Fatal(e)
		}
	}
	return dir
}

func testRelay(t *testing.T, dir, target string, quicEnabled bool) relay {
	return testRelayWithPacking(t, dir, target, quicEnabled, false)
}
func testRelayWithPacking(t *testing.T, dir, target string, quicEnabled, packed bool) relay {
	cfg, err := identity(dir, "server")
	if err != nil {
		t.Fatal(err)
	}
	if packed {
		cfg.NextProtos = append(cfg.NextProtos, packedTLS)
	}
	cfg.NextProtos = append(cfg.NextProtos, udpALPN)
	c := config{Routes: []route{{Name: "echo", Target: target, Protocol: "both"}, {Name: "tcp", Target: target}, {Name: "udp", Target: target, Protocol: "udp"}}}
	var l net.Listener
	if quicEnabled {
		var q *quicServer
		l, q = testutil.DualListener(t, func(addr string) (*quicServer, error) { return startQUIC(t.Context(), addr, c, cfg, nil) })
		t.Cleanup(func() { q.Close() })
	} else {
		l = tcpTestListener(t)
	}
	port := l.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			conn, e := l.Accept()
			if e != nil {
				return
			}
			go serveStatic(conn, c, cfg, map[string]string{"echo": target, "tcp": target})
		}
	}()
	return relay{Host: "127.0.0.1", Ports: []int{port, port}}
}

func testManager(t *testing.T, dir string, r route, nodes ...relay) (*manager, string) {
	l := tcpTestListener(t)
	r.Listen = l.Addr().String()
	l.Close()
	m := &manager{ctx: t.Context(), started: time.Now(), path: filepath.Join(dir, "client.json")}
	cfg := config{Mode: "client", Policy: policy{Direct: "relay", Threshold: 8}, DirectTimeout: "100ms", RetryAfter: "3s", RelayTimeout: "500ms", Rotate: "5m", Interface: "system", Relays: nodes, Routes: []route{r}}
	if r.Direct != "" {
		cfg.Policy.Direct = "prefer"
	}
	if e := m.apply(cfg, false); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		m.Lock()
		defer m.Unlock()
		m.cancel()
		m.disconnect()
		for _, v := range m.entries {
			if v.listener != nil {
				v.listener.Close()
			}
			if v.packets != nil {
				v.packets.Close()
			}
		}
	})
	return m, r.Listen
}

func testConn(t *testing.T, proto, addr string) net.Conn {
	t.Helper()
	c, e := net.DialTimeout(proto, addr, time.Second)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(6 * time.Second))
	return c
}
func assertPacket(t *testing.T, c net.Conn, b []byte) {
	t.Helper()
	if n, err := c.Write(b); err != nil || n != len(b) {
		t.Fatalf("send %d/%d: %v", n, len(b), err)
	}
	assertReply(t, c, b)
}
func assertReply(t *testing.T, c net.Conn, b []byte) {
	t.Helper()
	got := make([]byte, 65536)
	n, e := c.Read(got)
	if e != nil || !bytes.Equal(got[:n], b) {
		t.Fatalf("response %d/%d: %v", n, len(b), e)
	}
}

func TestDualMapping(t *testing.T) {
	for _, kind := range []string{"direct", "tls", "quic", "fallback"} {
		t.Run(kind, func(t *testing.T) {
			dir := testKeys(t)
			target := dualEcho(t)
			r := route{Name: "front", ServerRoute: "echo", Protocol: "both", Transport: "auto", UDPIdle: "3s"}
			var nodes []relay
			if kind == "direct" {
				r.Direct = target
			} else {
				nodes = []relay{testRelay(t, dir, target, kind == "quic")}
				if kind == "tls" {
					r.Transport = "tls"
				}
			}
			m, addr := testManager(t, dir, r, nodes...)
			a, b := testConn(t, "udp", addr), testConn(t, "udp", addr)
			tcp := testConn(t, "tcp", addr)
			if _, e := tcp.Write([]byte("hello")); e != nil {
				t.Fatal(e)
			}
			a.Write([]byte("first"))
			b.Write([]byte("second"))
			assertReply(t, b, []byte("second"))
			assertReply(t, a, []byte("first"))
			assertReply(t, tcp, []byte("hello"))
			for _, n := range []int{0, 1, 1232, 8192, 12} {
				assertPacket(t, a, bytes.Repeat([]byte{byte(n)}, n))
			}
			m.Lock()
			defer m.Unlock()
			count := map[string]int{}
			failures := 0
			for _, f := range m.flows {
				v := f.view(false, false)
				count[v.Protocol]++
				expected := "TCP/TLS"
				if kind == "quic" {
					expected = "QUIC"
				}
				if kind == "direct" {
					expected = map[string]string{"tcp": "TCP", "udp": "UDP"}[v.Protocol]
				}
				if v.Transport != expected || v.Connected == 0 || v.Status != "active" {
					t.Fatalf("unexpected flow %+v", v)
				}
				for _, a := range v.Attempts {
					if a.Error != "" {
						failures++
					}
				}
			}
			if count["udp"] != 2 || count["tcp"] != 1 || kind == "fallback" && failures == 0 {
				t.Fatalf("flows %v failures %d", count, failures)
			}
		})
	}
}

func TestUDPSessionLifecycle(t *testing.T) {
	m, addr := testManager(t, t.TempDir(), route{Name: "test", Protocol: "udp", UDPIdle: "1s", Direct: dualEcho(t)})
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		c.Close()
		t.Fatal("unexpected TCP listener")
	}
	a := testConn(t, "udp", addr)
	assertPacket(t, a, []byte("idle"))
	wait := func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			m.Lock()
			n := len(m.flows)
			m.Unlock()
			if n == 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("UDP session leaked")
	}
	wait()
	m.Lock()
	v := m.history[0]
	m.Unlock()
	if v.Sent != 1 || v.Received != 1 || v.Upload != 4 || v.Download != 4 || v.Status != "closed" {
		t.Fatalf("%+v", v)
	}
	assertPacket(t, a, []byte("reset"))
	if e := m.reset(); e != nil {
		t.Fatal(e)
	}
	wait()
	assertPacket(t, a, []byte("again"))
}

func TestUDPTunnelAuthorization(t *testing.T) {
	dir := testKeys(t)
	node := testRelay(t, dir, dualEcho(t), true)
	for _, useQUIC := range []bool{true, false} {
		for _, trusted := range []bool{false, true} {
			cfg, e := identity(dir, "client")
			if e != nil {
				t.Fatal(e)
			}
			key := "tcp"
			if !trusted {
				cfg.Certificates = nil
				key = "echo"
			}
			p := pool{relay: node, client: &client{cfg: cfg, endpoints: []string{net.JoinHostPort(node.Host, strconv.Itoa(node.Ports[0]))}}}
			if conn, e := p.tunnel(t.Context(), key, true, useQUIC); e == nil {
				conn.Close()
				t.Fatal("unauthorized UDP tunnel")
			}
			if useQUIC {
				if conn, e := p.tunnel(t.Context(), "udp", false, true); e == nil {
					conn.Close()
					t.Fatal("TCP through UDP-only route")
				}
			}
		}
	}
}

func TestUDPConfig(t *testing.T) {
	for _, v := range []string{"", "udp", "tcp", "both", "invalid"} {
		r := route{Name: "test", Direct: "192.0.2.1:1234", Listen: "127.0.0.1:4321", Protocol: v, Transport: "auto", UDPIdle: "30s"}
		data, _ := json.Marshal(config{Mode: "client", Routes: []route{r}})
		c, e := parseConfig(data)
		if v == "invalid" {
			if e == nil {
				t.Fatal("accepted invalid protocol")
			}
			continue
		}
		if e != nil {
			t.Fatal(e)
		}
		if c.Routes[0].Protocol != v {
			t.Fatal("protocol lost")
		}
	}
}

func TestDualBindRollback(t *testing.T) {
	l := tcpTestListener(t)
	addr := l.Addr().String()
	l.Close()
	blocker, e := net.ListenPacket("udp", addr)
	if e != nil {
		t.Fatal(e)
	}
	defer blocker.Close()
	m := manager{ctx: context.Background(), path: filepath.Join(t.TempDir(), "client.json")}
	c := config{Mode: "client", Routes: []route{{Listen: addr, Direct: "192.0.2.1:123", Protocol: "both"}}}
	if e = m.apply(c, false); e == nil {
		t.Fatal("should fail atomically")
	}
	tcp, e := net.Listen("tcp", addr)
	if e != nil {
		t.Fatal(e)
	}
	tcp.Close()
}

func TestPacketFrames(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	src, dst := packetStream{a}, packetStream{b}
	payload := bytes.Repeat([]byte("x"), maxPacket)
	sent := make(chan error, 1)
	go func() { _, err := src.Write(payload); sent <- err }()
	buf := make([]byte, maxPacket)
	if n, err := dst.Read(buf); err != nil || n != len(payload) || !bytes.Equal(buf, payload) {
		t.Fatal(n, err)
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if _, err := src.Write(make([]byte, maxPacket+1)); err == nil {
		t.Fatal("oversize frame accepted")
	}
}

func TestUDPDirectTimeout(t *testing.T) {
	silent, e := net.ListenPacket("udp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer silent.Close()
	dir := testKeys(t)
	node := testRelay(t, dir, dualEcho(t), true)
	_, addr := testManager(t, dir, route{Name: "echo", Protocol: "udp", Transport: "auto", Direct: silent.LocalAddr().String()}, node)
	a := testConn(t, "udp", addr)
	a.Write([]byte("do not replay"))
	silent.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, e = silent.ReadFrom(make([]byte, 16)); e != nil {
		t.Fatal(e)
	}
	time.Sleep(130 * time.Millisecond)
	assertPacket(t, a, []byte("second"))
}

func TestQUICTCPHalfClose(t *testing.T) {
	dir := testKeys(t)
	node := testRelay(t, dir, dualEcho(t), true)
	_, addr := testManager(t, dir, route{Name: "echo", Transport: "auto"}, node)
	tcp := testConn(t, "tcp", addr).(*net.TCPConn)
	body := bytes.Repeat([]byte("12345678"), 256*1024)
	done := make(chan error, 1)
	go func() {
		_, e := tcp.Write(body)
		if e == nil {
			e = tcp.CloseWrite()
		}
		done <- e
	}()
	data, e := io.ReadAll(tcp)
	if e != nil || !bytes.Equal(data, body) {
		t.Fatalf("TCP via QUIC: %d / %d, %v", len(data), len(body), e)
	}
	if e = <-done; e != nil {
		t.Fatal(e)
	}
}

func TestUDPReconfigure(t *testing.T) {
	m, addr := testManager(t, t.TempDir(), route{Name: "test", Protocol: "both", Direct: dualEcho(t)})
	a := testConn(t, "udp", addr)
	assertPacket(t, a, []byte("before"))
	cfg := cloneConfig(m.cfg)
	cfg.Routes[0].Protocol = "tcp"
	if e := m.apply(cfg, false); e != nil {
		t.Fatal(e)
	}
	probe, e := net.ListenPacket("udp", addr)
	if e != nil {
		t.Fatal(e)
	}
	probe.Close()
	tcp := testConn(t, "tcp", addr)
	assertPacket(t, tcp, []byte("preserve"))
	cfg.Routes[0].Protocol = "both"
	if e = m.apply(cfg, false); e != nil {
		t.Fatal(e)
	}
	assertPacket(t, a, []byte("after"))
	assertPacket(t, tcp, []byte("continue"))
}

func TestTunnelListenNetwork(t *testing.T) {
	for addr, suffix := range map[string]string{
		"0.0.0.0:32000": "4", "[::]:32000": "6", "127.0.0.1:1": "4", "[::1]:1": "6", "localhost:1234": "",
	} {
		for _, proto := range []string{"udp", "tcp"} {
			if got := listenNetwork(proto, addr); got != proto+suffix {
				t.Fatalf("%s: %s", addr, got)
			}
		}
	}
}

func TestQUICPortRelease(t *testing.T) {
	dir := testKeys(t)
	server, e := identity(dir, "server")
	if e != nil {
		t.Fatal(e)
	}
	clientCfg, e := identity(dir, "client")
	if e != nil {
		t.Fatal(e)
	}
	c := config{Routes: []route{{Name: "echo", Target: dualEcho(t), Protocol: "udp"}}}
	l, e := startQUIC(t.Context(), "127.0.0.1:0", c, server, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	addr := l.transport.Conn.LocalAddr().String()
	p := pool{client: &client{cfg: clientCfg, endpoints: []string{addr}}}
	conn, e := p.tunnel(t.Context(), "echo", true, true)
	if e != nil {
		t.Fatal(e)
	}
	defer conn.Close()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	fresh, e := net.ListenPacket("udp4", addr)
	if e != nil {
		t.Fatal(e)
	}
	fresh.Close()
}

func TestTransportChoiceAndReuse(t *testing.T) {
	dir := testKeys(t)
	// Leave TCP unread while the UDP backend on the same port echoes.
	listener, udp := testutil.TCPUDP(t)
	go func() {
		buf := make([]byte, 100)
		n, addr, e := udp.ReadFrom(buf)
		if e == nil {
			udp.WriteTo(buf[:n], addr)
		}
	}()
	node := testRelay(t, dir, listener.Addr().String(), true)
	cfg, err := identity(dir, "client")
	if err != nil {
		t.Fatal(err)
	}
	p := &pool{meter: &capacity{}, client: &client{cfg: cfg, endpoints: []string{net.JoinHostPort(node.Host, fmt.Sprint(node.Ports[0]))}}}
	a, err := p.tunnel(t.Context(), "echo", false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := p.tunnel(t.Context(), "echo", true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if a.(*quicStream).session != b.(*quicStream).session {
		t.Fatal("expected shared connection")
	}
	peer, e := listener.Accept()
	if e != nil {
		t.Fatal(e)
	}
	defer peer.Close()
	done := make(chan error, 1)
	go func() { _, err := a.Write(make([]byte, 32<<20)); done <- err }()
	deadline := time.Now().Add(time.Second)
	for a.(*quicStream).writeMu.TryLock() {
		a.(*quicStream).writeMu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("no active writer")
		}
		time.Sleep(time.Millisecond)
	}
	a.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("write was not interrupted")
		}
	case <-time.After(time.Second):
		t.Fatal("blocked writer")
	}
	b.SetDeadline(time.Now().Add(2 * time.Second))
	assertPacket(t, &packetStream{b}, []byte("still alive"))
	p.meter.observeTransport("TCP", time.Now(), true)
	p.meter.observeTransport("QUIC", time.Now().Add(-time.Second), true)
	if p.preferQUIC() {
		t.Fatal("expected faster TCP")
	}
	p.meter.observeTransport("TCP", time.Now(), false)
	if !p.preferQUIC() {
		t.Fatal("expected healthy QUIC")
	}
}

func TestNativeDatagrams(t *testing.T) {
	dir := testKeys(t)
	node := testRelay(t, dir, dualEcho(t), true)
	m, addr := testManager(t, dir, route{Name: "echo", Protocol: "udp", Datagram: true}, node)
	c := testConn(t, "udp", addr)
	for _, b := range [][]byte{[]byte("native"), {}, bytes.Repeat([]byte("A"), 4000), []byte("again")} {
		assertPacket(t, c, b)
	}
	m.Lock()
	defer m.Unlock()
	for _, f := range m.flows {
		if v := f.view(false, false); v.Transport != "QUIC DATAGRAM" {
			t.Fatal(v.Transport)
		}
	}
}

func TestSameUDPSourceAfterNetworkChange(t *testing.T) {
	m, addr := testManager(t, testKeys(t), route{Name: "switch", Protocol: "both", Direct: dualEcho(t)})
	u, c := testConn(t, "udp", addr), testConn(t, "tcp", addr)
	assertPacket(t, u, []byte("before-udp"))
	assertPacket(t, c, []byte("before-tcp"))
	m.Lock()
	old := m.entries[addr].packets
	var id string
	for key, f := range m.flows {
		if f.protocol == "udp" {
			id = key
		}
	}
	initial := m.network
	m.switchNetwork("second-network")
	m.switchNetwork(initial)
	keep := m.entries[addr].packets == old
	m.Unlock()
	if id == "" || !keep {
		t.Fatal("missing UDP association or listener replaced")
	}
	assertPacket(t, u, []byte("after-udp"))
	assertPacket(t, c, []byte("after-tcp"))
	m.Lock()
	defer m.Unlock()
	for key, f := range m.flows {
		if key != id && f.protocol == "udp" && f.source == u.LocalAddr().String() {
			return
		}
	}
	t.Fatal("same client did not get a new association")
}
