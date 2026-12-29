//go:build (linux && !android) || hoptest

package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"portrelay/internal/linkcc/bbr"
)

func TestHopSelection(t *testing.T) {
	r := [3]hopResult{{100, .15, 50 * time.Millisecond}, {100, 0, 200 * time.Millisecond}, {110, 0, 30 * time.Millisecond}}
	if chooseHop(0, r) != hopBBR {
		t.Fatal("loss and RTT ignored")
	}
	r[2] = hopResult{105, 0, 200 * time.Millisecond}
	if chooseHop(1, r) != hopQUIC {
		t.Fatal("flapping")
	}
	if chooseHop(2, [3]hopResult{}) != hopTCP {
		t.Fatal("no fallback")
	}
}

func TestHopTransports(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	dir := t.TempDir()
	for _, path := range []string{dir, filepath.Join(dir, "link")} {
		keys := filepath.Join(path, "keys")
		if err := os.MkdirAll(keys, 0700); err != nil {
			t.Fatal(err)
		}
		for _, role := range []string{"server", "client"} {
			if err := createIdentity(keys, role); err != nil {
				t.Fatal(err)
			}
		}
	}
	sc, _ := identity(dir, "server")
	cc, _ := identity(dir, "client")
	linkCred, _ := identity(filepath.Join(dir, "link"), "client")
	linkCred.NextProtos = []string{hopALPN}
	listen := func() net.Listener {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		return ln
	}
	accept := func(l net.Listener, handle func(net.Conn)) {
		go func() {
			for {
				c, e := l.Accept()
				if e != nil {
					return
				}
				go func() { defer c.Close(); handle(c) }()
			}
		}()
	}
	exit, entry, echo := listen(), listen(), listen()
	target := exit.Addr().String()
	var calls atomic.Int64
	accept(echo, func(c net.Conn) { calls.Add(1); io.Copy(c, c) })
	udpCtx, cancelUDP := context.WithCancel(ctx)
	defer cancelUDP()
	setupHop(udpCtx, dir, config{BondExit: true}, sc, nil, []string{target})
	var capture atomic.Bool
	first := make(chan net.Conn, 1)
	accept(exit, func(c net.Conn) {
		if capture.CompareAndSwap(true, false) {
			first <- c
		}
		serveBond(c, sc, map[string]string{"echo": echo.Addr().String()})
	})
	accept(entry, func(c net.Conn) { serve(c, sc, map[string]string{bondRoute: target}) })
	h := &hopLink{target: target, tls: linkCred, ctx: ctx, next: time.Now().Add(time.Hour), slots: make(chan struct{}, 8)}
	relayHop.Store(h)
	defer relayHop.Store(nil)
	for _, mode := range []int{hopTCP, hopQUIC, hopBBR} {
		result, err := h.sample(ctx, mode)
		if err != nil || result.rate <= 0 {
			t.Fatalf("%d: %+v %v", mode, result, err)
		}
	}
	wrong := cc.Clone()
	wrong.NextProtos = []string{hopALPN}
	invalid := &hopLink{target: target, tls: wrong}
	if _, err := invalid.sample(ctx, hopTCP); err == nil {
		t.Fatal("client cert accepted as hop")
	}
	for i, mode := range []int{hopTCP, hopQUIC, hopBBR, hopTCP, hopBBR} {
		t.Run([]string{"tcp", "quic", "bbr", "legacy", "udp-unavailable"}[i], func(t *testing.T) {
			h.mu.Lock()
			h.mode = mode
			h.backoff = time.Time{}
			if i == 4 {
				cancelUDP()
				h.tls = linkCred
			}
			if i == 3 {
				h.tls = wrong
			}
			h.mu.Unlock()
			if i == 0 {
				capture.Store(true)
			}
			cl := &client{cfg: cc, dialer: net.Dialer{Timeout: 5 * time.Second}, endpoints: []string{entry.Addr().String()}}
			p := &pool{relay: relay{Host: "local"}, client: &client{lease: &lease{ctx: ctx, selected: cl}}, meter: &capacity{}}
			lane, err := p.dialBond(ctx, cc.RootCAs, bondHello{ID: string(bytes.Repeat([]byte{byte('a' + i)}, 64)), Route: "echo"})
			if err != nil {
				t.Fatal(err)
			}
			left, right := bondPair(t)
			defer right.Close()
			right.SetDeadline(time.Now().Add(6 * time.Second))
			s := newBond(ctx, left, nil)
			defer s.cancel()
			go s.run(lane)
			data := make([]byte, 1<<20)
			rand.Read(data)
			if i == 0 {
				select {
				case c := <-first:
					c.Close()
				case <-ctx.Done():
					t.Fatal("missing primary")
				}
			}
			go right.Write(data)
			buf := make([]byte, len(data))
			if _, err = io.ReadFull(right, buf); err != nil || !bytes.Equal(buf, data) {
				t.Fatal("bad stream", err)
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if i == 4 {
				if h.mode != hopTCP {
					t.Fatal("UDP loss did not fall back")
				}
			} else if h.mode != mode || (i == 3) != time.Now().Before(h.backoff) {
				t.Fatal("unexpected fallback", h.mode)
			}
		})
	}
	if calls.Load() != 5 {
		t.Fatal("duplicate connection", calls.Load())
	}
}

func TestHopBacklogAddsTCP(t *testing.T) {
	input, writer := bondPair(t)
	output, reader := bondPair(t)
	tx := newBond(t.Context(), input, nil)
	tx.hop = func(int, time.Duration, error) {}
	defer tx.cancel()
	rx := newBond(t.Context(), output, nil)
	defer rx.cancel()
	primary, gate := bondPair(t)
	release, peer := bondPair(t)
	a := newLane(primary, bondHello{Host: "primary"}, nil)
	a.credit = 6 * bondBlock
	go rx.run(newLane(peer, bondHello{Host: "primary"}, nil))
	go tx.run(a)
	payload := make([]byte, 512<<10)
	rand.Read(payload)
	go writer.Write(payload)
	select {
	case demand := <-tx.demand:
		if demand != 2 {
			t.Fatal("expected expansion, got", demand)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("backlog did not expand")
	}
	// The primary is still alive but has not been acknowledged. Make the
	// helper deliver at least one record before releasing the slow path.
	second, observe := bondPair(t)
	pass, other := bondPair(t)
	join := func(s *bondSession, c net.Conn) {
		select {
		case s.joins <- newLane(c, bondHello{Host: "helper"}, nil):
		case <-time.After(time.Second):
			t.Fatal("join timeout")
		}
	}
	join(rx, other)
	join(tx, second)
	observe.SetReadDeadline(time.Now().Add(time.Second))
	b := make([]byte, 13)
	if _, err := io.ReadFull(observe, b); err != nil {
		t.Fatal("helper did not carry payload", err)
	}
	observe.SetReadDeadline(time.Time{})
	if _, err := pass.Write(b); err != nil {
		t.Fatal(err)
	}
	go bridge(observe, pass)
	go bridge(gate, release)
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(reader, got); err != nil || !bytes.Equal(got, payload) {
		t.Fatal("reassembly failed", err)
	}
}

func TestHopRecoveryPolicy(t *testing.T) {
	h := &hopLink{ctx: t.Context(), mode: hopBBR, next: time.Now().Add(time.Hour)}
	h.failed(hopBBR, 0, io.ErrUnexpectedEOF, false)
	if h.mode != hopBBR || time.Until(h.next) > time.Minute {
		t.Fatal("one reset disabled BBR or delayed retry")
	}
	h.failed(hopBBR, 0, io.ErrUnexpectedEOF, false)
	if h.mode != hopTCP || time.Until(h.next) > 30*time.Second || time.Until(h.next) < 29*time.Second {
		t.Fatal("repeated failure did not schedule recovery")
	}
	h.results[hopTCP].rate = 100
	h.results[hopBBR].rate = 240
	h.selectLocked(time.Now())
	h.failed(hopBBR, 0, io.ErrUnexpectedEOF, true)
	if h.mode != hopBBR {
		t.Fatal("stale failure overrode recovery")
	}
	h.observe(hopBBR, 200)
	if h.failures != 0 {
		t.Fatal("business recovery not recorded")
	}
	h.observe(hopTCP, 140)
	for i := 0; i < 12; i++ {
		h.observe(hopBBR, 10)
	}
	if h.mode != hopTCP {
		t.Fatal("poor business rate ignored")
	}
	h.selectLocked(time.Now().Add(6 * time.Minute))
	if h.mode != hopBBR {
		t.Fatal("stale rate still applied")
	}
	h.results[hopBBR].rate = 0
	h.selectLocked(time.Now())
	if h.mode != hopTCP {
		t.Fatal("failed probe resurrected")
	}
}

func TestHopDelayedBarrier(t *testing.T) {
	now := time.Now()
	l := &bondLane{progress: now, rtt: 100 * time.Millisecond}
	p := pendingBlock{at: now.Add(-5 * time.Second), lane: l}
	if p.expired(now) {
		t.Fatal("dropped progressing lane")
	}
	if !p.expired(now.Add(5 * time.Second)) {
		t.Fatal("stalled lane retained")
	}
	l.progress = now.Add(6 * time.Second)
	if !p.expired(l.progress) {
		t.Fatal("unbounded barrier")
	}
}

func TestHopIdleAndTemporaryStall(t *testing.T) {
	local, w := bondPair(t)
	sender, peer := bondPair(t)
	s := newBond(t.Context(), local, nil)
	defer s.cancel()
	var failed atomic.Bool
	s.hop = func(_ int, _ time.Duration, err error) {
		if err != nil {
			failed.Store(true)
		}
	}
	go s.run(newLane(sender, bondHello{Host: "primary"}, nil))
	select {
	case <-s.demand:
		t.Fatal("idle link requested repair")
	case <-time.After(2200 * time.Millisecond):
	}
	if _, err := w.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-s.demand:
		if v != 1 {
			t.Fatal(v)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no local repair")
	}
	if failed.Load() {
		t.Fatal("soft stall counted as failure")
	}
	peer.Close()
	select {
	case <-s.ctx.Done():
	case <-time.After(300 * time.Millisecond):
	}
	if !failed.Load() {
		t.Fatal("active reset not reported")
	}
}

func TestHopTCPFailureDuringRecovery(t *testing.T) {
	h := &hopLink{ctx: t.Context(), mode: hopTCP, failures: 3, next: time.Now().Add(5 * time.Second)}
	h.failed(hopTCP, 0, io.EOF, true)
	if time.Until(h.next) > 6*time.Second || h.revision != 0 {
		t.Fatal("TCP failure postponed recovery")
	}
	h.testing = true
	next := h.next
	for i := 0; i < 4; i++ {
		h.failed(hopTCP, 0, io.EOF, true)
	}
	if h.revision != 0 || h.next != next {
		t.Fatal("running QUIC probe invalidated")
	}
	h.results[hopBBR].rate = 123456
	h.selectLocked(time.Now())
	if h.mode != hopBBR {
		t.Fatal("working QUIC unavailable")
	}
}

func TestHopBBRLossAndRecovery(t *testing.T) {
	cc := &hopBBRStats{CongestionControlEx: bbr.NewBbrSender(bbr.DefaultClock{}, 1200, bbr.ProfileStandard)}
	cc.OnCongestionEvent(1, 1200, 2400)
	cc.OnCongestionEvent(2, 1200, 1200)
	if cc.lost.Load() != 2 {
		t.Fatal("custom sender losses not counted")
	}
	now := time.Now()
	h := &hopLink{ctx: t.Context(), mode: hopBBR}
	h.results[hopQUIC].rate = 180
	h.results[hopBBR].rate = 250
	h.failed(hopBBR, 0, io.EOF, true)
	h.selectLocked(now.Add(time.Second))
	if h.mode != hopQUIC {
		t.Fatal("recent failure ignored")
	}
	h.selectLocked(now.Add(6 * time.Minute))
	if h.mode != hopBBR {
		t.Fatal("timed penalty blocked recovery")
	}
	h.observe(hopBBR, 250)
	if !h.failedAt[hopBBR].IsZero() {
		t.Fatal("confirmed recovery ignored")
	}
}
