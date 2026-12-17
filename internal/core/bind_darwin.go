package core

import (
	"net"
	"syscall"
)

// 为直连和中转都指定出口，避免本地 TUN 再次接管这些连接。
func bindInterface(d *net.Dialer, name string) error {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return err
	}
	d.Control = func(network, address string, c syscall.RawConn) error {
		level, option := syscall.IPPROTO_IP, syscall.IP_BOUND_IF
		if network == "tcp6" || network == "udp6" {
			level, option = syscall.IPPROTO_IPV6, syscall.IPV6_BOUND_IF
		}
		var sockErr error
		if err := c.Control(func(fd uintptr) {
			sockErr = syscall.SetsockoptInt(int(fd), level, option, iface.Index)
		}); err != nil {
			return err
		}
		return sockErr
	}
	return nil
}
