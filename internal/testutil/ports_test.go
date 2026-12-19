package testutil

import (
	"net"
	"syscall"
	"testing"
)

func TestDualListenerRetriesCollision(t *testing.T) {
	calls := 0
	l, u := DualListener(t, func(addr string) (net.PacketConn, error) {
		calls++
		if calls == 1 {
			return nil, &net.OpError{Op: "listen", Net: "udp4", Err: syscall.EADDRINUSE}
		}
		return net.ListenPacket("udp4", addr)
	})
	defer u.Close()
	if calls < 2 || u.LocalAddr().String() != l.Addr().String() {
		t.Fatal(calls, l.Addr(), u.LocalAddr())
	}
}
