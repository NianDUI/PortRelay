package core

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestBulkSharesAndCooldown(t *testing.T) {
	lanes := map[string]*bondLane{}
	for host, rate := range map[string]float64{"stable": 3.8, "mid": 6, "fast": 10} {
		lanes[host] = newLane(nil, bondHello{Host: host, Mbps: rate, Bulk: true}, nil)
	}
	lanes["stable"].rtt = 50 * time.Millisecond
	lanes["fast"].rtt = 600 * time.Millisecond
	counts := map[string]int{}
	for i := 0; i < 200; i++ {
		counts[bestLane(lanes, 16384).host]++
	}
	if counts["fast"] < 98 || counts["stable"] > 40 {
		t.Fatal(counts)
	}
	lanes["fast"].inFlight = 10 << 20
	if bestLane(lanes, 16384).host == "fast" {
		t.Fatal("backlogged node")
	}
	m := &metrics{}
	m.add(100, 9<<20, false)
	m.noteTraffic(100, 50, true, false, policy{Traffic: "auto", Hold: 60})
	m.add(104, 1024, false)
	if m.holdUntil() != 105 || m.recentPressure(105, 9<<20) != 1024 {
		t.Fatal("stale download")
	}
}
func TestBondQuietThenResume(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	// Two ready authenticated-style fake channels to exercise the worker
	// lifetime independently from TLS and smux.
	makeP := func(host string) *pool {
		return &pool{relay: relay{Host: host, Mbps: 10}, client: &client{lease: &lease{ctx: ctx}}, meter: &capacity{}}
	}
	stable, fast := makeP("stable"), makeP("fast")
	r := &routeState{route: route{Policy: policy{Traffic: "auto", Small: "stable"}}, pools: []*pool{stable, fast}}
	f := &flow{route: r}
	prepare := func(p *pool) {
		x, y := net.Pipe()
		t.Cleanup(func() { x.Close(); y.Close() })
		p.warm.Lock()
		p.warm.conn = x
		p.warm.until = time.Now().Add(10 * time.Second)
		p.warm.Unlock()
		go func() {
			var h bondHello
			if readFrame(y, &h) == nil {
				sendFrame(y, true)
			}
		}()
	}
	prepare(fast)
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	first := newLane(a, bondHello{Host: "stable"}, stable.meter)
	s := newBond(ctx, nil, f)
	defer s.cancel()
	boost := make(chan struct{}, 1)
	go s.managePaths(ctx, nil, bondHello{Join: true}, first, []*pool{stable, fast}, boost, true)
	var lane *bondLane
	select {
	case lane = <-s.joins:
	case <-ctx.Done():
		t.Fatal("no join")
	}
	lane.SetReadDeadline(time.Now().Add(7 * time.Second))
	var buf [1]byte
	if _, e := lane.Read(buf[:]); e == nil || f.bulk.Load() {
		t.Fatal("did not cool down", e)
	}
	close(lane.done)
	prepare(fast)
	boost <- struct{}{}
	select {
	case l := <-s.joins:
		if !f.bulk.Load() || l.host != "fast" {
			t.Fatal("no promotion")
		}
		l.Close()
	case <-ctx.Done():
		t.Fatal("could not resume")
	}
}

func TestStableReserveOnlyWithProgress(t *testing.T) {
	now := time.Now()
	a := &bondLane{share: 4, reserve: .25, ackBytes: 90 * bondBlock}
	b := &bondLane{share: 10, ackBytes: 100 * bondBlock, lastAck: now}
	lanes := map[string]*bondLane{"a": a, "b": b}
	if !stableAhead(a, lanes, now) {
		t.Fatal("stable node took bulk share")
	}
	if stableAhead(a, lanes, now.Add(time.Second)) {
		t.Fatal("stalled helper blocked progress")
	}
	b.share = 3
	if stableAhead(a, lanes, now) {
		t.Fatal("no faster helper")
	}
	b.preferred = true
	if !stableAhead(a, lanes, now) {
		t.Fatal("ignored preference")
	}
}

func TestBulkRoleHandoff(t *testing.T) {
	lanes := map[string]*bondLane{}
	for host, role := range map[string]bulkRole{"a": roleMain, "b": roleMain, "stable": roleAssist, "last": roleBackup} {
		lanes[host] = newLane(nil, bondHello{Host: host, Role: role, Bulk: true, Mbps: 5}, nil)
	}
	lanes["b"].share = 10
	counts := map[string]int{}
	for i := 0; i < 300; i++ {
		counts[bestLane(lanes, 16384).host]++
	}
	if counts["a"] != 100 || counts["b"] != 200 {
		t.Fatal(counts)
	}
	for _, h := range []string{"a", "b"} {
		if bestLane(lanes, 128).role != roleMain {
			t.Fatal("premature fallback")
		}
		lanes[h].inFlight = 1
		lanes[h].progress = time.Now().Add(-5 * time.Second)
	}
	if bestLane(lanes, 128).role != roleAssist {
		t.Fatal("missing fallback")
	}
	lanes["b"].progress = time.Now()
	if bestLane(lanes, 128).host != "b" {
		t.Fatal("failed recovery")
	}
	delete(lanes, "a")
	delete(lanes, "b")
	delete(lanes, "stable")
	if bestLane(lanes, 128).role != roleBackup {
		t.Fatal("last resort")
	}
}

func TestBetterLane(t *testing.T) {
	makePool := func(host string, mbps float64) *pool {
		return &pool{relay: relay{Host: host, Mbps: mbps}, client: &client{lease: &lease{ctx: t.Context()}}, meter: &capacity{}}
	}
	a, b, c := makePool("a", 4), makePool("b", 10), makePool("c", 5)
	peers := []*pool{a, b, c}
	active := map[*pool]*bondLane{a: {}, b: {}}
	r := &routeState{route: route{Policy: policy{Large: "bandwidth"}}, stats: &metrics{}}
	now := time.Now()
	if _, newp := r.betterLane(active, peers, nil, now); newp != nil {
		t.Fatal("churn")
	}
	c.Mbps = 8
	if old, newp := r.betterLane(active, peers, nil, now); old != a || newp != c {
		t.Fatal("missed replacement")
	}
	if _, newp := r.betterLane(active, peers, map[*pool]time.Time{c: now.Add(time.Minute)}, now); newp != nil {
		t.Fatal("cooldown")
	}
	d := makePool("d", 7.7)
	d.meter.latencyValid = true
	d.meter.latency = 22
	d.meter.qualityAt = now.Unix()
	for _, list := range [][]*pool{{c, d}, {d, c}} {
		if _, got := r.betterLane(active, list, nil, now); got != d {
			t.Fatal("latency tie-break lost")
		}
	}
	d.Mbps = 7
	if _, got := r.betterLane(active, []*pool{d, c}, nil, now); got != c {
		t.Fatal("latency overrode bandwidth")
	}
	r.Policy.LargeNode = "a"
	if _, newp := r.betterLane(active, peers, nil, now); newp != nil {
		t.Fatal("pin displaced")
	}
}
