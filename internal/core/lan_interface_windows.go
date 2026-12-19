package core

import (
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"time"

	"golang.zx2c4.com/wireguard/tun"
	"portrelay/internal/winlan"
)

func init() {
	startNativeLAN = func(m *manager) func() {
		l, e := winlan.Listen()
		if e != nil {
			return func() {}
		}
		m.lan.platform = "windows"
		if path, err := winlan.HelperPath(); err == nil {
			info, err := os.Lstat(path)
			m.lan.helperReady = err == nil && info.Mode().IsRegular()
		}
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				if winlan.CheckHelper(c) != nil {
					c.Close()
					continue
				}
				go m.windowsVPN(c)
			}
		}()
		return func() { l.Close() }
	}
}

func (m *manager) windowsVPN(c net.Conn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(90 * time.Second))
	m.Lock()
	active := m.lan.active
	cfg := m.lan.effective
	ready := m.lan.systemReady() && active.InterfaceDone() == nil
	m.Unlock()
	if !ready {
		return
	}
	p := winlan.Plan{Local: netip.MustParseAddr(cfg.IP)}
	for _, r := range cfg.Ports {
		if !r.Share {
			p.Services = append(p.Services, winlan.Service{Peer: netip.MustParseAddr(r.Peer), Port: r.Remote, UDP: r.UDP})
		}
	}
	peers, e := p.Peers()
	if e != nil || json.NewEncoder(c).Encode(p) != nil {
		return
	}
	var signal [1]byte
	if n, e := c.Read(signal[:]); n != 1 || e != nil || signal[0] != 2 {
		return
	}
	m.Lock()
	valid := active == m.lan.active && m.lan.systemReady() && active.InterfaceDone() == nil
	m.Unlock()
	if !valid {
		return
	}
	if _, e = c.Write([]byte{2}); e != nil {
		return
	}
	if n, e := c.Read(signal[:]); n != 1 || e != nil || signal[0] != 1 {
		return
	}
	m.Lock()
	if active != m.lan.active || !m.lan.systemReady() || active.InterfaceDone() != nil {
		m.Unlock()
		return
	}
	c.SetReadDeadline(time.Time{})
	e = active.AttachInterface(func(local netip.Addr, targets []netip.Addr, mtu int) (tun.Device, error) {
		if mtu != winlan.MTU || local != p.Local || !slices.Equal(targets, peers) {
			return nil, fmt.Errorf("授权已更新")
		}
		return winlan.NewDevice(c), nil
	})
	done := active.InterfaceDone()
	m.Unlock()
	if e != nil {
		return
	}
	defer func() {
		m.Lock()
		defer m.Unlock()
		if m.lan.active == active && active.InterfaceDone() == done {
			active.DetachInterface()
		}
	}()
	c.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, e = c.Write([]byte{1}); e != nil {
		return
	}
	select {
	case <-done:
	case <-m.ctx.Done():
	}
}
