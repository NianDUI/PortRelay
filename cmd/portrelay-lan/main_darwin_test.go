//go:build darwin && !ios

package main

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func examplePlan() plan {
	return plan{Local: netip.MustParseAddr("10.91.1.8"), Peers: []netip.Addr{netip.MustParseAddr("10.91.1.1"), netip.MustParseAddr("10.91.1.254")}}
}
func TestLimits(t *testing.T) {
	for _, value := range []string{"10.91.1.0", "10.91.1.255", "10.91.1.8", "10.91.1.254", "10.91.2.1", "127.0.0.1", "0.0.0.0", "::ffff:10.91.1.1", "::1", "1.1.1.1"} {
		p := examplePlan()
		p.Peers[0] = netip.MustParseAddr(value)
		if p.validate() == nil {
			t.Fatal(value)
		}
		p.Local, p.Peers[0] = p.Peers[0], p.Local
		if p.validate() == nil {
			t.Fatal("local", value)
		}
	}
	if (plan{}).validate() == nil {
		t.Fatal("empty")
	}
	for _, name := range []string{"utun", "en0", "utun-1", "utun1;", "utun1 up", "1"} {
		if configure(func(string, ...string) (string, error) { t.Fatal("executed command"); return "", nil }, examplePlan(), name) == nil {
			t.Fatal(name)
		}
	}
}

const ordinary = "destination: default\n gateway: 192.168.0.1\n interface: en0\n"

func TestConflictingRoute(t *testing.T) {
	for _, out := range []string{"", "destination: default", "destination: default\ninterface: utun4", "destination: default\ninterface: ppp0", "destination: 8.0.0.0\nmask: 248.0.0.0\ninterface: utun4", "destination: 10.91.1.0\ninterface: en0"} {
		calls := 0
		e := configure(func(path string, args ...string) (string, error) {
			calls++
			if path != "/sbin/route" || args[1] != "get" {
				t.Fatal(path, args)
			}
			if calls == 3 {
				return out, nil
			}
			return ordinary, nil
		}, examplePlan(), "utun2")
		if e == nil || calls != 3 {
			t.Fatal(out, e, calls)
		}
	}
}
func TestHostRoutes(t *testing.T) {
	for _, fail := range []int{-1, 0, 3, 4, 5} {
		var got []string
		sentinel := errors.New("simulated failure")
		e := configure(func(path string, args ...string) (string, error) {
			got = append(got, path+" "+strings.Join(args, " "))
			if len(got)-1 == fail {
				return "", sentinel
			}
			return ordinary, nil
		}, examplePlan(), "utun17")
		want := []string{"/sbin/route -n get 10.91.1.8", "/sbin/route -n get 10.91.1.1", "/sbin/route -n get 10.91.1.254", "/sbin/ifconfig utun17 inet 10.91.1.8 10.91.1.8 netmask 255.255.255.255 mtu 1280 up", "/sbin/route -n add -host 10.91.1.1 -interface utun17", "/sbin/route -n add -host 10.91.1.254 -interface utun17"}
		if fail >= 0 {
			want = want[:fail+1]
			if !errors.Is(e, sentinel) {
				t.Fatal(e)
			}
		} else if e != nil {
			t.Fatal(e)
		}
		if !slices.Equal(got, want) {
			t.Fatal(got)
		}
	}
}
