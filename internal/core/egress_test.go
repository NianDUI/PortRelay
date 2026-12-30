package core

import (
	"bytes"
	"io"
	"testing"
	"time"
)

func TestEgressLearning(t *testing.T) {
	start := time.Unix(1000, 0)
	var w egressWindow
	for i := range 13 {
		now := start.Add(time.Duration(i) * egressTick)
		w.add(now, 25000, true)
		w.add(now, 100000, false)
	}
	now := start.Add(3 * time.Second)
	v := w.view(now, 0)
	if v.Total != 4 || v.Forecast != 4 || v.Reserve < .95 || v.Reserve > .97 {
		t.Fatalf("aggregate load %+v", v)
	}
	if v.factor(true) >= v.factor(false) || v.factor(false) >= 1 {
		t.Fatal("expected direction-aware penalty")
	}
	w.add(now, 100000, true)
	spike := w.view(now, 0)
	if spike.Forecast <= spike.up+spike.down || spike.Reserve <= v.Reserve || spike.Reserve > 2.2 {
		t.Fatal(spike)
	}
	idle := w.view(now.Add(time.Second), 0)
	if idle.Reserve != 0 || idle.Total != 4 || idle.factor(false) != 1 {
		t.Fatal(idle)
	}
	if w.view(now.Add(11*time.Minute), 0).Total != 0 {
		t.Fatal("stale bandwidth")
	}
	var burst egressWindow
	burst.add(now, 1<<20, false)
	burst.add(now.Add(time.Second), 1000, true)
	if v := burst.view(now.Add(time.Second), 0); v.Total != 0 || v.Reserve != 0 {
		t.Fatal("one burst or control traffic treated as saturation")
	}
}

func TestEgressSharedBudget(t *testing.T) {
	now := time.Unix(1000, 0)
	lane := func(host, owner string) *bondLane {
		l := newLane(nil, bondHello{Host: host, Mbps: 4, Bulk: true}, nil)
		t.Cleanup(bindEgress(l, owner, bondHello{Egress: 4}))
		l.sent = 4
		return l
	}
	a, b, c, other := lane("node", t.Name()), lane("node", t.Name()), lane("other", t.Name()), lane("node", t.Name()+"2")
	if a.node != b.node || a.node == c.node || a.node == other.node {
		t.Fatal("node or certificate boundary")
	}
	a.node.record(now, 100000, true)
	a.node.record(now, 350000, false)
	a.pace(now, bondBlock)
	b.pace(now, bondBlock)
	if !a.ready.After(now) || b.ready.Sub(now) < 2*a.ready.Sub(now) {
		t.Fatal("streams exceeded shared budget", a.ready, b.ready)
	}
	if other.direction(now, false) != 1 || b.direction(now, false) >= 1 {
		t.Fatal("wrong pressure scope")
	}
	b.ready = time.Time{}
	b.pace(now.Add(time.Second), bondBlock)
	if !b.ready.IsZero() {
		t.Fatal("idle budget not released")
	}
}

func TestEgressDirection(t *testing.T) {
	now := time.Now()
	a, b := newLane(nil, bondHello{Host: "a", Mbps: 4, Bulk: true}, &capacity{}), newLane(nil, bondHello{Host: "b", Mbps: 4, Bulk: true}, &capacity{})
	a.node, b.node = &exitEgress{}, &exitEgress{}
	a.hint, b.hint = 4, 4
	a.node.record(now, 200000, true)
	b.meter.outbound.add(now, 300000, false)
	lanes := map[string]*bondLane{"a": a, "b": b}
	if bulkLane(lanes, bondBlock) != b {
		t.Fatal("download should avoid upload")
	}
	a.finish, b.finish = 0, 0
	p := policy{Upload: "adaptive", UploadPaths: 2, tuning: defaults}
	if uploadLane(lanes, bondBlock, p, now, nil, nil) != a {
		t.Fatal("upload should avoid download")
	}
	b.preferred = true
	if uploadLane(lanes, bondBlock, policy{Upload: "adaptive", UploadPaths: 1, tuning: defaults}, now, nil, nil) != b {
		t.Fatal("manual preference lost")
	}
}

func TestEgressPacedFullDuplex(t *testing.T) {
	a, b := bondPair(t)
	c, d := bondPair(t)
	x, y := bondPair(t)
	tx, rx := newBond(t.Context(), a, nil), newBond(t.Context(), d, nil)
	defer tx.cancel()
	defer rx.cancel()
	lane := newLane(x, bondHello{Host: "test"}, nil)
	lane.node = &exitEgress{}
	lane.hint = 4
	now := time.Now()
	lane.node.record(now, 120000, true)
	lane.node.record(now, 400000, false)
	go tx.run(lane)
	go rx.run(newLane(y, bondHello{Host: "test"}, nil))
	payload := bytes.Repeat([]byte("test"), 65536)
	go b.Write(payload)
	go c.Write(payload)
	for _, src := range []io.Reader{b, c} {
		data := make([]byte, len(payload))
		if _, err := io.ReadFull(src, data); err != nil || !bytes.Equal(data, payload) {
			t.Fatal("data loss or ACK stall", err)
		}
	}
	if time.Since(now) < 200*time.Millisecond {
		t.Fatal("download was not paced")
	}
}
