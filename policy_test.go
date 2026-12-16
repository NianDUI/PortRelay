package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWindowAndOrder(t *testing.T) {
	m := &metrics{}
	m.add(100, 1<<20, true)
	m.add(109, 2, true)
	if _, n := m.snapshot(109); n != 1<<20+2 {
		t.Fatal(n)
	}
	if _, n := m.snapshot(110); n != 2 {
		t.Fatal(n)
	}
	p := policy{Direct: "prefer", Small: "stable", Large: "bandwidth", Threshold: 1}
	r := routeState{route: route{Policy: p}, stats: m, pools: []*pool{
		{relay: relay{Host: "a", Mbps: 10}}, {relay: relay{Host: "b", Mbps: 100}},
	}}
	check := func(host string) {
		t.Helper()
		if r.ordered()[0].Host != host {
			t.Fatal(host)
		}
	}
	check("a")
	m.add(time.Now().Unix(), 1<<20, true)
	check("b")
	m.health("b", false)
	check("a")
	m.health("b", true)
	check("b")
	r.Policy = p.merge(policy{Traffic: "small", SmallNode: "b"})
	check("b")
	r.Policy = p.merge(policy{Traffic: "large", LargeNode: "a"})
	check("a")
	r.Policy = p.merge(policy{Large: "stable"})
	check("a")
}

func TestRelayPolicyReload(t *testing.T) {
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys")
	if err := os.Mkdir(keys, 0700); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"client", "server"} {
		if err := createIdentity(keys, role); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := identity(dir, "server")
	if err != nil {
		t.Fatal(err)
	}
	listen := func() net.Listener {
		l, e := net.Listen("tcp4", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { l.Close() })
		return l
	}
	node := func(host, tag string, mbps int) relay {
		target := listen()
		go func() {
			for {
				c, e := target.Accept()
				if e != nil {
					return
				}
				go func() { defer c.Close(); io.WriteString(c, tag); io.Copy(c, c) }()
			}
		}()
		l := listen()
		go func() {
			for {
				c, e := l.Accept()
				if e != nil {
					return
				}
				go serve(c, cfg, map[string]string{"test": target.Addr().String()})
			}
		}()
		port := l.Addr().(*net.TCPAddr).Port
		return relay{Host: host, Ports: []int{port, port}, Mbps: float64(mbps)}
	}
	reserved := listen()
	addr := reserved.Addr().String()
	reserved.Close()
	c := config{Mode: "client", Rotate: "5m", DirectTimeout: "1s", RetryAfter: "10s",
		Policy: policy{Direct: "relay", Small: "stable", Large: "bandwidth", Threshold: 1},
		Routes: []route{{Listen: addr, Name: "test"}},
		Relays: []relay{node("127.0.0.1", "A", 10), node("localhost", "B", 100)}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := &manager{path: filepath.Join(dir, "client.json"), ctx: ctx}
	if err := m.apply(c, false); err != nil {
		t.Fatal(err)
	}
	defer m.entries[addr].listener.Close()
	request := func(want string) net.Conn {
		t.Helper()
		conn, e := net.DialTimeout("tcp", addr, time.Second)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { conn.Close() })
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		var tag [1]byte
		if _, e = io.ReadFull(conn, tag[:]); e != nil || string(tag[:]) != want {
			t.Fatalf("want %s, got %s (%v)", want, tag, e)
		}
		return conn
	}
	first := request("A")
	other := request("A")
	rec := httptest.NewRecorder()
	m.listFlows(rec, false)
	var flows []flowView
	if err := json.Unmarshal(rec.Body.Bytes(), &flows); err != nil || len(flows) != 2 {
		t.Fatalf("flows: %v %v", flows, err)
	}
	for _, f := range flows {
		if f.Source == other.LocalAddr().String() {
			response := httptest.NewRecorder()
			m.closeFlow(response, f.ID)
			if response.Code != 204 {
				t.Fatal(response.Code)
			}
		}
	}
	other.SetReadDeadline(time.Now().Add(time.Second))
	if _, e := other.Read(make([]byte, 1)); e == nil {
		t.Fatal("single close failed")
	} else if n, ok := e.(net.Error); ok && n.Timeout() {
		t.Fatal("close timed out")
	}

	if _, err := first.Write(make([]byte, 600*1024)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(io.Discard, first, 600*1024); err != nil {
		t.Fatal(err)
	}
	request("B")
	c.Policy.Large = "stable"
	if err := m.apply(c, true); err != nil {
		t.Fatal(err)
	}
	request("A")
	if _, err := first.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(first, buf); err != nil || string(buf) != "ping" {
		t.Fatal("existing connection lost", err)
	}
	busy := listen()
	c.Routes = []route{{Name: "other", Listen: busy.Addr().String()}}
	if m.apply(c, true) == nil {
		t.Fatal("expected bind failure")
	}
	request("A")

	if err := m.reset(); err != nil {
		t.Fatal(err)
	}
	first.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := first.Read(buf); err == nil {
		t.Fatal("session still open")
	} else if e, ok := err.(net.Error); ok && e.Timeout() {
		t.Fatal("disconnect timed out")
	}
	request("A")
}

func TestSpilloverAndRecovery(t *testing.T) {
	now := time.Now().Unix()
	small := &pool{relay: relay{Host: "small", Mbps: 4}, meter: &capacity{}}
	large := &pool{relay: relay{Host: "large", Mbps: 40}, meter: &capacity{}}
	route := routeState{route: route{Policy: policy{Traffic: "auto", Small: "stable", Large: "bandwidth", Threshold: 8}}, stats: &metrics{}, pools: []*pool{small, large}}
	initial, spill := route.choose(0)
	if spill || initial[0] != small {
		t.Fatal("small not selected")
	}
	small.meter.add(now-1, 1000000, false)
	order, spill := route.choose(0)
	if !spill || order[0] != large {
		t.Fatal("no spillover")
	}
	route.Policy.Traffic = "small"
	order, spill = route.choose(0)
	if spill || order[0] != small {
		t.Fatal("manual override ignored")
	}
	if small.usage(now + 4).Busy {
		t.Fatal("load failed to recover")
	}
}

func TestDisabledRelayExcludedFromBothHops(t *testing.T) {
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(keys, 0700))
	for _, role := range []string{"client", "server"} {
		must(createIdentity(keys, role))
	}
	cert, err := os.ReadFile(filepath.Join(keys, "server.crt"))
	must(err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := config{Mode: "client", Rotate: "5m", Routes: []route{{Name: "a", Disabled: true, Listen: "127.0.0.1:63821"}}, Policy: policy{SmallNode: "192.0.2.2", Threshold: 8}}
	for _, host := range []string{"192.0.2.1", "192.0.2.2"} {
		must(os.WriteFile(filepath.Join(keys, host+".crt"), cert, 0600))
		c.Relays = append(c.Relays, relay{Host: host, Control: 32000, Ports: []int{32001, 33000}})
	}
	m := manager{ctx: ctx, path: filepath.Join(dir, "client.json")}
	for _, disabled := range []bool{false, true, false} {
		c = cloneConfig(c)
		c.Relays[1].Disabled = disabled
		must(m.apply(c, false))
		r := m.entries[c.Routes[0].Listen].state
		if (r.ordered()[0].Host == c.Relays[1].Host) == disabled {
			t.Fatal("entry selection", disabled)
		}
		if (len(r.meshQuery("192.0.2.1", false).Exits) > 0) == disabled {
			t.Fatal("exit selection", disabled)
		}
		if sharedConfig(c).Relays[1].Disabled != disabled {
			t.Fatal("missing shared flag")
		}
	}
}
