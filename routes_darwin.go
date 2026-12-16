package main

import (
	"context"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var routeTable struct {
	sync.Mutex
	at    time.Time
	lines string
}

func networkPrefix(s string) *net.IPNet {
	network, bits, ok := strings.Cut(s, "/")
	fields := strings.Split(network, ".")
	if len(fields) > 4 {
		return nil
	}
	if !ok {
		bits = strconv.Itoa(8 * len(fields))
	}
	_, prefix, err := net.ParseCIDR(network + strings.Repeat(".0", 4-len(fields)) + "/" + bits)
	if err != nil {
		return nil
	}
	return prefix
}
func matchInterface(ip net.IP, table string) string {
	best, def, mask := "", "", 0
	for _, line := range strings.Split(table, "\n") {
		v := strings.Fields(line)
		if len(v) < 4 || !strings.Contains(v[2], "U") || strings.ContainsAny(v[2], "RWB") {
			continue
		}
		name := v[3]
		if v[0] == "default" {
			if def == "" && strings.HasPrefix(name, "en") && net.ParseIP(v[1]) != nil {
				def = name
			}
			continue
		}
		if !ip.IsPrivate() {
			continue
		}
		prefix := networkPrefix(v[0])
		if prefix == nil || !prefix.Contains(ip) || !prefix.IP.IsPrivate() {
			continue
		}
		bits, _ := prefix.Mask.Size()
		if bits > mask {
			mask = bits
			best = name
		}
	}
	if best != "" {
		return best
	}
	return def
}
func autoInterface(ip net.IP) (string, error) {
	if ip == nil || ip.IsLoopback() || ip.To4() == nil {
		return "", nil
	}
	routeTable.Lock()
	defer routeTable.Unlock()
	if time.Since(routeTable.at) > 2*time.Second {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		out, e := exec.CommandContext(ctx, "/usr/sbin/netstat", "-rn", "-f", "inet").Output()
		if e != nil {
			return "", e
		}
		routeTable.lines = string(out)
		routeTable.at = time.Now()
	}
	name := matchInterface(ip, routeTable.lines)
	if name == "" {
		return "", fmt.Errorf("未找到 %s 的物理出口或专用路由", ip)
	}
	return name, nil
}
func configureDialer(d *net.Dialer, name string) error {
	if name == "system" {
		return nil
	}
	if name != "" && name != "auto" {
		return bindInterface(d, name)
	}
	d.Control = func(network, address string, c syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		nic, err := autoInterface(net.ParseIP(host))
		if err != nil || nic == "" {
			return err
		}
		var bound net.Dialer
		if err = bindInterface(&bound, nic); err != nil {
			return err
		}
		return bound.Control(network, address, c)
	}
	return nil
}
