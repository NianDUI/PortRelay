package core

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestMultiplexedBond(t *testing.T) {
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys")
	if err := os.Mkdir(keys, 0700); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"server", "client"} {
		if err := createIdentity(keys, role); err != nil {
			t.Fatal(err)
		}
	}
	sc, _ := identity(dir, "server")
	cc, _ := identity(dir, "client")
	listener := func(handler func(net.Conn)) string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		go func() {
			for {
				c, e := l.Accept()
				if e != nil {
					return
				}
				go func() { defer c.Close(); handler(c) }()
			}
		}()
		return l.Addr().String()
	}
	var outer, targets atomic.Int32
	backend := listener(func(c net.Conn) { targets.Add(1); io.Copy(c, c) })
	exit := listener(func(c net.Conn) { serveBond(c, sc, map[string]string{"echo": backend}) })
	relayAddr := listener(func(c net.Conn) { outer.Add(1); serve(c, sc, map[string]string{bondRoute: exit}) })
	selected := &client{cfg: cc, dialer: net.Dialer{Timeout: time.Second}, endpoints: []string{relayAddr}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	l := &lease{ctx: ctx, selected: selected}
	p := &pool{relay: relay{Host: "local"}, client: &client{lease: l}, meter: &capacity{}}
	dial := func(id byte) net.Conn {
		lane, e := p.dialBond(ctx, cc.RootCAs, bondHello{Packed: id == 'b', ID: string(bytes.Repeat([]byte{id}, 64)), Route: "echo"})
		if e != nil {
			t.Fatal(e)
		}
		if _, ok := lane.transport().(*pooledStream); !ok {
			t.Fatal("multiplexing not negotiated")
		}
		if lane.packed != (id == 'b') {
			t.Fatal("compression negotiation")
		}
		left, right := bondPair(t)
		s := newBond(ctx, left, nil)
		go func() { defer left.Close(); s.run(lane) }()
		return right
	}
	a, b := dial('a'), dial('b')
	if _, err := p.dialBond(ctx, cc.RootCAs, bondHello{ID: string(bytes.Repeat([]byte("x"), 64)), Route: "echo", Join: true}); err != errSessionEnded {
		t.Fatalf("expected ended session, got %v", err)
	}
	check := func(c net.Conn, id byte) {
		data := bytes.Repeat([]byte{id}, 4096)
		if _, err := c.Write(data); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, len(data))
		if _, err := io.ReadFull(c, buf); err != nil || !bytes.Equal(buf, data) {
			t.Fatal("stream corruption", err)
		}
	}
	check(a, 1)
	check(b, 2)
	a.Close()
	check(b, 3)
	c := dial('c')
	check(c, 4)
	c.Close()
	if outer.Load() != 1 || targets.Load() != 3 {
		t.Fatal(outer.Load(), targets.Load())
	}
	// A new lease must use a new tunnel without closing the old streams.
	l.Lock()
	l.selected = &client{cfg: cc, dialer: selected.dialer, endpoints: selected.endpoints}
	l.Unlock()
	d := dial('d')
	check(d, 5)
	check(b, 6)
	if outer.Load() != 2 || targets.Load() != 4 {
		t.Fatal(outer.Load(), targets.Load())
	}
	bulk, err := p.dialBond(ctx, cc.RootCAs, bondHello{dedicated: true, ID: string(bytes.Repeat([]byte("g"), 64)), Route: "echo"})
	if err != nil {
		t.Fatal(err)
	}
	bulk.Close()
	check(d, 7)
	if outer.Load() != 3 {
		t.Fatal("bulk shared interactive transport", outer.Load())
	}
	before := targets.Load()
	raw, err := p.dialTransport(ctx, cc.RootCAs, l.selected, false)
	if err != nil {
		t.Fatal(err)
	}
	if v := measureExit(ctx, raw); v.Up <= 0 || v.Down <= 0 || v.RTT <= 0 || targets.Load() != before {
		t.Fatal(v, targets.Load(), before)
	}
	b.Close()
	d.Close()
	// A server that knows only the legacy protocol still accepts an ALPN offer.
	old := listener(func(c net.Conn) {
		inner := tls.Server(c, sc)
		defer inner.Close()
		if inner.Handshake() == nil {
			serveBondStream(inner, fingerprint(inner.ConnectionState().PeerCertificates[0].Raw), map[string]string{"echo": backend})
		}
	})
	oldRelay := listener(func(c net.Conn) { serve(c, sc, map[string]string{bondRoute: old}) })
	oldClient := &client{cfg: cc, dialer: selected.dialer, endpoints: []string{oldRelay}}
	oldPool := &pool{relay: relay{Host: "legacy"}, client: oldClient, meter: &capacity{}}
	lane, e := oldPool.dialBond(ctx, cc.RootCAs, bondHello{ID: string(bytes.Repeat([]byte("z"), 64)), Route: "echo"})
	if e != nil {
		t.Fatal(e)
	}
	if _, ok := lane.transport().(*pooledStream); ok {
		t.Fatal("unexpected mux")
	}
	lane.Close()
}
