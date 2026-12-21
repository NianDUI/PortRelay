package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func bondPair(t *testing.T) (net.Conn, net.Conn) {
	l, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	a, e := net.Dial("tcp", l.Addr().String())
	if e != nil {
		t.Fatal(e)
	}
	b, e := l.Accept()
	if e != nil {
		t.Fatal(e)
	}
	for _, c := range []net.Conn{a, b} {
		c.SetDeadline(time.Now().Add(10 * time.Second))
		t.Cleanup(func() { c.Close() })
	}
	return a, b
}
func TestBondAckHeadroom(t *testing.T) {
	l := newLane(nil, bondHello{}, &capacity{})
	for i := range bondWindow {
		l.out <- chunk{seq: uint64(i), data: []byte{1}}
	}
	if !laneFull(l) {
		t.Fatal("data can consume ACK reserve")
	}
	for i := range bondWindow + bondAckGroup - 1 {
		select {
		case l.out <- chunk{seq: uint64(i)}:
		default:
			t.Fatalf("surviving lane ran out of ACK space at block %d", i)
		}
	}
}

func TestBondFailover(t *testing.T) { runBondFailover(t, false) }

func TestBondSoak(t *testing.T) {
	if os.Getenv("PORTRELAY_BOND_SOAK") != "1" {
		t.Skip("set PORTRELAY_BOND_SOAK=1 for two-minute transfer")
	}
	runBondFailover(t, true)
}

func runBondFailover(t *testing.T, soak bool) {
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys")
	os.Mkdir(keys, 0700)
	for _, role := range []string{"server", "client"} {
		if err := createIdentity(keys, role); err != nil {
			t.Fatal(err)
		}
	}
	sc, _ := identity(dir, "server")
	cc, _ := identity(dir, "client")
	target, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer target.Close()
	var accepted = make(chan struct{}, 10)
	go func() {
		for {
			c, err := target.Accept()
			if err != nil {
				return
			}
			accepted <- struct{}{}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	dial := func(host string, join bool) *bondLane {
		x, y := bondPair(t)
		go serveBond(x, sc, map[string]string{"test": target.Addr().String()})
		if soak {
			deadline := time.Now().Add(3 * time.Minute)
			x.SetDeadline(deadline)
			y.SetDeadline(deadline)
		}
		c := tls.Client(y, cc)
		h := bondHello{ID: string(bytes.Repeat([]byte("a"), 64)), Host: host, Join: join, Route: "test", Mbps: 8}
		var ok bool
		if sendFrame(c, h) != nil || readFrame(c, &ok) != nil || !ok {
			t.Fatal("no handshake")
		}
		return newLane(c, h, &capacity{})
	}
	a := dial("a", false)
	b := dial("b", true)
	left, right := bondPair(t)
	f := &flow{}
	s := newBond(context.Background(), left, f)
	defer s.cancel()
	go func() { defer left.Close(); s.run(a) }()
	s.joins <- b
	var transferred int64
	if soak {
		deadline := time.Now().Add(3 * time.Minute)
		left.SetDeadline(deadline)
		right.SetDeadline(deadline)
		block := make([]byte, 512<<10)
		echo := make([]byte, len(block))
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for i := 1; i <= 480; i++ {
			<-ticker.C
			rand.Read(block)
			if _, err := right.Write(block); err != nil {
				t.Fatal(i, err)
			}
			if i%40 == 0 {
				host := a.host
				a.Close()
				a = b
				b = dial(host, true)
				select {
				case s.joins <- b:
				case <-s.ctx.Done():
					t.Fatal("session closed", i)
				case <-time.After(5 * time.Second):
					t.Fatal("join stalled", i)
				}
			}
			if _, err := io.ReadFull(right, echo); err != nil || !bytes.Equal(echo, block) {
				t.Fatal("incorrect echo", i, err)
			}
			transferred += int64(len(block))
		}
		t.Log("completed 12 alternating lane replacements", transferred)
	}
	payload := make([]byte, 6<<20)
	rand.Read(payload)
	go func() { right.Write(payload); right.(*net.TCPConn).CloseWrite() }()
	head := make([]byte, 256<<10)
	if _, err := io.ReadFull(right, head); err != nil {
		t.Fatal(err)
	}
	a.Close()
	rest, err := io.ReadAll(right)
	if err != nil || !bytes.Equal(append(head, rest...), payload) {
		t.Fatal(len(rest), err)
	}
	if len(accepted) != 1 {
		t.Fatal("target reopened")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.paths["a"].Down == 0 || f.paths["b"].Down == 0 || f.paths["a"].Down+f.paths["b"].Down != transferred+int64(len(payload)) {
		t.Fatal(f.paths)
	}
	t.Log(f.paths["a"].Down, f.paths["b"].Down)
}

// A connection in preparation may be consumed by one concurrent session only.
func TestBondWarmHandoff(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	w := &warmLane{filling: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := w.take(ctx); err != context.Canceled {
		t.Fatalf("cancel: %v", err)
	}
	got := make(chan net.Conn, 8)
	for i := 0; i < 8; i++ {
		go func() { c, _ := w.take(context.Background()); got <- c }()
	}
	w.Lock()
	w.conn = a
	w.until = time.Now().Add(time.Second)
	close(w.filling)
	w.filling = nil
	w.Unlock()
	hits := 0
	for i := 0; i < 8; i++ {
		select {
		case c := <-got:
			if c == a {
				hits++
			}
		case <-time.After(time.Second):
			t.Fatal("waiter stuck")
		}
	}
	if hits != 1 {
		t.Fatalf("handoff count %d", hits)
	}
	w.discard(a)
	if err := a.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	w.conn = b
	w.until = time.Now().Add(-time.Second)
	if c, _ := w.take(context.Background()); c != nil {
		t.Fatal("expired path reused")
	}
}

func TestBondEarlyAck(t *testing.T) {
	left, right := bondPair(t)
	a, b := bondPair(t)
	s := newBond(context.Background(), left, nil)
	defer s.cancel()
	go s.run(newLane(a, bondHello{Host: "a"}, nil))
	// Leave position zero missing. The receiver can confirm chunks already
	// held in its window, but must retain the delivery barriers and FIN.
	for _, i := range []uint64{1, bondAckGroup, 2, 3} {
		if _, err := b.Write((chunk{seq: i, data: []byte{byte(i)}}).packet(nil)); err != nil {
			t.Fatal(err)
		}
	}
	check := func(i uint64) {
		t.Helper()
		var h [12]byte
		if _, err := io.ReadFull(b, h[:]); err != nil {
			t.Fatal(err)
		}
		if binary.BigEndian.Uint64(h[:]) != i || binary.BigEndian.Uint32(h[8:]) != bondAck {
			t.Fatal(h)
		}
	}
	check(1)
	check(2)
	check(3)
	if _, err := b.Write((chunk{seq: 0, data: []byte{0}}).packet(nil)); err != nil {
		t.Fatal(err)
	}
	check(0)
	data := make([]byte, 4)
	if _, err := io.ReadFull(right, data); err != nil || !bytes.Equal(data, []byte{0, 1, 2, 3}) {
		t.Fatal(err, data)
	}
	for i := uint64(4); i < bondAckGroup; i++ {
		if _, err := b.Write((chunk{seq: i, data: []byte{byte(i)}}).packet(nil)); err != nil {
			t.Fatal(err)
		}
		check(i)
	}
	check(bondAckGroup)
}

// If the receiver is waiting for block zero, later ACKs may be outstanding
// when the first lane dies. The surviving lane must be able to fill the gap.
func TestBondResendAtCapacity(t *testing.T) {
	left, right := net.Pipe()
	a, first := net.Pipe()
	b, second := net.Pipe()
	for _, c := range []net.Conn{left, right, a, first, b, second} {
		c.SetDeadline(time.Now().Add(3 * time.Second))
		t.Cleanup(func() { c.Close() })
	}
	s := newBond(t.Context(), left, nil)
	defer s.cancel()
	slow := newLane(a, bondHello{Host: "slow", Mbps: .1}, nil)
	spare := newLane(b, bondHello{Host: "spare", Mbps: .8}, nil)
	spare.rtt = time.Millisecond
	go s.run(slow)
	read := func(c net.Conn, seq uint64) {
		t.Helper()
		packet := make([]byte, 12+bondBlock)
		if _, e := io.ReadFull(c, packet); e != nil {
			t.Fatalf("block %d: %v", seq, e)
		}
		if binary.BigEndian.Uint64(packet) != seq || !bytes.Equal(packet[12:], bytes.Repeat([]byte{byte(seq)}, bondBlock)) {
			t.Fatalf("wrong payload for %d", seq)
		}
	}
	send := func(i uint64) {
		t.Helper()
		if _, e := right.Write(bytes.Repeat([]byte{byte(i)}, bondBlock)); e != nil {
			t.Fatal(e)
		}
	}
	send(0)
	read(first, 0)
	select {
	case s.joins <- spare:
	case <-time.After(time.Second):
		t.Fatal("join failed")
	}
	for i := uint64(1); i <= 4; i++ {
		send(i)
		read(second, i)
	}
	first.Close()
	second.SetReadDeadline(time.Now().Add(time.Second))
	read(second, 0)
}
