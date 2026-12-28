package core

import (
	"math"
	"testing"
	"time"
)

func TestAdaptiveFlow(t *testing.T) {
	start := time.Unix(120000, 0)
	for _, tc := range []struct{ limit, want float64 }{{2.32, 58}, {3.84, 96}, {10.90, 272.5}, {0, 256}} {
		c := classifier{last: start}
		step := int64(tc.want*1000) + 1
		for i := int64(1); i <= 3; i++ {
			c.update(start.Add(time.Duration(i)*time.Second), 0, i*step, tc.limit, defaults)
			if math.Abs(c.threshold-tc.want) > 1e-6 || (c.level == "大流量") != (i == 3) {
				t.Fatalf("%+v", c)
			}
		}
		c.update(start.Add(4*time.Second), 2*step, 3*step, tc.limit, defaults)
		if c.level != "超大流量" {
			t.Fatal(c.level)
		}
		c.update(start.Add(5*time.Second), 2*step, 3*step, tc.limit, defaults)
		if c.level != "小流量" {
			t.Fatal(c.level)
		}
	}
}

func TestRankIndependentSpill(t *testing.T) {
	node := func(host string, cap float64) *pool {
		return &pool{relay: relay{Host: host, Mbps: cap, tuning: defaults}, meter: &capacity{}}
	}
	a, b, c := node("first", 10), node("second", 5), node("last", 1)
	r := routeState{route: route{Policy: policy{Traffic: "auto", Small: "stable", SmallNode: "last", Large: "bandwidth", LargeNode: "last", Threshold: 8}}, stats: &metrics{}, pools: []*pool{a, b, c}}
	load := func(p *pool, pct int) {
		p.meter = &capacity{}
		for i := int64(0); i <= 2; i++ {
			p.meter.add(time.Now().Unix()-i, int(p.Mbps*1250*float64(pct)), false)
		}
	}
	check := func(target *pool, spill bool) {
		t.Helper()
		order, got := r.choose(0)
		if got != spill || order[0] != target {
			t.Fatalf("got %s %t, want %s %t", order[0].Host, got, target.Host, spill)
		}
	}
	check(c, false)
	load(c, 75)
	check(a, true)
	load(c, 65)
	check(a, true)
	load(c, 54)
	check(c, false)
	load(c, 95)
	load(a, 80)
	check(b, true)
	load(a, 95)
	load(b, 91)
	check(a, true)
	r.stats.health("first", false)
	check(b, true)
	r.pools = []*pool{c}
	check(c, false)
}

func TestRemainingCapacity(t *testing.T) {
	a := &pool{relay: relay{Host: "a", Mbps: 10}, meter: &capacity{}}
	b := &pool{relay: relay{Host: "b", Mbps: 8}, meter: &capacity{}}
	r := routeState{route: route{Policy: policy{Traffic: "auto", Small: "stable", Large: "bandwidth", Threshold: 8}}, stats: &metrics{}, pools: []*pool{a, b}}
	now := time.Now()
	for i := int64(0); i <= 2; i++ {
		a.meter.add(now.Unix()-i, 500000, true)
	}
	f := flow{connected: 1, route: &r, node: a, class: classifier{last: now.Add(-time.Second)}}
	a.tuning = defaults
	f.download.Store(800000)
	f.sampleTraffic(now)
	if order, _ := r.choose(0); order[0] != b {
		t.Fatal("expected free capacity on b")
	}
	r.stats.hotUntil.Store(0)
	if order, _ := r.choose(0); order[0] != a {
		t.Fatal("expected stable path after cooldown")
	}
}

func TestCapacityLearning(t *testing.T) {
	b := &capacity{}
	p := &pool{relay: relay{tuning: defaults}, meter: b}
	const now = 100000
	b.updateMeasurement(10, now-100)
	b.updateMeasurement(5, now)
	if u := p.usage(now); u.Limit != 8 || u.Mbps != 5 {
		t.Fatal(u)
	}
	for i := int64(1); i <= 5; i++ {
		b.add(now-i, 1500000, false)
	}
	p.learn(now)
	if u := p.usage(now + 100); u.Limit != 12 {
		t.Fatal(u)
	}
	p.Mode = "measured"
	if u := p.usage(now); u.Limit != 5 {
		t.Fatal(u)
	}
	p.Mbps = 2.32
	if u := p.usage(now); u.Limit != 2.32 {
		t.Fatal(u)
	}
	p.Mbps = 0
	if u := p.usage(now + speedDay); u.Limit != 5 {
		t.Fatal(u)
	}
}

func TestLargeBandwidthLatencyBands(t *testing.T) {
	node := func(host string, mbps float64, ms int64) *pool {
		p := &pool{relay: relay{Host: host, Mbps: mbps, tuning: defaults}, meter: &capacity{}}
		p.meter.quality(observation{MS: ms})
		return p
	}
	a, b, c := node("a", 100, 200), node("b", 90, 50), node("c", 81, 5)
	r := routeState{route: route{Policy: policy{Traffic: "auto", Small: "stable", Large: "bandwidth", LargeNode: "auto", Threshold: 8}}, stats: &metrics{}, pools: []*pool{a, b, c}}
	check := func(want string) {
		t.Helper()
		order, _ := r.choose(9 << 20)
		got := ""
		for _, p := range order {
			got += p.Host
		}
		if got != want {
			t.Fatalf("got %s want %s", got, want)
		}
	}
	check("bac")
	r.Policy.LargeNode = "a"
	check("abc")
	r.Policy.LargeNode = "auto"
	r.stats.health("b", false)
	check("acb")
	r.stats.health("b", true)
	b.meter.qualityAt -= 601
	check("abc")
	b.meter.quality(observation{Error: "timeout"})
	check("abc")
	b.meter.quality(observation{MS: 50})
	check("bac")
	b.Mbps = 89.99
	check("acb")
	for i := int64(0); i <= 2; i++ {
		a.meter.add(time.Now().Unix()-i, 1250000, false)
	}
	check("cba")
}

func TestDownloadPrediction(t *testing.T) {
	p := policy{Traffic: "auto", Threshold: 8, tuning: defaults}
	m := &metrics{}
	m.add(99, 190000, false)
	m.noteTraffic(100, 222, false, false, p)
	if m.hotUntil.Load() != 0 {
		t.Fatal("weak first burst")
	}
	m.add(100, 60000, false)
	m.noteTraffic(100, 222, false, false, p)
	if m.hotUntil.Load() != 105 {
		t.Fatal("missing short hold")
	}
	m.noteTraffic(101, 222, true, false, p)
	m.noteTraffic(102, 222, false, false, p)
	if m.hotUntil.Load() != 161 {
		t.Fatal("confirmed hold shortened")
	}
	m.add(165, 120000, false)
	m.noteTraffic(165, 222, false, false, p)
	if m.hotUntil.Load() != 170 {
		t.Fatal("learned burst ignored")
	}
	m.add(402, 120000, false)
	m.noteTraffic(402, 222, false, false, p)
	if m.hotUntil.Load() != 170 {
		t.Fatal("expired hint used")
	}
	p.Hold = 12
	m.noteTraffic(425, 222, true, false, p)
	if m.hotUntil.Load() != 437 {
		t.Fatal("configured hold ignored")
	}
	p.Traffic = "small"
	m.noteTraffic(490, 222, true, false, p)
	if m.hotUntil.Load() != 437 {
		t.Fatal("fixed small overridden")
	}
}

func TestSideCapacity(t *testing.T) {
	a, b := utilization{Limit: 6}, utilization{Limit: 6}
	if worthwhileSide(a, b, false) {
		t.Fatal("equal idle capacity")
	}
	a.Down = 3
	if !worthwhileSide(a, b, false) {
		t.Fatal("spare bandwidth overlooked")
	}
	b.Limit = 1
	if worthwhileSide(a, b, false) {
		t.Fatal("slow helper")
	}
	b.Busy = true
	if worthwhileSide(a, b, true) {
		t.Fatal("busy parallel helper")
	}
}
func TestWeightedAndPreview(t *testing.T) {
	a, b := &pool{relay: relay{Host: "a", Mbps: 4, tuning: defaults}, meter: &capacity{}}, &pool{relay: relay{Host: "b", Mbps: 16, tuning: defaults}, meter: &capacity{}}
	r := &routeState{stats: &metrics{}, route: route{Policy: policy{Weighted: "weighted", Traffic: "auto", Small: "stable", tuning: defaults}}}
	count := 0
	for i := 0; i < 20; i++ {
		list := []*pool{a, b}
		r.distribute(list, false)
		if list[0] == b {
			count++
		}
	}
	if count != 10 {
		t.Fatal(count)
	}
	r.Policy.SmallNode = "a"
	for i := 0; i < 10; i++ {
		list := []*pool{a, b}
		r.distribute(list, false)
		if list[0] != a {
			t.Fatal("pin")
		}
	}
	now := time.Now()
	f := flow{route: r, connected: 1, node: a, boost: make(chan struct{}, 1), class: classifier{last: now.Add(-500 * time.Millisecond)}}
	f.download.Store(55000)
	f.preview(now)
	if len(f.boost) != 1 || r.stats.hotUntil.Load() <= now.Unix() {
		t.Fatal("preview")
	}
}

func TestSpeedHistory(t *testing.T) {
	const now = 10000000
	b := &capacity{sample: measurement{At: now, Mbps: 100, Estimate: 80}}
	p := &pool{relay: relay{tuning: defaults}, meter: b}
	for _, tc := range []struct{ days, limit int }{{1, 80}, {7, 80}, {18, 61}, {29, 42}, {30, 0}, {90, 0}} {
		u := p.usage(now + int64(tc.days)*speedDay)
		if int(math.Round(u.Limit)) != tc.limit || u.Mbps != 100 {
			t.Fatalf("%d days: %+v", tc.days, u)
		}
	}
	b.peak, b.peakAt = 15, now+30*speedDay
	if u := p.usage(b.peakAt); u.Limit != 15 {
		t.Fatal(u)
	}
	p.Mbps = 7
	if u := p.usage(b.peakAt); u.Limit != 7 {
		t.Fatal(u)
	}
	b.updateMeasurement(20, b.peakAt)
	if b.sample.Estimate != 20 {
		t.Fatal(b.sample)
	}
}

func TestSpeedRetest(t *testing.T) {
	const now = 10000000
	b := &capacity{sample: measurement{At: now - 3600, Mbps: 10}}
	p := &pool{relay: relay{tuning: defaults}, meter: b}
	stats := &metrics{}
	m := &manager{cfg: config{SpeedHours: 6}, pools: []*pool{p}, entries: map[string]mapping{"a": {state: &routeState{stats: stats}}}, flows: map[string]*flow{"idle": {}}}
	for i := int64(0); i < 20; i++ {
		b.observeSpeed(now+i, 2)
	}
	if b.retest || m.measureCandidate(now+20) != nil {
		t.Fatal("low demand alone triggered test")
	}
	b.observeSpeed(now+20, 8)
	for i := int64(21); i < 35; i++ {
		b.observeSpeed(now+i, 2)
	}
	if b.retest {
		t.Fatal("too early")
	}
	b.observeSpeed(now+35, 2)
	if m.measureCandidate(now+35) != p {
		t.Fatal("idle socket blocked retest")
	}
	stats.add(now+35, 16<<10, false)
	if m.measureCandidate(now+35) != nil {
		t.Fatal("busy")
	}
	b.lastTry = now + 35
	if m.measureCandidate(now+50) != nil || m.measureCandidate(now+1835) != p {
		t.Fatal("cooldown")
	}
	b.peak = 10
	b.updateMeasurement(3, now+1835)
	if b.retest || b.sample.Estimate != 3 || b.peak != 0 {
		t.Fatal("drop not applied")
	}
	b.retest = true
	if m.measureCandidate(now+1836) != nil || m.measureCandidate(now+3635) != p {
		t.Fatal("network refresh cooldown")
	}
	m.cfg.SpeedHours = -1
	if m.measureCandidate(now+3635) != nil {
		t.Fatal("disabled")
	}
	m.cfg.SpeedHours = 6
	p.Type = "tcp"
	if m.measureCandidate(now+3635) != nil {
		t.Fatal("external")
	}
	p.Type = ""
	p.Mbps = 1
	if m.measureCandidate(now+3635) != nil {
		t.Fatal("manual")
	}
}
