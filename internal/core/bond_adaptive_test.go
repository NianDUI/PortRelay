package core

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

func TestAdaptiveTrial(t *testing.T) {
	p := policy{Upload: "adaptive", Paths: 3, UploadMin: 1, UploadMax: 3, Traffic: "auto", tuning: defaults}
	lo, hi := p.uploadRange()
	now := time.Now()
	a := uploadTrial{start: now}
	count := lo
	sample := func(bytes, want int, busy bool) {
		t.Helper()
		if a.waiting {
			a.pending = 1
			count = a.step(now, count, lo, hi, count, false)
		}
		a.bytes = bytes
		if busy {
			a.backlog = 5
		}
		now = now.Add(2 * time.Second)
		count = a.step(now, count, lo, hi, count, busy)
		if count != want {
			t.Fatalf("got %d want %d", count, want)
		}
	}
	sample(1000000, 2, true)
	sample(1030000, 1, true)
	sample(1000000, 1, true)
	now = now.Add(12 * time.Second)
	a.start = now
	sample(1000000, 2, true)
	sample(1500000, 3, true)
	sample(1850000, 3, true)
	sample(0, 1, false)
	if p.merge(policy{UploadMin: 4}).validate() == nil {
		t.Fatal("invalid range accepted")
	}
	d := registry{History: []revision{{Profile: profile{Config: config{Policy: p}}}}}
	if d.checkWriterSchema(syncReq{Op: "push", ProfileSchema: uploadSchema}) == nil {
		t.Fatal("legacy overwrite")
	}
}

func TestAdaptiveWindowAndRetry(t *testing.T) {
	now := time.Now()
	l := newLane(nil, bondHello{Host: "a", Mbps: 8}, nil)
	l.credit = 6 * bondBlock
	l.adjustCredit(now, bondBlock)
	if l.credit <= 6*bondBlock {
		t.Fatal("window failed to grow")
	}
	l.timing.Slow = true
	l.adjustCredit(now, bondBlock)
	credit := l.credit
	l.adjustCredit(now, bondBlock)
	if credit >= 6*bondBlock || credit != l.credit {
		t.Fatal("excessive backoff")
	}
	l.progress = now
	l.inFlight = bondBlock
	b := pendingBlock{lane: l, at: now, chunk: chunk{seq: 7, data: make([]byte, bondBlock)}}
	other := newLane(nil, bondHello{Host: "b", Mbps: 5}, nil)
	lanes := map[string]*bondLane{"a": l, "b": other}
	if b.retryHead(lanes, now.Add(time.Second)) || !b.retryHead(lanes, now.Add(2300*time.Millisecond)) || l.inFlight != 0 || b.lane != nil {
		t.Fatal("retry timing")
	}
	b.lane = other
	if b.retryHead(lanes, now.Add(30*time.Second)) {
		t.Fatal("repeated early retransmission")
	}
}

func TestAdaptiveNetworkHistory(t *testing.T) {
	now := time.Now().Unix()
	m := &manager{network: "home", path: t.TempDir() + "/client.json", meters: map[string]*capacity{}, qualityLog: networkLog{}}
	p := &pool{relay: relay{Host: "a", tuning: defaults}, meter: &capacity{}, exitKey: "exit"}
	p.meter.learnExit("exit", exitSpeed{At: now, Up: 8, Down: 10}, now)
	m.noteQuality(p, nil)
	m.network = "away"
	m.restoreQuality()
	if len(m.meters) != 0 {
		t.Fatal("network history leaked")
	}
	m.network = "home"
	m.restoreQuality()
	p.meter = m.meters["a"]
	if u := p.usage(now); u.UploadLimit != 8 || u.Limit != 10 {
		t.Fatal(u)
	}
	p.exitKey = "other"
	if p.usage(now).Exit != nil {
		t.Fatal("wrong exit")
	}
	p.exitKey = "exit"
	if p.usage(now+8*speedDay).Exit != nil {
		t.Fatal("stale sample")
	}
}

func TestDirectRecoveryWorker(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	r := &routeState{route: route{Direct: l.Addr().String()}}
	c := &client{directTimeout: time.Second}
	h := &directHealth{retryAt: time.Now()}
	r.directState.Store(h)
	done := make(chan struct{})
	go func() { defer close(done); c.probeDirect(ctx, r, h, time.Second) }()
	l.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second))
	for range 2 {
		conn, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		var b [1]byte
		conn.SetReadDeadline(time.Now().Add(time.Second))
		if n, _ := conn.Read(b[:]); n != 0 {
			t.Fatal("sent application data")
		}
		conn.Close()
	}
	<-done
	if r.directState.Load() == h {
		t.Fatal("not restored")
	}
}

func TestAdaptiveLegacyProbe(t *testing.T) {
	a, b := net.Pipe()
	go func() { defer b.Close(); var h bondHello; readFrame(b, &h) }()
	v := measureExit(t.Context(), a)
	meter := &capacity{sample: measurement{UploadMbps: 12, UploadAt: time.Now().Unix()}}
	meter.learnExit("old", v, time.Now().Unix())
	p := pool{meter: meter, exitKey: "old", relay: relay{tuning: defaults}}
	if u := p.usage(time.Now().Unix()); !v.Unsupported || u.Penalty != 0 || u.UploadLimit != 12 {
		t.Fatal(v, u)
	}
}

func TestAdaptiveBarrierAck(t *testing.T) {
	for _, original := range []bool{true, false} {
		t.Run(fmt.Sprint(original), func(t *testing.T) {
			t.Parallel()
			left, right := bondPair(t)
			a, first := bondPair(t)
			b, second := bondPair(t)
			r := &routeState{route: route{Policy: policy{UploadPaths: 1}}, stats: &metrics{}}
			f := &flow{route: r}
			s := newBond(t.Context(), left, f)
			defer s.cancel()
			slow := newLane(a, bondHello{Host: "a"}, &capacity{})
			spare := newLane(b, bondHello{Host: "b"}, &capacity{})
			go s.run(slow)
			if _, err := right.Write([]byte{99}); err != nil {
				t.Fatal(err)
			}
			read := func(c net.Conn) {
				var packet [13]byte
				c.SetReadDeadline(time.Now().Add(3500 * time.Millisecond))
				if _, e := io.ReadFull(c, packet[:]); e != nil || binary.BigEndian.Uint64(packet[:]) != 0 || packet[12] != 99 {
					t.Fatal(packet, e)
				}
			}
			read(first)
			select {
			case s.joins <- spare:
			case <-time.After(time.Second):
				t.Fatal("join")
			}
			read(second)
			var ack [12]byte
			binary.BigEndian.PutUint32(ack[8:], bondAck)
			if !original {
				first, second = second, first
			}
			if _, err := first.Write(ack[:]); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(time.Second)
			for {
				f.mu.Lock()
				var total int64
				for _, p := range f.paths {
					total += p.Up
				}
				f.mu.Unlock()
				if total == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("ack lost", total)
				}
				time.Sleep(time.Millisecond)
			}
			if _, err := second.Write(ack[:]); err != nil {
				t.Fatal(err)
			}
			if _, err := right.Write([]byte{100}); err != nil {
				t.Fatal(err)
			}
			var packet [13]byte
			peer := second
			if !original {
				peer = first
			}
			if _, err := io.ReadFull(peer, packet[:]); err != nil || binary.BigEndian.Uint64(packet[:]) != 1 || packet[12] != 100 {
				t.Fatal("bad next sequence", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.paths["a"].Up+f.paths["b"].Up != 1 {
				t.Fatal("duplicate ack")
			}
		})
	}
}

func TestAdaptiveWaitForPayload(t *testing.T) {
	now := time.Now()
	a := uploadTrial{start: now, pending: 4 * bondBlock, bytes: 40000}
	step := func(ms, paths, confirmed, want int) {
		t.Helper()
		if got := a.step(now.Add(time.Duration(ms)*time.Millisecond), paths, 1, 3, confirmed, true); got != want {
			t.Fatalf("at %dms got %d want %d", ms, got, want)
		}
	}
	step(200, 1, 1, 1)
	step(400, 1, 1, 2)
	a.bytes = 900000
	step(2600, 2, 1, 2)
	step(6100, 2, 2, 2)
	if a.waiting || a.bytes != 0 || a.baseline != 100000 {
		t.Fatalf("dial counted in trial: %+v", a)
	}
	step(8000, 2, 2, 2)
	a.bytes = 210000
	a.backlog = 5
	step(8100, 2, 2, 1)
	step(9000, 1, 1, 1)
	a = uploadTrial{start: now, waiting: true, pending: 4 * bondBlock, baseline: 10000}
	step(10000, 2, 1, 1)
	step(10500, 1, 1, 1)
	step(13000, 1, 1, 2)
	a.pending = 0
	step(13200, 2, 1, 1)
}

func TestAdaptiveDeliveredRate(t *testing.T) {
	now := time.Now()
	p := policy{Upload: "adaptive", UploadPaths: 2, Paths: 3, tuning: defaults}
	m := &metrics{}
	l := newLane(nil, bondHello{Host: "slow", Mbps: 20}, nil)
	l.sampleStart = now.Add(-time.Second)
	l.observeUpload(m, now, 65536)
	fast := newLane(nil, bondHello{Host: "fast", Mbps: 3}, nil)
	if uploadLane(map[string]*bondLane{"slow": l, "fast": fast}, bondBlock, p, now, nil, nil) != fast {
		t.Fatal("ignored actual delivery")
	}
	makePool := func(host string, rate float64) *pool {
		return &pool{relay: relay{Host: host, tuning: defaults}, meter: &capacity{sample: measurement{UploadMbps: rate, UploadAt: now.Unix()}}}
	}
	slow, other := makePool("slow", 20), makePool("fast", 3)
	r := &routeState{route: route{Policy: p}, stats: m}
	nodes := []*pool{slow, other}
	if !r.preferUpload(nodes, now, true) || nodes[0] != other {
		t.Fatal("prediction ignored ACKs")
	}
	if !r.preferUpload(nodes, now.Add(time.Minute), true) || nodes[0] != slow {
		t.Fatal("expired ACK used")
	}
}

func TestAdaptivePrimaryAndHelper(t *testing.T) {
	now := time.Now()
	main := newLane(nil, bondHello{Host: "a", Mbps: 1}, nil)
	helper := newLane(nil, bondHello{Host: "b", Mbps: 10}, nil)
	other := newLane(nil, bondHello{Host: "c", Mbps: 12}, nil)
	main.progress, main.uploadAck = now, now
	main.inFlight = bondBlock
	main.timing.uploadMbps = 1
	lanes := map[string]*bondLane{"a": main, "b": helper, "c": other}
	p := policy{Upload: "adaptive", UploadPaths: 2, tuning: defaults}
	if !main.keepUpload(helper, now) {
		t.Fatal("unconfirmed sender displaced primary")
	}
	helper.progress, other.progress = now, now
	helper.inFlight, other.inFlight = bondBlock, bondBlock
	if uploadLane(lanes, bondBlock, p, now, main, nil) != main {
		t.Fatal("helpers displaced primary or queued more probes")
	}
	other.ackBytes = 4 * bondBlock
	other.timing.uploadMbps = 1.6
	if main.keepUpload(other, now) {
		t.Fatal("confirmed faster sender ignored")
	}
	main.preferred = true
	if !main.keepUpload(other, now) {
		t.Fatal("preferred sender displaced")
	}
	main.retryAfter = now.Add(15 * time.Second)
	if main.keepUpload(other, now) || uploadLane(lanes, bondBlock, p, now, main, nil) == main {
		t.Fatal("isolated primary still active")
	}
	if got := uploadLane(map[string]*bondLane{"a": main}, 1, p, now, main, nil); got != main {
		t.Fatal("last path blocked")
	}
}

func TestAdaptiveMigrateBounded(t *testing.T) {
	now := time.Now()
	a, b := newLane(nil, bondHello{Host: "a"}, nil), newLane(nil, bondHello{Host: "b"}, nil)
	blocks := map[uint64]*pendingBlock{}
	for seq := uint64(0); seq < 7; seq++ {
		l := a
		if seq == 2 {
			l = b
		}
		blocks[seq] = &pendingBlock{chunk: chunk{seq, []byte{42}}, lane: l, at: now.Add(-3 * time.Second)}
		l.inFlight++
	}
	a.progress = now.Add(-3 * time.Second)
	b.progress = now
	trial := uploadTrial{waiting: true, pending: 7, baseline: 20}
	if !blocks[0].retryHead(map[string]*bondLane{"a": a, "b": b}, now) {
		t.Fatal("no alternate")
	}
	if trial.isolate(blocks, 0, 7, a, now) != 4 || a.inFlight != 2 || b.inFlight != 1 || blocks[2].lane != b || blocks[5].lane != a {
		t.Fatal("incorrect migration bound or credits")
	}
	if trial.waiting || trial.pending != 7 || trial.baseline != 0 || !trial.hold.After(now) {
		t.Fatal("isolation reset outstanding bytes or retried too early")
	}
	if blocks[1].original != a || blocks[1].migrate(a) {
		t.Fatal("same block migrated twice")
	}
}

func TestAdaptiveMigrateACKOrder(t *testing.T) {
	left, right := bondPair(t)
	a, first := bondPair(t)
	b, second := bondPair(t)
	f := &flow{route: &routeState{route: route{Policy: policy{Upload: "adaptive", Paths: 2, UploadMax: 2, tuning: defaults}}, stats: &metrics{}}}
	s := newBond(t.Context(), left, f)
	defer s.cancel()
	go s.run(newLane(a, bondHello{Host: "a"}, &capacity{}))
	read := func(c net.Conn, seq int) {
		var packet [13]byte
		c.SetReadDeadline(time.Now().Add(3500 * time.Millisecond))
		if _, err := io.ReadFull(c, packet[:]); err != nil || binary.BigEndian.Uint64(packet[:]) != uint64(seq) || packet[12] != byte(seq) {
			t.Fatal("sequence", seq, err, packet)
		}
	}
	for i := 0; i < 4; i++ {
		if _, err := right.Write([]byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
		read(first, i)
	}
	select {
	case s.joins <- newLane(b, bondHello{Host: "b"}, &capacity{}):
	case <-time.After(time.Second):
		t.Fatal("join")
	}
	for i := 0; i < 4; i++ {
		read(second, i)
	}
	for i := 3; i >= 0; i-- {
		var ack [12]byte
		binary.BigEndian.PutUint64(ack[:], uint64(i))
		binary.BigEndian.PutUint32(ack[8:], bondAck)
		for _, c := range []net.Conn{first, second} {
			if _, err := c.Write(ack[:]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := right.Write([]byte{4}); err != nil {
		t.Fatal(err)
	}
	read(second, 4)
	until := time.Now().Add(time.Second)
	for {
		f.mu.Lock()
		var total int64
		for _, path := range f.paths {
			total += path.Up
		}
		f.mu.Unlock()
		if total == 4 {
			return
		}
		if time.Now().After(until) {
			t.Fatal("incorrect ACK total", total)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestPrimaryStandbyTrial(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name                string
		delivered           int64
		bytes, proven, want int
	}{
		{"gain", 2 << 20, 111000, 2, 2}, {"no-gain", 2 << 20, 109000, 2, 1}, {"only-primary", 2 << 20, 180000, 1, 1}, {"short", 1000000, 180000, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := uploadTrial{start: now, pending: 6 * bondBlock, delivered: tc.delivered, bytes: 100000, backlog: 6}
			if a.demand(1, 3) != 2 || a.demand(1, 1) != 1 {
				t.Fatal("standby count")
			}
			if n := a.primaryStep(now.Add(time.Second), 1, 3, 1, true); n != 1 {
				t.Fatal("early expansion")
			}
			n := a.primaryStep(now.Add(2*time.Second), 1, 3, 1, true)
			if tc.delivered < 1<<20 {
				if n != 1 {
					t.Fatal("short transfer split")
				}
				return
			}
			if n != 2 || a.baseline != 50000 {
				t.Fatal("missing baseline", n, a)
			}
			a.backlog, a.bytes = 6, tc.bytes
			n = a.primaryStep(now.Add(4*time.Second), n, 3, tc.proven, true)
			if n != tc.want || a.baseline != 0 || !a.hold.After(now.Add(4*time.Second)) {
				t.Fatal("bad decision", n, a)
			}
			a.pending = 0
			a.primaryStep(now.Add(5*time.Second), n, 3, 0, false)
			if a.primaryStep(now.Add(11*time.Second), n, 3, 0, false) != 1 || a.delivered != 0 || a.demand(1, 3) != 1 {
				t.Fatal("idle path not released")
			}
		})
	}
}

func TestPrimaryStandbyTakeover(t *testing.T) {
	left, right := bondPair(t)
	a, main := bondPair(t)
	b, standby := bondPair(t)
	f := &flow{route: &routeState{route: route{Policy: policy{Upload: "adaptive", Paths: 3, UploadMax: 3, tuning: defaults}}, stats: &metrics{}}}
	s := newBond(t.Context(), left, f)
	defer s.cancel()
	go s.run(newLane(a, bondHello{Host: "main", Mbps: 1}, &capacity{}))
	data := make([]byte, 4*bondBlock)
	if _, err := right.Write(data); err != nil {
		t.Fatal(err)
	}
	select {
	case n := <-s.demand:
		if n != 2 {
			t.Fatal(n)
		}
	case <-time.After(time.Second):
		t.Fatal("no hot standby requested")
	}
	select {
	case s.joins <- newLane(b, bondHello{Host: "fast", Mbps: 100}, &capacity{}):
	case <-time.After(time.Second):
		t.Fatal("join")
	}
	standby.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	var hdr [12]byte
	if n, err := standby.Read(hdr[:]); n != 0 || err == nil {
		t.Fatal("standby sent data before failure")
	}
	main.Close()
	standby.SetReadDeadline(time.Now().Add(time.Second))
	for seq, received := uint64(0), 0; received < len(data); seq++ {
		if _, err := io.ReadFull(standby, hdr[:]); err != nil {
			t.Fatal(err)
		}
		size := int(binary.BigEndian.Uint32(hdr[8:]))
		if size == 0 || size > bondBlock || binary.BigEndian.Uint64(hdr[:]) != seq {
			t.Fatal("bad takeover", seq, size)
		}
		if _, err := io.CopyN(io.Discard, standby, int64(size)); err != nil {
			t.Fatal(err)
		}
		received += size
		binary.BigEndian.PutUint32(hdr[8:], bondAck)
		if _, err := standby.Write(hdr[:]); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPrimaryBoundedTrial(t *testing.T) {
	now := time.Now()
	main := newLane(nil, bondHello{Host: "main", Mbps: 1}, nil)
	helper := newLane(nil, bondHello{Host: "helper", Mbps: 20}, nil)
	third := newLane(nil, bondHello{Host: "other", Mbps: 50}, nil)
	lanes := map[string]*bondLane{"main": main, "helper": helper}
	a := uploadTrial{baseline: 100000, delivered: 2 << 20}
	p := policy{Upload: "adaptive", UploadPaths: 2, tuning: defaults}
	pick := func() *bondLane { return uploadLane(lanes, bondBlock, p, now, main, &a) }
	if a.demand(2, 3) != 2 || pick() != main {
		t.Fatal("trial displaced primary")
	}
	main.credit, main.inFlight, main.progress = bondBlock, bondBlock, now
	if pick() != helper || a.helper != helper {
		t.Fatal("missing trial")
	}
	lanes["other"] = third
	helper.windowBytes = 110000
	if pick() != nil {
		t.Fatal("trial exceeded budget or used third sender")
	}
	main.inFlight = 0
	if pick() != main {
		t.Fatal("primary did not continue")
	}
	main.inFlight = bondBlock
	main.progress = now.Add(-4 * time.Second)
	if pick() != third {
		t.Fatal("trial prevented recovery")
	}
}

func TestPrimarySlowButAdvancing(t *testing.T) {
	now := time.Now()
	a := newLane(nil, bondHello{Host: "a", Mbps: 1}, nil)
	b := newLane(nil, bondHello{Host: "b", Mbps: 30}, nil)
	a.inFlight = bondBlock
	a.progress = now.Add(-1500 * time.Millisecond)
	a.timing.Slow = true
	a.timing.LastAck = a.progress.Unix()
	lanes := map[string]*bondLane{"a": a, "b": b}
	pick := func() *bondLane {
		return uploadLane(lanes, bondBlock, policy{Upload: "adaptive", UploadPaths: 1}, now, a, nil)
	}
	if pick() != a {
		t.Fatal("RTT alone displaced advancing primary")
	}
	a.retryAfter = now.Add(time.Second)
	if pick() != b {
		t.Fatal("retry penalty ignored")
	}
	a.retryAfter = time.Time{}
	b.preferred = true
	if pick() != b {
		t.Fatal("manual preference ignored")
	}
	b.preferred = false
	now = now.Add(time.Second)
	if pick() != b {
		t.Fatal("standby ignored after ACK timeout")
	}
}
