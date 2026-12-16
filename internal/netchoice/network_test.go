package netchoice

import (
	"net/netip"
	"testing"
)

func TestSelection(t *testing.T) {
	nets := []Network{
		{Name: "cell", Default: true, Handle: 1, Routes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}},
		{Name: "wifi", Handle: 2, Routes: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fd00::/8")}},
		{Name: "lan", Handle: 3, Routes: []netip.Prefix{netip.MustParsePrefix("10.55.30.0/24")}},
	}
	for _, tc := range []struct{ ip, mode, want string }{
		{"10.55.30.128", "auto", "lan"}, {"10.1.2.3", "", "wifi"}, {"192.0.2.1", "auto", "cell"}, {"192.0.2.1", "wifi", "wifi"}, {"10.1.2.3", "system", ""}, {"::1", "wifi", ""}, {"fd00::1", "auto", "wifi"}, {"::ffff:10.55.30.1", "auto", "lan"},
	} {
		n, e := Select(nets, netip.MustParseAddr(tc.ip), tc.mode)
		if e != nil || n.Name != tc.want {
			t.Fatal(tc, n, e)
		}
	}
	ip := netip.MustParseAddr("10.55.30.1")
	if _, e := Select(nets[:2], ip, "lan"); e == nil {
		t.Fatal("offline interface silently fell back")
	}
	nets[0].VPN = true
	if n, _ := Select(nets, ip, "auto"); n.Handle != 0 {
		t.Fatal("VPN policy ignored")
	}
	nets[0].VPN = false
	nets[0].Default = false
	nets[1].Default = true
	if n, _ := Select(nets, netip.MustParseAddr("192.0.2.1"), "auto"); n.Name != "wifi" {
		t.Fatal("default change ignored")
	}
}
