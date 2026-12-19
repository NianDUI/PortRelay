//go:build windows && amd64

package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
	"portrelay/internal/lan"
	"portrelay/internal/netchoice"
	"portrelay/internal/testutil"
	"portrelay/internal/winlan"
)

func TestNativePipe(t *testing.T) {
	l, e := winlan.Listen()
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	go func() {
		c, e := l.Accept()
		if e != nil {
			return
		}
		defer c.Close()
		io.Copy(c, c)
	}()
	c, e := winlan.Connect(uint32(os.Getpid()))
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(time.Second * 3))
	if _, e = c.Write([]byte{4}); e != nil {
		t.Fatal(e)
	}
	var b [1]byte
	if _, e = io.ReadFull(c, b[:]); e != nil || b[0] != 4 {
		t.Fatal(b, e)
	}
}

// This opt-in test runs only on a disposable hosted Windows runner. It
// never touches the user's desktop, configuration, certificates or VPN.
func TestIsolatedWintun(t *testing.T) {
	if os.Getenv("PORTRELAY_WINTUN_TEST") != "isolated" || os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" || os.Getenv("GITHUB_ACTIONS") != "true" {
		t.Skip("disposable Windows runner only")
	}
	dll, e := verifiedDLL()
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { dll.Close() })
	// Keep another interface and target present throughout both passes. Only
	// routes in the test subnet change. No default route is replaced.
	other := netip.MustParseAddr("10.91.1.251")
	fixed := winlan.Plan{Local: netip.MustParseAddr("10.91.1.250"), Services: []winlan.Service{{Peer: other, Port: 8000}}}
	d, err := openAdapter(fixed)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Error(err)
		}
		waitRouteRemoval(t, fixed)
	})
	fixedName, err := d.Name()
	if err != nil {
		t.Fatal(err)
	}
	dialer := &net.Dialer{Timeout: 6 * time.Second}
	if err := netchoice.ConfigureDialer(dialer, "auto"); err != nil {
		t.Fatal(err)
	}
	// Read from the independent tunnel to verify actual egress, even when
	// the same dialer has previously used a more specific LAN route.
	probes := make(chan string, 2)
	go func() {
		buf := make([]byte, 65535)
		sizes := make([]int, 1)
		for {
			n, err := d.Read([][]byte{buf}, sizes, 0)
			if err != nil {
				return // closing the adapter interrupts Read
			}
			if n == 1 && sizes[0] >= 28 && buf[0] == 0x45 && buf[9] == 17 &&
				bytes.Equal(buf[12:16], fixed.Local.AsSlice()) && bytes.Equal(buf[16:20], []byte{10, 91, 1, 243}) &&
				bytes.HasPrefix(buf[28:sizes[0]], []byte("split-")) {
				select {
				case probes <- string(buf[28:sizes[0]]):
				default:
				}
			}
		}
	}()
	var previous string
	for _, ip := range []string{"10.91.1.242", "10.91.1.241"} {
		assertInterface(t, other, fixedName)
		testSplitRoute(t, d, fixedName, dialer, probes, "split-"+ip)
		name := testRoutedEcho(t, dialer, netip.MustParseAddr(ip))
		if name == previous || name == fixedName {
			t.Fatal("interface did not change", name)
		}
		previous = name
		assertInterface(t, other, fixedName)
	}
	t.Log("automatic dialer followed two adapters; independent route unchanged")
}

// Model an existing split VPN without changing any default route. The
// adapter owner removes all of its routes on cleanup, including on failure.
func testSplitRoute(t *testing.T, dev tun.Device, name string, dialer *net.Dialer, probes <-chan string, token string) {
	t.Helper()
	prefix := netip.MustParsePrefix("10.91.1.240/29")
	remote := netip.MustParseAddr("10.91.1.243")
	p := winlan.Plan{Local: netip.MustParseAddr("10.91.1.249"), Services: []winlan.Service{{Peer: remote, Port: 8000}}}
	if err := checkRoutes(p); err != nil {
		t.Fatal(err)
	}
	id := winipcfg.LUID(dev.(*tun.NativeTun).LUID())
	if err := id.AddRoute(prefix, netip.IPv4Unspecified(), 0); err != nil {
		t.Fatal(err)
	}
	assertInterface(t, remote, name)
	if extra, err := openAdapter(p); err == nil {
		extra.Close()
		t.Fatal("overlapping split route accepted")
	} else if !strings.Contains(err.Error(), prefix.String()) {
		t.Fatal("unexpected conflict error", err)
	}
	assertInterface(t, remote, name)
	c, err := dialer.Dial("udp4", remote.String()+":8000")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Write([]byte(token))
	c.Close()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-probes:
		if got != token {
			t.Fatalf("unexpected tunnel payload %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no UDP packet on existing split tunnel")
	}
	if err := id.DeleteRoute(prefix, netip.IPv4Unspecified()); err != nil {
		t.Fatal(err)
	}
	waitRouteRemoval(t, p)
	t.Log("confirmed split route conflict, egress and removal", token)
}

func assertInterface(t *testing.T, dst netip.Addr, want string) {
	t.Helper()
	var got string
	var err error
	for i := 0; i < 50; i++ {
		got, err = netchoice.AutoInterface(net.IP(dst.AsSlice()))
		if err == nil && got == want {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("route to %s: got %q, want %q: %v", dst, got, want, err)
}

func testRoutedEcho(t *testing.T, dialer *net.Dialer, local netip.Addr) string {
	t.Helper()
	p := winlan.Plan{Local: local}
	remote := netip.MustParseAddr("10.91.1.243")
	for _, udp := range []bool{false, true} {
		p.Services = append(p.Services, winlan.Service{Peer: remote, Port: 8000, UDP: udp})
	}
	if e := checkRoutes(p); e != nil {
		t.Fatal(e)
	}
	listener, e := winlan.Listen()
	if e != nil {
		t.Fatal(e)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, e := listener.Accept()
		if e != nil {
			accepted <- nil
			return
		}
		accepted <- c
	}()
	helper, e := winlan.Connect(uint32(os.Getpid()))
	if e != nil {
		t.Fatal(e)
	}
	defer helper.Close()
	worker := <-accepted
	if worker == nil {
		t.Fatal("cannot accept named pipe")
	}
	defer worker.Close()
	if e = winlan.CheckHelper(worker); e != nil {
		t.Fatal(e)
	}
	tcp, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer tcp.Close()
	// Windows can reserve different port ranges for TCP and UDP. Only
	// the virtual service must share a port across both protocols.
	udp, e := net.ListenPacket("udp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer udp.Close()
	go func() {
		c, e := tcp.Accept()
		if e == nil {
			defer c.Close()
			io.Copy(c, c)
		}
	}()
	go func() {
		var b [1200]byte
		n, addr, e := udp.ReadFrom(b[:])
		if e == nil {
			udp.WriteTo(b[:n], addr)
		}
	}()
	free := func() uint16 {
		l, e := net.ListenPacket("udp4", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		defer l.Close()
		return uint16(l.LocalAddr().(*net.UDPAddr).Port)
	}
	a, e := lan.Key(filepath.Join(t.TempDir(), "key"))
	if e != nil {
		t.Fatal(e)
	}
	b, e := lan.Key(filepath.Join(t.TempDir(), "key"))
	if e != nil {
		t.Fatal(e)
	}
	server := lan.Config{Managed: true, Enabled: true, IP: remote.String(), Listen: free(), Peers: []lan.Peer{{IP: p.Local.String(), PublicKey: lan.Public(b)}}}
	for _, s := range p.Services {
		port := tcp.Addr().(*net.TCPAddr).Port
		if s.UDP {
			port = udp.LocalAddr().(*net.UDPAddr).Port
		}
		server.Ports = append(server.Ports, lan.Port{Peer: p.Local.String(), Local: uint16(port), Remote: s.Port, UDP: s.UDP, Share: true})
	}
	s, e := lan.Start(t.Context(), server, a)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	client := lan.Config{Enabled: true, Managed: true, IP: p.Local.String(), Listen: free(), Peers: []lan.Peer{{IP: remote.String(), PublicKey: lan.Public(a), Endpoint: fmt.Sprintf("127.0.0.1:%d", server.Listen)}}}
	for _, svc := range p.Services {
		client.Ports = append(client.Ports, lan.Port{Peer: remote.String(), Local: testutil.DualPort(t), Remote: svc.Port, UDP: svc.UDP})
	}
	w, e := lan.StartWithInterface(t.Context(), client, b, func(netip.Addr, []netip.Addr, int) (tun.Device, error) { return winlan.NewDevice(worker), nil })
	if e != nil {
		t.Fatal(e)
	}
	defer w.Close()
	dev, e := openAdapter(p)
	if e != nil {
		t.Fatal(e)
	}
	name, err := dev.Name()
	if err != nil {
		dev.Close()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- winlan.Bridge(dev, winlan.NewDevice(helper), p) }()
	if checkRoutes(p) == nil {
		t.Fatal("duplicate adapter plan allowed")
	}
	for _, proto := range []string{"tcp4", "udp4"} {
		assertInterface(t, remote, name)
		c, e := dialer.Dial(proto, remote.String()+":8000")
		if e != nil {
			t.Fatal(proto, e)
		}
		c.SetDeadline(time.Now().Add(5 * time.Second))
		if host, _, _ := net.SplitHostPort(c.LocalAddr().String()); host != p.Local.String() {
			c.Close()
			t.Fatal("wrong source", host)
		}
		size := 1000
		if proto == "tcp4" {
			size = 16384
		}
		b := bytes.Repeat([]byte("p"), size)
		if _, e = c.Write(b); e != nil {
			t.Fatal(e)
		}
		got := make([]byte, size)
		if _, e = io.ReadFull(c, got); e != nil || !bytes.Equal(b, got) {
			t.Fatal(proto, e)
		}
		c.Close()
		t.Log(proto, "verified", size, "via", name, "source", local, "target", remote)
	}
	w.DetachInterface()
	select {
	case err := <-done:
		t.Log("disconnected", err)
	case <-time.After(8 * time.Second):
		t.Fatal("adapter not closed")
	}
	waitRouteRemoval(t, p)
	return name
}

func waitRouteRemoval(t *testing.T, p winlan.Plan) {
	t.Helper()
	for i := 0; i < 80 && checkRoutes(p) != nil; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if err := checkRoutes(p); err != nil {
		t.Fatal("route not removed", err)
	}
}
