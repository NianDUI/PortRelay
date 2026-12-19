package netchoice

import (
	"fmt"
	"math/bits"
	"net"
	"net/netip"
	"syscall"

	"golang.org/x/sys/windows"
)

// Look up each actual destination after DNS resolution. Do not cache routes
// across new connections, including after a Wi-Fi or virtual network change.
func bestInterface(addr netip.Addr) (uint32, error) {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLoopback() {
		return 0, nil
	}
	var sa windows.Sockaddr
	if addr.Is4() {
		sa = &windows.SockaddrInet4{Addr: addr.As4()}
	} else {
		v := &windows.SockaddrInet6{Addr: addr.As16()}
		if zone := addr.Zone(); zone != "" {
			iface, err := net.InterfaceByName(zone)
			if err != nil {
				return 0, err
			}
			v.ZoneId = uint32(iface.Index)
		}
		sa = v
	}
	var index uint32
	if err := windows.GetBestInterfaceEx(sa, &index); err != nil {
		return 0, err
	}
	if index == 0 {
		return 0, fmt.Errorf("未找到 %s 的出口网卡", addr)
	}
	return index, nil
}

// AutoInterface reports the Windows route for a single target.
func AutoInterface(ip net.IP) (string, error) {
	a, _ := netip.AddrFromSlice(ip)
	index, err := bestInterface(a)
	if err != nil || index == 0 {
		return "", err
	}
	iface, err := net.InterfaceByIndex(int(index))
	if err != nil {
		return "", err
	}
	return iface.Name, nil
}

// ConfigureDialer binds each new socket to the requested or current interface.
func ConfigureDialer(d *net.Dialer, name string) error {
	if name == "system" {
		d.Control = nil
		return nil
	}
	manual := name != "" && name != "auto"
	if manual {
		if _, err := net.InterfaceByName(name); err != nil {
			return err
		}
	}
	d.Control = func(network, address string, c syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		addr, err := netip.ParseAddr(host)
		if err != nil {
			return err
		}
		if addr.Unmap().IsLoopback() {
			return nil
		}
		var index uint32
		if manual {
			iface, e := net.InterfaceByName(name)
			if e != nil {
				return e
			}
			index = uint32(iface.Index)
		} else {
			index, err = bestInterface(addr)
			if err != nil {
				return err
			}
		}
		// Winsock IP_UNICAST_IF expects network order, IPV6_UNICAST_IF host order.
		const unicastIF = 31
		level := windows.IPPROTO_IPV6
		if network == "tcp4" || network == "udp4" {
			level = windows.IPPROTO_IP
			index = bits.ReverseBytes32(index)
		}
		var sockErr error
		if err = c.Control(func(fd uintptr) { sockErr = windows.SetsockoptInt(windows.Handle(fd), level, unicastIF, int(index)) }); err != nil {
			return err
		}
		return sockErr
	}
	return nil
}
