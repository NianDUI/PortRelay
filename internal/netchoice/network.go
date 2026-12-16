// Package netchoice selects from the network handles visible to the Android app.
package netchoice

import (
	"fmt"
	"net/netip"
)

type Network struct {
	Name                    string
	Handle                  uint64
	VPN, Default, Validated bool
	Routes                  []netip.Prefix
}

func Select(networks []Network, addr netip.Addr, mode string) (Network, error) {
	addr = addr.Unmap()
	if mode == "system" || !addr.IsValid() || addr.IsLoopback() {
		return Network{}, nil
	}
	if mode != "" && mode != "auto" {
		for _, n := range networks {
			if n.Name == mode && n.Handle != 0 {
				return n, nil
			}
		}
		return Network{}, fmt.Errorf("网卡 %s 当前不可用", mode)
	}
	var def Network
	for _, n := range networks {
		if n.Default {
			def = n
			break
		}
	}
	// Leave VPN split-routing and blocked traffic entirely to Android.
	if def.VPN {
		return Network{}, nil
	}
	best, bits := def, 0
	for _, n := range networks {
		if n.VPN || n.Handle == 0 {
			continue
		}
		for _, r := range n.Routes {
			if r.Bits() <= 0 || !r.Contains(addr) {
				continue
			}
			if r.Bits() > bits || r.Bits() == bits && (n.Default || !best.Default && n.Validated && !best.Validated) {
				best, bits = n, r.Bits()
			}
		}
	}
	return best, nil
}
