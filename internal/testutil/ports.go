// Package testutil contains loopback fixtures for network tests.
package testutil

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"runtime"
	"syscall"
	"testing"
)

// DualListener reserves the same loopback port in both namespaces. On
// Windows a whole contiguous range may be excluded for just one protocol.
// After the first collision, sample unrelated dynamic ports instead of
// repeatedly accepting adjacent ports from the ephemeral allocator.
func DualListener[T any](t *testing.T, bind func(string) (T, error)) (net.Listener, T) {
	t.Helper()
	for attempt := 0; ; attempt++ {
		addr := "127.0.0.1:0"
		if attempt > 0 {
			addr = fmt.Sprintf("127.0.0.1:%d", 49152+rand.IntN(16384))
		}
		l, err := net.Listen("tcp4", addr)
		if err == nil {
			var other T
			other, err = bind(l.Addr().String())
			if err == nil {
				t.Cleanup(func() { l.Close() })
				return l, other
			}
			l.Close()
		}
		// Winsock returns WSAEACCES for excluded ports and WSAEADDRINUSE
		// for sockets in use. These differ from the portable syscall values.
		conflict := errors.Is(err, syscall.EADDRINUSE)
		if runtime.GOOS == "windows" {
			conflict = conflict || errors.Is(err, syscall.Errno(10013)) || errors.Is(err, syscall.Errno(10048))
		}
		if attempt >= 15 || !conflict {
			t.Fatal(err)
		}
	}
}

func TCPUDP(t *testing.T) (net.Listener, net.PacketConn) {
	t.Helper()
	l, u := DualListener(t, func(addr string) (net.PacketConn, error) { return net.ListenPacket("udp4", addr) })
	t.Cleanup(func() { u.Close() })
	return l, u
}

func DualPort(t *testing.T) uint16 {
	t.Helper()
	l, u := TCPUDP(t)
	defer l.Close()
	defer u.Close()
	return uint16(l.Addr().(*net.TCPAddr).Port)
}
