package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestMeshFallback(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	for _, dir := range []string{a, b} {
		k := filepath.Join(dir, "keys")
		if err := os.Mkdir(k, 0700); err != nil {
			t.Fatal(err)
		}
		if err := createIdentity(k, "server"); err != nil {
			t.Fatal(err)
		}
	}
	if err := createIdentity(filepath.Join(a, "keys"), "client"); err != nil {
		t.Fatal(err)
	}
	crt, err := os.ReadFile(filepath.Join(a, "keys", "client.crt"))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(b, "keys", "client.crt"), crt, 0600); err != nil {
		t.Fatal(err)
	}
	listen := func() net.Listener {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		return l
	}
	target := listen()
	go func() {
		for {
			conn, e := target.Accept()
			if e != nil {
				return
			}
			go func() { defer conn.Close(); io.Copy(conn, conn) }()
		}
	}()
	backend := target.Addr().String()
	udpTarget := dualEcho(t)
	start := func(dir string) (*mesh, net.Listener, *tls.Config) {
		cfg, e := identity(dir, "server")
		if e != nil {
			t.Fatal(e)
		}
		graph, e := loadMesh(dir, cfg)
		if e != nil {
			t.Fatal(e)
		}
		graph.udpRoutes = map[string]string{"packet": udpTarget}
		cfg.NextProtos = append(cfg.NextProtos, udpALPN)
		l := listen()
		go func() {
			for {
				c, e := l.Accept()
				if e != nil {
					return
				}
				go serveLeaseGraph(c, config{Routes: []route{{Name: "packet", Target: udpTarget, Protocol: "udp"}}, Host: "127.0.0.1", Ports: []int{0, 0}, Rotate: "1s"}, cfg, map[string]string{"echo": backend}, graph)
			}
		}()
		return graph, l, cfg
	}
	first, entry, _ := start(a)
	last, exit, cert := start(b)
	first.directDial = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("simulated unreachable target")
	}
	cfg, err := identity(a, "client")
	if err != nil {
		t.Fatal(err)
	}
	cl := &client{cfg: cfg, dialer: net.Dialer{Timeout: 2 * time.Second}, endpoints: []string{entry.Addr().String()}}
	query := func() meshRequest {
		return meshRequest{Route: "echo", Exits: []candidate{{Host: "127.0.0.1", Port: exit.Addr().(*net.TCPAddr).Port, Cert: cert.Certificates[0].Certificate[0]}}}
	}
	t.Run("SignedChains", func(t *testing.T) {
		graphs := []*mesh{first, last}
		listeners := []net.Listener{entry, exit}
		for range 2 {
			dir := testKeys(t)
			if err := os.WriteFile(filepath.Join(dir, "keys", "client.crt"), crt, 0600); err != nil {
				t.Fatal(err)
			}
			g, l, _ := start(dir)
			graphs = append(graphs, g)
			listeners = append(listeners, l)
		}
		var nodes []syncNode
		q := meshRequest{Route: "echo", Until: time.Now().Unix() + 60, Signer: fingerprint(cfg.Certificates[0].Certificate[0])}
		key := cfg.Certificates[0].PrivateKey.(ed25519.PrivateKey)
		for i, g := range graphs {
			n := syncNode{Host: "127.0.0.1", Control: listeners[i].Addr().(*net.TCPAddr).Port, Cert: g.cert.Certificate[0]}
			nodes = append(nodes, n)
			if i > 0 {
				q.Exits = append(q.Exits, candidate{Cert: n.Cert})
			}
		}
		for _, g := range graphs {
			g.hub.Lock()
			g.hub.data.Nodes = nodes
			g.hub.lastReplica = time.Now()
			g.hub.Unlock()
		}
		defer func() {
			for _, g := range graphs {
				g.hub.Lock()
				g.hub.data.Nodes = nil
				g.hub.Unlock()
			}
			first.mu.Lock()
			clear(first.paths)
			first.mu.Unlock()
			first.ports.Lock()
			clear(first.ports.outbound)
			first.ports.Unlock()
		}()
		q.signChains(key, nodes[0].Cert)
		if len(q.Chains) != 0 {
			t.Fatal("default exceeded two hops")
		}
		q.maxHops = 4
		q.signChains(key, nodes[0].Cert)
		if len(q.Chains) != maxChains {
			t.Fatal(len(q.Chains))
		}
		p := q.Chains[0]
		if _, ok := last.chainRoute(p, q, nodes[0].Cert); !ok {
			t.Fatal("missing chain")
		}
		if _, ok := last.chainRoute(p, q, nodes[2].Cert); ok {
			t.Fatal("wrong predecessor")
		}
		for _, change := range []func(*meshRequest){
			func(x *meshRequest) { x.UDP = true }, func(x *meshRequest) { x.Probe = true },
			func(x *meshRequest) { x.Route = "other" }, func(x *meshRequest) { x.Until = 1 },
		} {
			x := q
			change(&x)
			if _, ok := first.chainRoute(p, x, nil); ok {
				t.Fatal("changed grant")
			}
		}
		for _, id := range []string{p.IDs[0], "unknown"} {
			bad := meshChain{IDs: []string{p.IDs[0], p.IDs[1], id}}
			bad.Signature = ed25519.Sign(key, bad.message(q))
			if _, ok := first.chainRoute(bad, q, nil); ok {
				t.Fatal("loop or unknown identity")
			}
		}
		for _, i := range []int{0, 1} {
			for _, probe := range []bool{false, true} {
				x := q
				x.Probe = probe
				x.Packed = !probe && i == 1
				x.signChains(key, nodes[0].Cert)
				x.Chains = x.Chains[i : i+1]
				x.Exits = nil
				conf := cfg.Clone()
				conf.NextProtos = []string{meshALPN}
				c, err := tls.Dial("tcp", entry.Addr().String(), conf)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				c.SetDeadline(time.Now().Add(6 * time.Second))
				var reply meshReply
				if err = sendFrame(c, x); err == nil {
					err = readFrame(c, &reply)
				}
				if err != nil || reply.Error != "" || len(reply.Paths) != 2 {
					t.Fatalf("chain %d %v %+v", i, err, reply)
				}
				path := reply.Paths[1]
				want := "127.0.0.1 → 127.0.0.1"
				if i == 1 {
					want += " → 127.0.0.1"
				}
				if path.Error != "" || path.Via != want || path.PeerPort == 0 || probe && path.Mbps <= 0 {
					t.Fatalf("%+v", path)
				}
				if !probe {
					if x.Packed != reply.Packed {
						t.Fatal("chain negotiation")
					}
					var stream net.Conn = c
					if reply.Packed {
						stream = pack(c, nil)
					}
					if _, err = stream.Write([]byte("test")); err != nil {
						t.Fatal(err)
					}
					b := make([]byte, 4)
					if _, err = io.ReadFull(stream, b); err != nil || string(b) != "test" {
						t.Fatal(err)
					}
				}
				c.Close()
				x.Chain = &x.Chains[0]
				if last.consumeChain(x) {
					t.Fatal("replayed data grant")
				}
			}
		}
	})
	t.Run("ControlBackup", func(t *testing.T) {
		dead := listen()
		deadPort := dead.Addr().(*net.TCPAddr).Port
		dead.Close()
		q := query()
		q.Probe = true
		q.Light = true
		q.Exits[0].ControlBackup = q.Exits[0].Port
		q.Exits[0].Port = deadPort
		temp := &client{cfg: cfg, dialer: cl.dialer, endpoints: []string{dead.Addr().String()}, probeBackup: entry.Addr().(*net.TCPAddr).Port}
		conn, res, err := temp.connectMesh(t.Context(), 0, q)
		if conn != nil {
			conn.Close()
		}
		if err != nil || len(res.Paths) != 2 {
			t.Fatalf("backup probe %v %+v", err, res)
		}
		for _, v := range res.Paths {
			if v.Via != "" && v.Error != "" {
				t.Fatal(v.Error)
			}
		}
		first.mu.Lock()
		first.paths = map[string]map[string]*pathStat{}
		first.mu.Unlock()
		first.ports.Lock()
		clear(first.ports.outbound)
		first.ports.Unlock()
	})
	t.Run("UDPExit", func(t *testing.T) {
		q := query()
		q.Route = "packet"
		q.entryPin = first.cert.Certificate[0]
		p := &pool{client: cl}
		conn, e := p.openTunnel(t.Context(), q.Route, true, false, &q)
		if e != nil {
			t.Fatal(e)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(2 * time.Second))
		assertPacket(t, &packetStream{conn}, []byte("via exit"))
		q.Token = q.Exits[0].Token
		q.UDP = false
		if last.authorized(q.entryPin, q) {
			t.Fatal("UDP grant accepted for TCP")
		}
	})
	lease := lease{ctx: context.Background(), node: relay{Host: "127.0.0.1", Control: entry.Addr().(*net.TCPAddr).Port, Ports: []int{1, 65535}}}
	data, err := lease.acquire(cl)
	if err != nil || cl.capability.Load() != 1 {
		t.Fatalf("control capability %d: %v", cl.capability.Load(), err)
	}
	defer lease.release()
	var held net.Conn
	var port int
	for i := 0; i < 2; i++ {
		q := query()
		q.Packed = i == 1
		conn, reply, e := data.connectMesh(context.Background(), 0, q)
		if reply.Packed != q.Packed {
			t.Fatal("peer negotiation", e)
		}
		if e != nil {
			t.Fatalf("%v %+v", e, reply)
		}
		if reply.Via != "127.0.0.1" || len(reply.Paths) != 2-i {
			t.Fatal(reply)
		}
		conn.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err = conn.Write([]byte("hello")); err != nil {
			t.Fatal(err)
		}
		var echo [5]byte
		if _, err = io.ReadFull(conn, echo[:]); err != nil || string(echo[:]) != "hello" {
			t.Fatal(err, echo)
		}
		used := reply.Paths[len(reply.Paths)-1].PeerPort
		if used == 0 || used == exit.Addr().(*net.TCPAddr).Port {
			t.Fatal("missing peer data port", used)
		}
		if i == 0 {
			held = conn
			port = used
			defer held.Close()
		} else {
			conn.Close()
			if used != port {
				t.Fatal("lease not reused")
			}
		}
	}
	time.Sleep(1100 * time.Millisecond)
	oldAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	if c, e := net.DialTimeout("tcp", oldAddr, 300*time.Millisecond); e == nil {
		c.Close()
		t.Fatal("expired port still listening")
	}
	next, path, e := data.connectMesh(context.Background(), 0, query())
	if e != nil {
		t.Fatal(e)
	}
	defer next.Close()
	if n := path.Paths[len(path.Paths)-1].PeerPort; n == 0 || n == port {
		t.Fatalf("rotation %d -> %d", port, n)
	} else {
		t.Logf("rotated %d -> %d", port, n)
	}
	for _, stream := range []net.Conn{held, next} {
		stream.SetDeadline(time.Now().Add(2 * time.Second))
		if _, e = stream.Write([]byte("live")); e != nil {
			t.Fatal(e)
		}
		var got [4]byte
		if _, e = io.ReadFull(stream, got[:]); e != nil || string(got[:]) != "live" {
			t.Fatal(e, got)
		}
	}
	t.Run("download", func(t *testing.T) {
		testDownloadSwitch(t, first, last, cfg, entry, exit)
	})
	q := query()
	q.Probe = true
	q.Light = true
	q.Echo = true
	light, check, err := cl.connectMesh(context.Background(), 0, q)
	if err != nil {
		t.Fatal(err)
	}
	light.Close()
	if len(check.Paths) != 2 || check.Paths[0].Loss == nil || check.Paths[0].Loss.Returned != peerPackets || check.Paths[0].Loss.Arrived != peerPackets {
		t.Fatalf("peer UDP echo: %+v", check)
	}
	if len(check.Paths) != 2 || check.Paths[0].Mbps != 0 || check.Paths[0].LinkMS <= 0 {
		t.Fatalf("light probe: %+v", check)
	}
	q = query()
	q.Probe = true
	q.Echo = true
	conn, res, err := cl.connectMesh(context.Background(), 0, q)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if len(res.Paths) != 2 || res.Paths[0].Mbps <= 0 || res.Paths[0].TargetMS <= 0 || res.Paths[0].LinkMS <= 0 {
		t.Fatal(res)
	}
	q = query()
	q.Until = time.Now().Unix() + 60
	peer := first.cert.Certificate[0]
	q.Token = ed25519.Sign(cfg.Certificates[0].PrivateKey.(ed25519.PrivateKey), grant(peer, last.cert.Certificate[0], q))
	if !last.authorized(peer, q) {
		t.Fatal("valid grant denied")
	}
	t.Run("entry authorization", func(t *testing.T) {
		key := cfg.Certificates[0].PrivateKey.(ed25519.PrivateKey)
		for _, ttl := range []int64{-5, 60, 180} {
			req := query()
			req.Until = time.Now().Unix() + ttl
			req.Exits[0].Token = ed25519.Sign(key, grant(peer, last.cert.Certificate[0], req))
			alias := req.Exits[0]
			alias.Host = "127.0.0.2"
			req.Exits = append(req.Exits, alias)
			want := 1
			if ttl == 60 {
				want = 2
			}
			if n := len(first.candidates(req)); n != want {
				t.Fatalf("ttl %d got %d candidates, want %d", ttl, n, want)
			}
			req.Probe = true
			if len(first.candidates(req)) != 1 {
				t.Fatal("business grant used for probe")
			}
		}
		self := query()
		self.Until = time.Now().Unix() + 60
		self.Exits[0].Cert = peer
		self.Exits[0].Token = ed25519.Sign(key, grant(peer, peer, self))
		if len(first.candidates(self)) != 1 {
			t.Fatal("self loop accepted")
		}
	})
	q.Route = "other"
	if last.authorized(peer, q) {
		t.Fatal("wrong route accepted")
	}
	q.Route = "echo"
	q.Until = time.Now().Unix() - 1
	q.Token = ed25519.Sign(cfg.Certificates[0].PrivateKey.(ed25519.PrivateKey), grant(peer, last.cert.Certificate[0], q))
	if last.authorized(peer, q) {
		t.Fatal("expired grant accepted")
	}
	q.Until = time.Now().Unix() + 60
	if len(first.candidates(q)) != 1 {
		t.Fatal("unsigned candidate accepted")
	}
}

func TestShortlist(t *testing.T) {
	m := &metrics{}
	const now int64 = 1700000000
	m.remember("a", []pathStat{{Via: "fast", MS: 40, At: now}, {Via: "stable", MS: 50, At: now}, {Via: "down", Error: "failed", At: now}})
	seen := map[string]bool{}
	for i := int64(0); i < 3; i++ {
		nodes := []candidate{{Host: "down"}, {Host: "new"}, {Host: "stable"}, {Host: "fresh"}, {Host: "fast"}}
		chosen := m.shortlist("a", nodes, false, now+i*300)
		if len(chosen) != 3 {
			t.Fatal(chosen)
		}
		if i == 0 && (chosen[0].Host != "fast" || chosen[1].Host != "stable") {
			t.Fatal(chosen)
		}
		seen[chosen[2].Host] = true
	}
	if len(seen) < 2 {
		t.Fatal("exploration slot never changed")
	}
}

func testDownloadSwitch(t *testing.T, helper, anchor *mesh, cfg *tls.Config, via, main net.Listener) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	cfg = cfg.Clone()
	cfg.RootCAs = cfg.RootCAs.Clone()
	cert, err := x509.ParseCertificate(anchor.cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	cfg.RootCAs.AddCert(cert)
	poolFor := func(host string, l net.Listener, m *mesh, cap float64) *pool {
		n := relay{Host: host, Mbps: cap, Control: l.Addr().(*net.TCPAddr).Port, Ports: []int{1, 65535}, tuning: defaults}
		return &pool{relay: n, client: &client{cfg: cfg, dialer: net.Dialer{Timeout: 2 * time.Second}, lease: &lease{ctx: ctx, node: n}, endpoints: []string{l.Addr().String()}}, meter: &capacity{}, pin: m.cert.Certificate[0]}
	}
	first := poolFor("127.0.0.1", main, anchor, 3)
	second := poolFor("localhost", via, helper, 15)
	r := &routeState{route: route{Name: "echo", Policy: policy{Traffic: "auto", Large: "bandwidth", Threshold: 8, tuning: defaults}}, pools: []*pool{first, second}, stats: &metrics{}}
	for _, mode := range []string{"auto", "parallel"} {
		r.Policy.Download = mode
		raw, reply, err := first.client.connectMesh(ctx, 0, meshRequest{Packed: mode == "parallel", Route: "echo", Download: mode})
		if err != nil || !reply.Download {
			t.Fatal("negotiation", reply, err)
		}
		raw.SetDeadline(time.Now().Add(8 * time.Second))
		f := &flow{node: first, route: r, connected: 1, class: classifier{last: time.Now().Add(-time.Second)}}
		stream, err := downloadStream(ctx, raw, first, f)
		if err != nil {
			t.Fatal(err)
		}
		f.downloadStream = stream
		var transport net.Conn = stream
		if reply.Packed != (mode == "parallel") {
			t.Fatal("unexpected compression")
		}
		if reply.Packed {
			transport = pack(stream, &f.saved)
		}
		defer stream.Close()
		transfer := func(size int) {
			t.Helper()
			sent := make([]byte, size)
			rand.Read(sent)
			done := make(chan error, 1)
			go func() { _, e := transport.Write(sent); done <- e }()
			got := make([]byte, len(sent))
			if _, e := io.ReadFull(transport, got); e != nil {
				t.Fatal(e)
			}
			if e := <-done; e != nil || !bytes.Equal(got, sent) {
				t.Fatal("mismatched stream", e)
			}
		}
		transfer(256 << 10)
		f.download.Store(256 << 10)
		f.sampleTraffic(time.Now())
		for i := 0; i < 200; i++ {
			f.mu.Lock()
			active := f.sideActive
			f.mu.Unlock()
			if active {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		// Pace the pre-failure traffic so loopback cannot outrun the 64-frame
		// replay guard before this test deliberately closes the secondary.
		for i := 0; i < 16; i++ {
			transfer(128 << 10)
		}
		if f.sideBytes.Load() == 0 {
			t.Fatal("no data on secondary")
		}
		t.Logf("%s delivered %d bytes on secondary", mode, f.sideBytes.Load())
		session, ok := anchor.downloads.Load(stream.keys.id)
		if !ok {
			t.Fatal("session missing")
		}
		s := session.(*downloadSender)
		if anchor.downloadOwner(meshRequest{Route: stream.keys.id, Signer: "wrong"}) != nil {
			t.Fatal("wrong owner admitted")
		}
		s.mu.Lock()
		side := s.side
		s.mu.Unlock()
		if side == nil {
			t.Fatal("secondary unexpectedly lost")
		}
		go func() { time.Sleep(time.Millisecond); side.Close() }()
		transfer(2 << 20)
		if err := stream.CloseWrite(); err != nil {
			t.Fatal(err)
		}
		var end [1]byte
		if n, err := stream.Read(end[:]); n != 0 || err != io.EOF {
			t.Fatalf("end: %d %v", n, err)
		}
		stream.Close()
	}
}
