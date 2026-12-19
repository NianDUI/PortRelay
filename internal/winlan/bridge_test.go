package winlan

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/tun/netstack"
)

func plan() Plan {
	ip := netip.MustParseAddr("10.91.1.2")
	return Plan{Local: netip.MustParseAddr("10.91.1.1"), Services: []Service{{ip, 8000, false}, {ip, 8000, true}}}
}
func TestPlan(t *testing.T) {
	p := plan()
	if peers, e := p.Peers(); e != nil || len(peers) != 1 {
		t.Fatal(peers, e)
	}
	for _, ip := range []string{"10.91.1.0", "10.91.1.255", "10.91.1.1", "10.91.2.1", "::1", "0.0.0.0", "127.0.0.1"} {
		p.Services[1].Peer = netip.MustParseAddr(ip)
		if _, e := p.Peers(); e == nil {
			t.Fatal(ip)
		}
	}
}
func TestReturnPath(t *testing.T) {
	f := newFilter(plan())
	b := []byte{0x45, 0, 0, 28, 0, 0, 0, 0, 64, 17, 0, 0, 10, 91, 1, 1, 10, 91, 1, 2, 0x30, 0, 0x1f, 0x40, 0, 8, 0, 0}
	reply := bytes.Clone(b)
	reply[15], reply[19] = 2, 1
	binary.BigEndian.PutUint16(reply[20:], 8000)
	binary.BigEndian.PutUint16(reply[22:], 0x3000)
	now := time.Now()
	if f.accept(reply, true, now) || !f.accept(b, false, now) || !f.accept(reply, true, now) {
		t.Fatal("invalid request/response tracking")
	}
	for _, i := range []int{0, 3, 6, 7, 9, 15, 19, 21, 23, 25} {
		bad := bytes.Clone(reply)
		bad[i]++
		if f.accept(bad, true, now) {
			t.Fatal("accepted invalid packet", i)
		}
	}
	if f.accept(reply, true, now.Add(6*time.Minute)) {
		t.Fatal("expired flow")
	}
}
func TestBridge(t *testing.T) {
	p := plan()
	host, client, e := netstack.CreateNetTUN([]netip.Addr{p.Local}, nil, MTU)
	if e != nil {
		t.Fatal(e)
	}
	peer, srv, e := netstack.CreateNetTUN([]netip.Addr{p.Services[0].Peer}, nil, MTU)
	if e != nil {
		host.Close()
		t.Fatal(e)
	}
	a, b := net.Pipe()
	done := make(chan error, 2)
	go func() { done <- Bridge(host, NewDevice(a), p) }()
	// The core owns the peer stack. Pump its service packets without changing
	// addresses, as the actual non-privileged worker does.
	d := NewDevice(b)
	defer func() { d.Close(); peer.Close() }()
	pump := func(src, dst interface {
		Read([][]byte, []int, int) (int, error)
		Write([][]byte, int) (int, error)
	}) { buf := make([]byte, MTU); sizes := []int{0}; for {
		if _, err := src.Read([][]byte{buf}, sizes, 0); err != nil {
			return
		}
		if _, err := dst.Write([][]byte{buf[:sizes[0]]}, 0); err != nil {
			return
		}
	} }
	go pump(peer, d)
	go pump(d, peer)
	dst := netip.AddrPortFrom(p.Services[0].Peer, 8000)
	tcp, e := srv.ListenTCPAddrPort(dst)
	if e != nil {
		t.Fatal(e)
	}
	defer tcp.Close()
	go func() {
		c, e := tcp.Accept()
		if e == nil {
			defer c.Close()
			io.Copy(c, c)
		}
	}()
	udp, e := srv.ListenUDPAddrPort(dst)
	if e != nil {
		t.Fatal(e)
	}
	defer udp.Close()
	go func() {
		var pkt [1200]byte
		n, addr, e := udp.ReadFrom(pkt[:])
		if e == nil {
			udp.WriteTo(pkt[:n], addr)
		}
	}()
	for _, proto := range []string{"tcp", "udp"} {
		c, e := client.DialContext(t.Context(), proto, dst.String())
		if e != nil {
			t.Fatal(e)
		}
		c.SetDeadline(time.Now().Add(5 * time.Second))
		buf := bytes.Repeat([]byte("a"), 1000)
		if _, e = c.Write(buf); e != nil {
			t.Fatal(e)
		}
		out := make([]byte, len(buf))
		if _, e = io.ReadFull(c, out); e != nil || !bytes.Equal(buf, out) {
			t.Fatal(proto, e)
		}
		c.Close()
	}
	d.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("bridge did not stop")
	}
}
