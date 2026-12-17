package main

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

// 直连失败时没有中转可用。目标恢复后，冷却期内仍跳过直连，期满后应恢复。
func TestDirectRetry(t *testing.T) {
	listen := func() net.Listener {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		return l
	}
	target := listen()
	entry := listen()
	cl := client{directTimeout: time.Second, retryAfter: time.Minute}
	r := &routeState{route: route{Name: "test", Direct: target.Addr().String()}}
	request := func(want string) {
		local, err := net.Dial("tcp", entry.Addr().String())
		if err != nil {
			t.Fatal(err)
		}

		local.SetDeadline(time.Now().Add(2 * time.Second))
		inbound, err := entry.Accept()
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		defer func() { local.Close(); <-done }()
		go func() { defer close(done); defer inbound.Close(); cl.forward(context.Background(), inbound, r) }()
		data, err := io.ReadAll(local)
		if err != nil || string(data) != want {
			t.Fatalf("got %q, %v, want %q", data, err, want)
		}
	}
	go func() {
		for {
			conn, err := target.Accept()
			if err != nil {
				return
			}
			conn.Write([]byte("direct"))
			conn.Close()
		}
	}()
	request("direct")
	unavailable := listen()
	r.Direct = unavailable.Addr().String()
	unavailable.Close()
	request("")
	r.Direct = target.Addr().String()
	request("direct")
	r.Direct = unavailable.Addr().String()
	request("")
	request("")
	if r.directState.Load().ready(time.Now()) {
		t.Fatal("missing cooldown")
	}
	r.Direct = target.Addr().String()
	request("")
	r.directState.Store(&directHealth{retryAt: time.Now().Add(-time.Second)})
	request("direct")
}

func TestDirectFailureWaves(t *testing.T) {
	r := new(routeState)
	now := time.Now()
	const interval = 3 * time.Second
	r.failDirect(nil, now, interval)
	first := r.directState.Load()
	r.failDirect(nil, now, interval)
	if first == nil || !first.ready(now) || r.directState.Load() != first {
		t.Fatal("parallel failures counted twice")
	}
	now = now.Add(4 * time.Second)
	if r.failDirect(first, now, interval) {
		t.Fatal("isolated timeout caused cooldown")
	}
	second := r.directState.Load()
	if !r.failDirect(second, now.Add(time.Second), interval) {
		t.Fatal("consecutive failures ignored")
	}
	cooled := r.directState.Load()
	if cooled.ready(now.Add(3*time.Second)) || !cooled.ready(now.Add(4*time.Second)) {
		t.Fatal("incorrect retry deadline")
	}
	if r.failDirect(cooled, now.Add(10*time.Second), interval) {
		t.Fatal("old cooldown affected a later isolated failure")
	}
	stale := r.directState.Load()
	r.directState.Store(&directHealth{})
	r.failDirect(stale, now.Add(11*time.Second), interval)
	if !r.directState.Load().failedAt.IsZero() {
		t.Fatal("stale failure after recovery")
	}
}
