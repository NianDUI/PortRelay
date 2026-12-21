package lancheck

import (
	"context"
	"errors"
	"fmt"
	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
	"net/netip"
)

func Check(_ context.Context, addresses []netip.Addr) error {
	table, e := winipcfg.GetIPForwardTable2(windows.AF_INET)
	if e != nil {
		return e
	}
	for _, row := range table {
		prefix := row.DestinationPrefix.Prefix()
		if !prefix.IsValid() {
			return errors.New("无效的系统路由")
		}
		if prefix.Bits() == 0 {
			nic, err := row.InterfaceLUID.Interface()
			if err != nil {
				return err
			}
			if nic.Type == winipcfg.IfTypeTunnel || nic.Type == winipcfg.IfTypePPP || nic.Type == winipcfg.IfTypePropVirtual {
				return errors.New("已有虚拟默认路由，保留现有 VPN")
			}
			continue
		}
		for _, ip := range addresses {
			if prefix.Contains(ip) {
				return fmt.Errorf("地址 %s 与路由 %s 冲突", ip, prefix)
			}
		}
	}
	ips, e := winipcfg.GetUnicastIPAddressTable(windows.AF_INET)
	if e != nil {
		return e
	}
	for _, row := range ips {
		for _, ip := range addresses {
			if row.Address.Addr() == ip {
				return fmt.Errorf("地址 %s 已在使用", ip)
			}
		}
	}
	return nil
}
