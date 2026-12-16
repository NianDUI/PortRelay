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
	if r.retryAt.Load() <= time.Now().UnixNano() {
		t.Fatal("missing cooldown")
	}
	r.Direct = target.Addr().String()
	request("")
	r.retryAt.Store(time.Now().Add(-time.Second).UnixNano())
	request("direct")
}
