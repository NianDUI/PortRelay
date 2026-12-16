package main

import (
	"context"
	"crypto/tls"
	"net"
	"net/http/httptest"
	"testing"
	"time"
)

func TestTopologySchedulingAndCancellation(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	p := &pool{relay: relay{Host: "127.0.0.1", Control: l.Addr().(*net.TCPAddr).Port}, pin: []byte{1}, client: &client{cfg: &tls.Config{ServerName: "server.portrelay"}}}
	m := &manager{entries: map[string]mapping{}}
	for _, name := range []string{"first", "second"} {
		r := route{Listen: name, Policy: policy{Mesh: "adaptive"}}
		m.cfg.Routes = append(m.cfg.Routes, r)
		m.entries[name] = mapping{state: &routeState{route: r, stats: &metrics{}, pools: []*pool{p}}}
	}
	now := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.paused = true
	m.autoTopology(ctx, now)
	m.paused = false
	m.cfg.TopologyMinutes = -1
	m.autoTopology(ctx, now)
	m.cfg.TopologyMinutes = 0
	m.entries["first"].state.stats.add(now.Unix(), 640<<10, false)
	m.autoTopology(ctx, now)
	if m.probing || !m.nextProbe.IsZero() {
		t.Fatal("started when busy, paused or disabled")
	}
	now = now.Add(11 * time.Second)
	m.Lock()
	m.autoTopology(ctx, now)
	m.autoTopology(ctx, now.Add(6*time.Minute))
	scheduled := m.probing && m.probeCursor == 1 && m.nextProbe.Equal(now.Add(5*time.Minute))
	m.Unlock()
	if !scheduled {
		t.Fatal("wrong rotation or overlapping probes")
	}
	l.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second))
	conn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	w := httptest.NewRecorder()
	m.speedTest(w, "", "")
	if w.Code != 409 {
		t.Fatal("speed test overlap")
	}
	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for {
		m.Lock()
		running := m.probing
		m.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("probe did not stop")
		}
		time.Sleep(time.Millisecond)
	}
	if len(m.entries["first"].state.stats.probes) != 0 {
		t.Fatal("cancellation recorded as failure")
	}
}
func TestCongestedAndStalledPreferredLane(t *testing.T) {
	a := newLane(nil, bondHello{Host: "a", Role: roleMain, Mbps: 10}, nil)
	b := newLane(nil, bondHello{Host: "b", Role: roleMain, Mbps: 10}, nil)
	lanes := map[string]*bondLane{"a": a, "b": b}
	a.timing.Slow = true
	a.timing.LastAck = time.Now().Unix()
	n := 0
	for range 165 {
		if bulkLane(lanes, 8192) == a {
			n++
		}
	}
	if n < 64 || n > 66 {
		t.Fatal("congested share", n)
	}
	a.preferred = true
	a.inFlight = 1
	a.progress = time.Now().Add(-4 * time.Second)
	b.role = roleAssist
	if bulkLane(lanes, 8192) != b {
		t.Fatal("blocked by stalled preferred lane")
	}
	a.progress = time.Now()
	if bulkLane(lanes, 8192) != a {
		t.Fatal("recovered preferred lane ignored")
	}
}
