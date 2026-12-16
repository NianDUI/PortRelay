package main

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLeaseRotation(t *testing.T) {
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys")
	if err := os.Mkdir(keys, 0700); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"client", "server"} {
		if err := createIdentity(keys, role); err != nil {
			t.Fatal(err)
		}
	}
	server, err := identity(dir, "server")
	if err != nil {
		t.Fatal(err)
	}
	clientTLS, err := identity(dir, "client")
	if err != nil {
		t.Fatal(err)
	}
	local := func() net.Listener {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		return l
	}
	used := local()
	busy := used.Addr().(*net.TCPAddr).Port
	if l, e := randomListener("127.0.0.1", []int{busy, busy}); e == nil {
		l.Close()
		t.Fatal("reused busy port")
	}
	target, control := local(), local()
	c := config{Host: "127.0.0.1", Ports: []int{32001, 33000}, Control: control.Addr().(*net.TCPAddr).Port}
	if !validRange(c.Ports, 32000) || validRange([]int{32001, 33001}, 32000) || validRange(c.Ports, 32001) {
		t.Fatal("range validation")
	}
	go func() {
		for {
			conn, err := target.Accept()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); io.Copy(conn, conn) }()
		}
	}()
	go func() {
		for {
			conn, err := control.Accept()
			if err != nil {
				return
			}
			go serveLease(conn, c, server, map[string]string{"echo": target.Addr().String()})
		}
	}()
	cl := &client{cfg: clientTLS, dialer: net.Dialer{Timeout: time.Second}}
	l := &lease{node: relay{Host: c.Host, Ports: c.Ports, Control: c.Control}, ctx: context.Background()}
	defer l.release()
	first, err := l.get(cl, false)
	if err != nil {
		t.Fatal(err)
	}
	session, err := first.connect(l.ctx, 0, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	check := func(s net.Conn) {
		s.SetDeadline(time.Now().Add(time.Second))
		if _, e := s.Write([]byte("ping")); e != nil {
			t.Fatal(e)
		}
		data := make([]byte, 4)
		if _, e := io.ReadFull(s, data); e != nil || string(data) != "ping" {
			t.Fatal("echo", e)
		}
	}
	check(session)
	next, err := l.get(cl, true)
	if err != nil {
		t.Fatal(err)
	}
	if first.endpoints[0] == next.endpoints[0] {
		t.Fatal("same port")
	}
	check(session)
	second, err := next.connect(l.ctx, 0, "echo")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	check(second)
	t.Log(first.endpoints[0], next.endpoints[0])
}

func TestBondLeaseCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l := lease{ctx: context.Background()}
	if _, err := l.bondClient(ctx, &client{}); err != context.Canceled {
		t.Fatal(err)
	}
	l.ctx = ctx
	if _, err := l.bondClient(context.Background(), &client{}); err != context.Canceled {
		t.Fatal(err)
	}
}
