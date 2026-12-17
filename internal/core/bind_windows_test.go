package core

import (
	"net"
	"testing"
	"time"
)

func TestWindowsInterfaceModes(t *testing.T) {
	d := net.Dialer{Timeout: 2 * time.Second}
	if err := configureDialer(&d, "auto"); err != nil || d.Control == nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c, err := d.Dial("tcp4", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if configureDialer(&d, "system") != nil || d.Control != nil {
		t.Fatal("system mode still bound")
	}
	if configureDialer(&d, "missing-interface-portrelay-test") == nil {
		t.Fatal("accepted missing interface")
	}
}

func TestWindowsLocalAdapter(t *testing.T) {
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			ip, _, e := net.ParseCIDR(a.String())
			if e != nil || ip.To4() == nil || !ip.IsGlobalUnicast() {
				continue
			}
			l, e := net.ListenTCP("tcp4", &net.TCPAddr{IP: ip})
			if e != nil {
				continue
			}
			defer l.Close()
			name, e := autoInterface(ip)
			if e != nil || name == "" {
				t.Fatal("auto interface", e)
			}
			for _, mode := range []string{"auto", iface.Name, "system"} {
				d := net.Dialer{Timeout: time.Second}
				if e := configureDialer(&d, mode); e != nil {
					t.Fatal(e)
				}
				c, e := d.Dial("tcp4", l.Addr().String())
				if e != nil {
					t.Fatal(mode, e)
				}
				c.Close()
			}
			return
		}
	}
	t.Skip("no active IPv4 adapter")
}
