//go:build (linux && !android) || hoptest

package core

import (
	"crypto/tls"
	"net"
	"time"

	"golang.org/x/sys/unix"
)

func tcpSample(c net.Conn, delay time.Duration) (float64, time.Duration) {
	tc, ok := c.(*tls.Conn)
	if !ok {
		return 0, delay
	}
	sock, ok := tc.NetConn().(*net.TCPConn)
	if !ok {
		return 0, delay
	}
	raw, err := sock.SyscallConn()
	if err != nil {
		return 0, delay
	}
	var loss float64
	raw.Control(func(fd uintptr) {
		if v, err := unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO); err == nil {
			if v.Segs_out > 0 {
				loss = float64(v.Total_retrans) / float64(v.Segs_out)
			} else if v.Snd_mss > 0 && v.Total_retrans > 0 {
				// Older kernels can report retransmissions without a segment count.
				loss = float64(v.Total_retrans) / (float64(hopProbeBytes)/float64(v.Snd_mss) + float64(v.Total_retrans))
			}
			if v.Rtt > 0 {
				delay = time.Duration(v.Rtt) * time.Microsecond
			}
		}
	})
	return loss, delay
}
