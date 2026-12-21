//go:build darwin && !ios

package lancheck

import (
	"context"
	"fmt"
	"net/netip"
	"os/exec"
	"strings"
)

func CheckRoute(run func(string, ...string) (string, error), ip netip.Addr) error {
	out, e := run("/sbin/route", "-n", "get", ip.String())
	if e != nil {
		return e
	}
	fields := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok {
			fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	iface := fields["interface"]
	if fields["destination"] != "default" || iface == "" || strings.HasPrefix(iface, "utun") || strings.HasPrefix(iface, "ppp") || strings.HasPrefix(iface, "ipsec") || strings.HasPrefix(iface, "tun") {
		return fmt.Errorf("%s 已有专用路由或 VPN（%s），保留原网络", ip, iface)
	}
	return nil
}

func Check(ctx context.Context, addresses []netip.Addr) error {
	run := func(path string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
		cmd.Dir = "/"
		b, e := cmd.CombinedOutput()
		return string(b), e
	}
	for _, ip := range addresses {
		if err := CheckRoute(run, ip); err != nil {
			return err
		}
	}
	return nil
}
