package lan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

func TestServiceInterface(t *testing.T) {
	a, err := Key(t.TempDir() + "/key")
	if err != nil {
		t.Fatal(err)
	}
	b, err := Key(t.TempDir() + "/key")
	if err != nil {
		t.Fatal(err)
	}
	backend, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	udp, err := net.ListenPacket("udp4", backend.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	go func() {
		for {
			c, e := backend.Accept()
			if e != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	go func() {
		buf := make([]byte, 1200)
		for {
			n, src, e := udp.ReadFrom(buf)
			if e != nil {
				return
			}
			udp.WriteTo(buf[:n], src)
		}
	}()
	dst := uint16(backend.Addr().(*net.TCPAddr).Port)
	server := Config{Managed: true, Enabled: true, IP: "10.91.1.2", Listen: free(t)}
	client := Config{Managed: true, Enabled: true, IP: "10.91.1.3", Listen: free(t)}
	server.Peers = []Peer{{client.IP, Public(b), ""}}
	client.Peers = []Peer{{server.IP, Public(a), fmt.Sprintf("127.0.0.1:%d", server.Listen)}}
	local := free(t)
	for _, udp := range []bool{false, true} {
		server.Ports = append(server.Ports, Port{client.IP, dst, 8000, udp, true})
		client.Ports = append(client.Ports, Port{server.IP, local, 8000, udp, false})
	}
	s, err := Start(t.Context(), server, a)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var host *netstack.Net
	open := func(ip netip.Addr, peers []netip.Addr, mtu int) (tun.Device, error) {
		if ip.String() != client.IP || !slices.Equal(peers, []netip.Addr{netip.MustParseAddr(server.IP)}) || mtu != 1280 {
			t.Fatal(ip, peers, mtu)
		}
		dev, stack, e := netstack.CreateNetTUN([]netip.Addr{ip}, nil, mtu)
		host = stack
		return dev, e
	}
	untrusted := client
	untrusted.Managed = false
	if n, e := StartWithInterface(t.Context(), untrusted, b, open); e == nil {
		n.Close()
		t.Fatal("unmanaged interface")
	}
	failed := client
	failed.Peers = []Peer{{server.IP, Public(a), ""}}
	denied := errors.New("device access denied")
	if n, e := StartWithInterface(t.Context(), failed, b, func(netip.Addr, []netip.Addr, int) (tun.Device, error) { return nil, denied }); !errors.Is(e, denied) {
		if n != nil {
			n.Close()
		}
		t.Fatal(e)
	}
	c, err := StartWithInterface(t.Context(), client, b, open)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	start := time.Now()
	for _, proto := range []string{"tcp", "udp"} {
		for _, viaHost := range []bool{true, false} {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var sock net.Conn
			if viaHost {
				sock, err = host.DialContext(ctx, proto, server.IP+":8000")
			} else {
				sock, err = (&net.Dialer{}).DialContext(ctx, proto, fmt.Sprintf("127.0.0.1:%d", local))
			}
			if err != nil {
				t.Fatal(proto, viaHost, err)
			}
			t.Log("connected", proto, viaHost, time.Since(start))
			sock.SetDeadline(time.Now().Add(10 * time.Second))
			size := 1000
			if proto == "tcp" {
				size = 12000
			}
			data := bytes.Repeat([]byte("a"), size)
			if _, err = sock.Write(data); err != nil {
				t.Fatal(err)
			}
			out := make([]byte, size)
			if _, err = io.ReadFull(sock, out); err != nil || !bytes.Equal(data, out) {
				t.Fatal(proto, viaHost, err)
			}
			sock.Close()
			t.Log("done", proto, viaHost, time.Since(start))
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if x, e := host.DialContext(ctx, "tcp", server.IP+":8001"); e == nil {
		x.Close()
		t.Fatal("unexpected unapproved service")
	}
}

func TestInterfaceAddressBoundary(t *testing.T) {
	s := serviceInterface{local: netip.MustParseAddr("10.91.1.1"), destinations: map[netip.Addr]bool{netip.MustParseAddr("10.91.1.2"): true}}
	b := []byte{0x45, 0, 0, 20, 0, 0, 0, 0, 64, 6, 0, 0, 10, 91, 1, 1, 10, 91, 1, 2}
	if !s.accepts(b) {
		t.Fatal("expected local source and listed peer")
	}
	for index, value := range map[int]byte{0: 0x60, 9: 1, 15: 5, 19: 3} {
		p := bytes.Clone(b)
		p[index] = value
		if s.accepts(p) {
			t.Fatalf("unexpected packet at %d", index)
		}
	}
}
