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

// The foreground VpnService is the only component that may request Android
// VPN consent. The core receives one descriptor over an app-private socket.
func init() {
	startNativeLAN = func(m *manager) func() {
		path := filepath.Join(filepath.Dir(m.path), "vpn.sock")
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
		go func() {
			for {
				c, e := l.AcceptUnix()
				if e != nil {
					return
				}
				go m.androidVPN(c)
			}
		}()
		return func() { l.Close() }
	}
}

func androidDescriptor(c *net.UnixConn) (int, error) {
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

func (m *manager) androidVPN(c *net.UnixConn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(15 * time.Second))
	raw, e := c.SyscallConn()
	if e != nil {
		return
	}
	trusted := false
	if raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		trusted = err == nil && cred.Uid == uint32(os.Getuid())
	}) != nil || !trusted {
		return
	}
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
	fd, e := androidDescriptor(c)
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
		return &androidTun{file: file, mtu: mtu, events: make(chan tun.Event)}, nil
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

type androidTun struct {
	file   *os.File
	mtu    int
	events chan tun.Event
}

func (t *androidTun) Read(bufs [][]byte, sizes []int, off int) (int, error) {
	n, e := t.file.Read(bufs[0][off:])
	if e != nil {
		return 0, e
	}
	sizes[0] = n
	return 1, nil
}
func (t *androidTun) Write(bufs [][]byte, off int) (int, error) {
	for i, b := range bufs {
		if _, e := t.file.Write(b[off:]); e != nil {
			return i, e
		}
	}
	return len(bufs), nil
}
func (t *androidTun) File() *os.File           { return t.file }
func (t *androidTun) Name() (string, error)    { return "PortRelay", nil }
func (t *androidTun) MTU() (int, error)        { return t.mtu, nil }
func (t *androidTun) Events() <-chan tun.Event { return t.events }
func (t *androidTun) Close() error             { close(t.events); return t.file.Close() }
func (t *androidTun) BatchSize() int           { return 1 }
