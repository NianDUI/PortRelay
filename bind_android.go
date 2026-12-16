//go:build android && cgo

package main

/*
#cgo LDFLAGS: -landroid
#include <android/multinetwork.h>
*/
import "C"

import (
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"portrelay/internal/netchoice"
	"strings"
	"syscall"
)

func androidNetworks() []netchoice.Network {
	var networks []netchoice.Network
	file := os.Getenv("PORTRELAY_NETWORKS")
	if file == "" {
		return nil
	}
	data, e := os.ReadFile(file)
	if e != nil || json.Unmarshal(data, &networks) != nil {
		return nil
	}
	return networks
}
func init() {
	availableInterfaces = func() []string {
		names := []string{}
		for _, n := range androidNetworks() {
			names = append(names, n.Name)
		}
		return names
	}
}
func autoInterface(ip net.IP) (string, error) {
	a, _ := netip.AddrFromSlice(ip)
	n, err := netchoice.Select(androidNetworks(), a, "auto")
	return n.Name, err
}
func configureDialer(d *net.Dialer, mode string) error {
	if mode == "system" {
		d.Control = nil
		return nil
	}
	if strings.TrimSpace(mode) != mode || len(mode) > 64 {
		return fmt.Errorf("网卡名称无效")
	}
	// A user-selected adapter may be temporarily offline at app startup.
	d.Control = func(_, address string, c syscall.RawConn) error {
		host, _, e := net.SplitHostPort(address)
		if e != nil {
			return e
		}
		addr, e := netip.ParseAddr(host)
		if e != nil {
			return e
		}
		n, e := netchoice.Select(androidNetworks(), addr, mode)
		if e != nil || n.Handle == 0 {
			return e
		}
		var bindErr error
		if e = c.Control(func(fd uintptr) {
			if rc, errno := C.android_setsocknetwork(C.net_handle_t(n.Handle), C.int(fd)); rc != 0 {
				bindErr = fmt.Errorf("绑定 Android 网卡 %s 失败: %w", n.Name, errno)
			}
		}); e != nil {
			return e
		}
		return bindErr
	}
	return nil
}
