package core

import (
	"fmt"
	"io"
	"net"
	"net/netip"
	"path/filepath"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"
	"portrelay/internal/lan"
)

func TestManagedLANRevoke(t *testing.T) {
	newDevice := func(ip string) *manager {
		m := &manager{ctx: t.Context(), path: filepath.Join(t.TempDir(), "client.json")}
		u, e := net.ListenPacket("udp4", "127.0.0.1:0")
		if e != nil {
			t.Fatal(e)
		}
		m.lan.cfg = lan.Config{Managed: true, Enabled: true, IP: ip, Listen: uint16(u.LocalAddr().(*net.UDPAddr).Port)}
		u.Close()
		k, e := lan.Key(filepath.Join(filepath.Dir(m.path), "lan.key"))
		if e != nil {
			t.Fatal(e)
		}
		m.lan.publicKey = lan.Public(k)
		t.Cleanup(func() { m.setLANPolicy(nil) })
		return m
	}
	s := newDevice("10.91.1.1")
	c := newDevice("10.91.1.2")
	addr := func(port uint16) string { return fmt.Sprintf("127.0.0.1:%d", port) }
	backend := tcpTestListener(t)
	go func() {
		for {
			a, e := backend.Accept()
			if e != nil {
				return
			}
			go func() { defer a.Close(); io.Copy(a, a) }()
		}
	}()
	frontend := tcpTestListener(t)
	f := frontend.Addr().String()
	frontPort := uint16(frontend.Addr().(*net.TCPAddr).Port)
	frontend.Close()
	server, client := &s.lan.cfg, &c.lan.cfg
	server.Peers = []lan.Peer{{IP: client.IP, PublicKey: c.lan.publicKey}}
	client.Peers = []lan.Peer{{IP: server.IP, PublicKey: s.lan.publicKey, Endpoint: addr(server.Listen)}}
	server.Ports = []lan.Port{{Share: true, Peer: client.IP, Local: uint16(backend.Addr().(*net.TCPAddr).Port), Remote: 8000}}
	client.Ports = []lan.Port{{Peer: server.IP, Local: frontPort, Remote: 8000}}
	members := []lanMember{{"a", "server", server.IP, s.lan.publicKey}, {"b", "client", client.IP, c.lan.publicKey}}
	rule := lanRule{"b", "a", 8000, false}
	p := lanPolicy{Self: "a", Members: members, Rules: []lanRule{rule}}
	if err := s.startLAN(); err != nil || s.lan.active != nil {
		t.Fatal("no lease should fail closed", err)
	}
	for _, bad := range []lanRule{{"a", "b", 8000, false}, {"b", "a", 8000, true}, {"b", "a", 9999, false}} {
		denied := p
		denied.Rules = []lanRule{bad}
		s.setLANPolicy(&denied)
		if s.lan.active != nil {
			t.Fatal("invalid authorization", bad)
		}
	}
	if cfg, _ := p.filter(*server, c.lan.publicKey); len(cfg.Ports) != 0 {
		t.Fatal("wrong local key")
	}
	s.setLANPolicy(&p)
	cp := p
	cp.Self = "b"
	c.setLANPolicy(&cp)
	if s.lan.active == nil || c.lan.active == nil {
		t.Fatal(s.lan.lastError, c.lan.lastError)
	}
	if s.lan.systemReady() || !c.lan.systemReady() {
		t.Fatal("only a managed outbound port can enable the interface")
	}
	if e := c.lan.active.AttachInterface(func(ip netip.Addr, peers []netip.Addr, mtu int) (tun.Device, error) {
		d, _, err := netstack.CreateNetTUN([]netip.Addr{ip}, nil, mtu)
		return d, err
	}); e != nil {
		t.Fatal(e)
	}
	done := c.lan.active.InterfaceDone()
	conn, e := net.DialTimeout("tcp", f, 2*time.Second)
	if e != nil {
		t.Fatal(e)
	}
	defer conn.Close()
	echo := func() {
		conn.SetDeadline(time.Now().Add(12 * time.Second))
		if _, e := conn.Write([]byte("go")); e != nil {
			t.Fatal(e)
		}
		var got [2]byte
		if _, e := io.ReadFull(conn, got[:]); e != nil || string(got[:]) != "go" {
			t.Fatal("echo", e)
		}
	}
	echo()
	s.setLANPolicy(&p)
	c.setLANPolicy(&cp)
	echo()
	if c.lan.active.InterfaceDone() != done {
		t.Fatal("unchanged grant interrupted the interface")
	}
	deny := cp
	deny.Rules = nil
	c.setLANPolicy(&deny)
	if c.lan.systemReady() {
		t.Fatal("ready after revoke")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("interface stayed open after revoke")
	}
	conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, e = conn.Read(make([]byte, 1)); e == nil {
		t.Fatal("session not closed")
	} else if n, ok := e.(net.Error); ok && n.Timeout() {
		t.Fatal("session hung")
	}
	if next, e := net.DialTimeout("tcp", f, time.Second); e == nil {
		next.Close()
		t.Fatal("new connection accepted")
	}
	c.setLANPolicy(&cp)
	if c.lan.active == nil {
		t.Fatal("not restored")
	}
	c.Lock()
	c.expireLANPolicy()
	c.Unlock()
	if c.lan.active != nil {
		t.Fatal("expired authorization")
	}
	s.setLANPolicy(nil)
	if s.lan.active != nil {
		t.Fatal("revoked server")
	}
}
