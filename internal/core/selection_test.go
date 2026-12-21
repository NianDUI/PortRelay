package core

import (
	"math"
	"testing"
	"time"
)

func TestEntrySelection(t *testing.T) {
	node := func(host string, mbps float64, ms int64) *pool {
		p := &pool{relay: relay{Host: host, Mbps: mbps, tuning: defaults}, meter: &capacity{}}
		p.meter.quality(observation{MS: ms})
		return p
	}
	a, b := node("a", 100, 50), node("b", 97, 53)
	r := &routeState{route: route{Policy: policy{tuning: defaults, Traffic: "auto", Small: "stable", SmallNode: "auto", Large: "bandwidth", LargeNode: "auto", Threshold: 8}}, stats: &metrics{}, pools: []*pool{a, b}}
	expect := func(n int64, udp bool, want *pool) {
		t.Helper()
		plan := r.plan(n, udp, false)
		if plan.nodes[0] != want {
			t.Fatalf("expected %s got %s (%s)", want.Host, plan.nodes[0].Host, plan.reason)
		}
	}
	const bulk = 9 << 20
	expect(0, false, a)
	f := &flow{route: r, node: b, protocol: "tcp"}
	f.setDecision(r.plan(0, false, true))
	f.confirmEntry()
	if f.decision != "首选入口未采用，改走备用入口" {
		t.Fatal(f.decision)
	}
	expect(0, false, b)
	if r.report()["selectionReason"] != "指标接近，沿用近期入口" {
		t.Fatal("missing selection reason")
	}
	expect(0, true, a)
	expect(bulk, false, a)
	r.recentEntry(false, true).Store(&entryChoice{b, time.Now()})
	expect(bulk, false, b)
	b.Mbps = 94
	expect(bulk, false, a)
	b.Mbps = 97
	r.stats.health("b", false)
	expect(0, false, a)
	r.stats.health("b", true)
	r.Policy.SmallNode = "a"
	expect(0, false, a)
	r.Policy.SmallNode = "auto"
	r.Policy.Weighted = "weighted"
	expect(0, false, a)
	r.Policy.Weighted = ""
	b.meter.probe = diagnostic{At: time.Now().Unix(), Sent: 10, Received: 5}
	expect(0, false, a)
	b.meter.probe = diagnostic{}
	expect(0, false, b)
	b.meter.latency = 64
	expect(0, false, a)
	b.meter.latency = 53
	r.recentEntry(false, false).Store(&entryChoice{b, time.Now().Add(-31 * time.Second)})
	expect(0, false, a)
	a.Type = "tcp"
	expect(0, true, b)
	expect(0, false, a)
}

func TestEntryHysteresisGuards(t *testing.T) {
	now := time.Now()
	a, b := &pool{relay: relay{Host: "a", tuning: defaults}}, &pool{relay: relay{Host: "b", tuning: defaults}}
	r := &routeState{route: route{Policy: policy{tuning: defaults, Traffic: "auto", Small: "stable", Large: "bandwidth", Threshold: 8}}, stats: &metrics{}}
	r.recentEntry(false, true).Store(&entryChoice{b, now})
	baseline := utilization{Limit: 100, latencyMS: 50}
	for _, tc := range []struct {
		name   string
		change func(*utilization)
	}{
		{"busy", func(u *utilization) { u.Busy = true }},
		{"forced", func(u *utilization) { u.Forced = true }},
		{"degraded", func(u *utilization) { u.degraded = true }},
		{"unknown delay", func(u *utilization) { u.latencyMS = math.Inf(1) }},
		{"bandwidth", func(u *utilization) { u.Down = 12 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := baseline
			tc.change(&prev)
			if r.keepEntry([]*pool{a, b}, map[string]utilization{"a": baseline, "b": prev}, 9<<20, false, now, time.Minute) {
				t.Fatal("unhealthy entry retained")
			}
		})
	}
	b.BulkRole = roleBackup
	if r.keepEntry([]*pool{a, b}, map[string]utilization{"a": baseline, "b": baseline}, 9<<20, false, now, time.Minute) {
		t.Fatal("backup promoted")
	}
}

func TestSideRateBoundedByDelivery(t *testing.T) {
	f := &flow{prevTime: time.Now().Add(-time.Second)}
	f.label.Store("中转 a:1000")
	f.download.Store(10000)
	f.sideBytes.Store(12000)
	v := f.view(false, false)
	if v.DownRate <= 0 || v.SideRate != v.DownRate {
		t.Fatalf("got %d / %d", v.SideRate, v.DownRate)
	}
	f.prevTime = time.Now().Add(-time.Second)
	f.download.Add(4000)
	v = f.view(false, false)
	if v.SideRate < 1 || math.Abs(float64(v.SideRate*2-v.DownRate)) > 1 {
		t.Fatalf("carry %d / %d", v.SideRate, v.DownRate)
	}
}

func TestUDPPlanRestoresEligibleNodesOnly(t *testing.T) {
	now := time.Now().Unix()
	external := &pool{relay: relay{Type: "tcp", Host: "external", Mbps: 1000, tuning: defaults}, meter: &capacity{}}
	a := &pool{relay: relay{Host: "a", Mbps: 10, tuning: defaults}, meter: &capacity{}}
	b := &pool{relay: relay{Host: "b", Mbps: 100, tuning: defaults}, meter: &capacity{}}
	r := &routeState{route: route{Policy: policy{tuning: defaults, Traffic: "auto", Small: "stable", SmallNode: "a", Large: "bandwidth", LargeNode: "auto", Threshold: 8}}, stats: &metrics{}, pools: []*pool{external, a, b}}
	check := func(n int64, spill bool) {
		t.Helper()
		plan := r.plan(n, true, true)
		if len(plan.nodes) != 2 {
			t.Fatalf("got %d UDP entries", len(plan.nodes))
		}
		if plan.spill != spill || plan.nodes[0] != b || plan.nodes[1] != a {
			t.Fatalf("unexpected UDP plan: spill=%t, candidates %s %s", plan.spill, plan.nodes[0].Host, plan.nodes[1].Host)
		}
	}
	check(9<<20, false)
	for sec := now - 2; sec <= now; sec++ {
		a.meter.add(sec, 1000000, false)
	}
	check(0, true)
}

func TestBulkEntryDeliveryFeedback(t *testing.T) {
	now := time.Now().Unix()
	a := &pool{relay: relay{Host: "a", Mbps: 100, tuning: defaults}, meter: &capacity{}}
	b := &pool{relay: relay{Host: "b", Mbps: 80, tuning: defaults}, meter: &capacity{}}
	a.meter.quality(observation{MS: 20})
	b.meter.quality(observation{MS: 100})
	r := &routeState{route: route{Policy: policy{tuning: defaults, Traffic: "auto", Small: "stable", Large: "bandwidth", Threshold: 8}}, stats: &metrics{}, pools: []*pool{a, b}}
	q := r.stats.bondQualityLocked("a", now)
	q.LastAck = now
	q.Slow = true
	const bulk = 9 << 20
	check := func(n int64, udp bool, want *pool) {
		t.Helper()
		if got := r.plan(n, udp, false).nodes[0]; got != want {
			t.Fatalf("got %s want %s", got.Host, want.Host)
		}
	}
	check(bulk, false, b)
	check(0, false, a)
	check(bulk, true, a)
	r.Policy.LargeNode = "a"
	check(bulk, false, a)
	r.Policy.LargeNode = "auto"
	q.LastAck = now - 20
	check(bulk, false, a)
	q.LastDial = now
	q.Samples = 4
	q.OK = 1
	check(bulk, false, b)
	q.LastDial = now - 65
	check(bulk, false, a)
}
