package lan

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

func free(t *testing.T) uint16 {
	u, e := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if e != nil {
		t.Fatal(e)
	}
	defer u.Close()
	return uint16(u.LocalAddr().(*net.UDPAddr).Port)
}
func TestPair(t *testing.T) {
	a, e := Key(t.TempDir() + "/key")
	if e != nil {
		t.Fatal(e)
	}
	b, e := Key(t.TempDir() + "/key")
	if e != nil {
		t.Fatal(e)
	}
	backend, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer backend.Close()
	udp, e := net.ListenPacket("udp4", backend.Addr().String())
	if e != nil {
		t.Fatal(e)
	}
	defer udp.Close()
	go func() {
		c, e := backend.Accept()
		if e == nil {
			defer c.Close()
			io.Copy(c, c)
		}
	}()
	go func() {
		buf := make([]byte, 512)
		n, addr, e := udp.ReadFrom(buf)
		if e == nil {
			udp.WriteTo(buf[:n], addr)
		}
	}()
	dest := uint16(backend.Addr().(*net.TCPAddr).Port)
	port, local := free(t), free(t)
	addr := func(p uint16) string { return fmt.Sprintf("127.0.0.1:%d", p) }
	left, right := "10.91.1.1", "10.91.1.2"
	x := Config{true, left, port, []Peer{{right, Public(b), ""}}, []Port{{right, dest, 8000, false, true}, {right, dest, 8000, true, true}}}
	y := Config{true, right, free(t), []Peer{{left, Public(a), addr(port)}}, []Port{{left, local, 8000, false, false}, {left, local, 8000, true, false}}}
	bad := x
	bad.Ports = []Port{{"10.91.1.3", dest, 8000, false, true}}
	if n, e := Start(t.Context(), bad, a); e == nil {
		n.Close()
		t.Fatal("untrusted peer")
	}
	s, e := Start(t.Context(), x, a)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	c, e := Start(t.Context(), y, b)
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	for _, proto := range []string{"tcp", "udp"} {
		sock, e := net.Dial(proto, addr(local))
		if e != nil {
			t.Fatal(e)
		}
		defer sock.Close()
		sock.SetDeadline(time.Now().Add(5 * time.Second))
		msg := []byte("PortRelay")
		sock.Write(msg)
		got := make([]byte, len(msg))
		if _, e = io.ReadFull(sock, got); e != nil || !bytes.Equal(msg, got) {
			t.Fatal(proto, e, got)
		}
	}
}
