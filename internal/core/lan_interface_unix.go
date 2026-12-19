//go:build android || (darwin && !ios)

package core

import (
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/tun"
)

// A native adapter may pass exactly one descriptor. It cannot supply the
// addresses or change the permissions selected by the manager.
func init() {
	startNativeLAN = func(m *manager) func() {
		path := filepath.Join(filepath.Dir(m.path), nativeSocketName)
		if !nativeDirectory(filepath.Dir(path)) {
			return func() {}
		}
		if st, err := os.Lstat(path); err == nil && st.Mode()&os.ModeSocket != 0 {
			os.Remove(path)
		}
		l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			return func() {}
		}
		if os.Chmod(path, 0600) != nil {
			l.Close()
			return func() {}
		}
		m.lan.platform = nativePlatform
		m.lan.helperReady = nativeHelperReady()
		go func() {
			for {
				c, e := l.AcceptUnix()
				if e != nil {
					return
				}
				go m.nativeVPN(c)
			}
		}()
		return func() { l.Close() }
	}
}

func nativeDescriptor(c *net.UnixConn) (int, error) {
	var b [1]byte
	control := make([]byte, unix.CmsgSpace(4))
	n, k, flags, _, err := c.ReadMsgUnix(b[:], control)
	if err != nil {
		return -1, err
	}
	messages, err := unix.ParseSocketControlMessage(control[:k])
	if err != nil {
		return -1, err
	}
	var fds []int
	for i := range messages {
		rights, e := unix.ParseUnixRights(&messages[i])
		if e == nil {
			fds = append(fds, rights...)
		}
	}
	if flags&unix.MSG_CTRUNC != 0 || n != 1 || b[0] != 1 || len(fds) != 1 {
		for _, fd := range fds {
			unix.Close(fd)
		}
		return -1, errors.New("无效 VPN 文件描述符")
	}
	unix.CloseOnExec(fds[0])
	return fds[0], nil
}

func (m *manager) nativeVPN(c *net.UnixConn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(nativeTimeout))
	raw, e := c.SyscallConn()
	if e != nil {
		return
	}
	trusted := false
	if raw.Control(func(fd uintptr) {
		trusted = nativePeer(int(fd))
	}) != nil || !trusted {
		return
	}
	m.serveNativeVPN(c, nativeDevice)
}

func (m *manager) serveNativeVPN(c *net.UnixConn, open func(*os.File, int) (tun.Device, error)) {
	m.Lock()
	active := m.lan.active
	cfg := m.lan.effective
	ready := m.lan.systemReady() && active.InterfaceDone() == nil
	m.Unlock()
	var peers []string
	for _, r := range cfg.Ports {
		if !r.Share && !slices.Contains(peers, r.Peer) {
			peers = append(peers, r.Peer)
		}
	}
	if !ready || len(peers) == 0 {
		json.NewEncoder(c).Encode(map[string]string{"error": "请先开启受管虚拟局域网并授权至少一条访问规则"})
		return
	}
	if json.NewEncoder(c).Encode(map[string]any{"local": cfg.IP, "peers": peers}) != nil {
		return
	}
	if nativePlatform == "darwin" {
		// The user may have left the confirmation prompt open. Check the same
		// lease again before the helper is allowed to allocate any resources.
		var confirm [1]byte
		if n, err := c.Read(confirm[:]); err != nil || n != 1 || confirm[0] != 2 {
			return
		}
		m.Lock()
		current := active == m.lan.active && m.lan.systemReady() && active.InterfaceDone() == nil
		m.Unlock()
		if !current {
			return
		}
		if _, err := c.Write([]byte{2}); err != nil {
			return
		}
	}
	fd, e := nativeDescriptor(c)
	if e != nil {
		return
	}
	defer func() {
		if fd >= 0 {
			unix.Close(fd)
		}
	}()
	m.Lock()
	if active != m.lan.active || !time.Now().Before(m.lan.until) {
		m.Unlock()
		return
	}
	e = active.AttachInterface(func(local netip.Addr, targets []netip.Addr, mtu int) (tun.Device, error) {
		if local.String() != cfg.IP || len(targets) != len(peers) {
			return nil, errors.New("授权已变更")
		}
		for i, ip := range targets {
			if ip.String() != peers[i] {
				return nil, errors.New("授权已变更")
			}
		}
		if err := unix.SetNonblock(fd, true); err != nil {
			return nil, err
		}
		file := os.NewFile(uintptr(fd), "portrelay-vpn")
		fd = -1
		return open(file, mtu)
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
	if _, e = c.Write([]byte{1}); e != nil {
		return
	}
	if nativePlatform == "darwin" {
		// The privileged helper exits immediately after handoff. Lifetime is
		// controlled by local disconnect, revocation or core shutdown.
		c.Close()
		select {
		case <-done:
		case <-m.ctx.Done():
		}
		return
	}
	c.SetDeadline(time.Time{})
	go func() {
		select {
		case <-done:
			c.Close()
		case <-m.ctx.Done():
			c.Close()
		}
	}()
	var b [1]byte
	c.Read(b[:])
}
