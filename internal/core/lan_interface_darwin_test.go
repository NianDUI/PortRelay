//go:build darwin && !ios

package core

import (
	"encoding/json"
	"net"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"
	"portrelay/internal/lan"
)

func TestMacNativeSocket(t *testing.T) {
	// Unix domain socket paths on macOS are limited to 104 bytes.
	home, e := os.MkdirTemp("/tmp", "pr-")
	if e != nil {
		t.Fatal(e)
	}
	defer os.RemoveAll(home)
	t.Setenv("HOME", home)
	dir := filepath.Join(home, "Library", "Application Support", "PortRelay")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if nativeDirectory(home) || !nativeDirectory(dir) {
		t.Fatal("wrong directory accepted")
	}
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	if nativeDirectory(dir) {
		t.Fatal("writable directory accepted")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	m := &manager{path: filepath.Join(dir, "client.json"), ctx: t.Context()}
	closeListener := startNativeLAN(m)
	defer closeListener()
	if m.lan.platform != "darwin" {
		t.Fatal("native listener unavailable")
	}
	path := filepath.Join(dir, nativeSocketName)
	st, e := os.Stat(path)
	if e != nil || st.Mode().Perm() != 0600 {
		t.Fatal(st, e)
	}
	c, e := net.Dial("unix", path)
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(time.Second))
	var b [1]byte
	n, e := c.Read(b[:])
	if os.Getuid() != 0 && (n != 0 || e == nil) {
		t.Fatal("unprivileged caller accepted")
	}
	if te, ok := e.(net.Error); ok && te.Timeout() {
		t.Fatal("caller hung")
	}
}
func localSocketPair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	pair, e := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if e != nil {
		t.Fatal(e)
	}
	connection := func(fd int) *net.UnixConn {
		f := os.NewFile(uintptr(fd), "fixture")
		defer f.Close()
		c, e := net.FileConn(f)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { c.Close() })
		c.SetDeadline(time.Now().Add(2 * time.Second))
		return c.(*net.UnixConn)
	}
	return connection(pair[0]), connection(pair[1])
}

func TestNativeDescriptor(t *testing.T) {
	a, b := localSocketPair(t)
	r, w, e := os.Pipe()
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	defer w.Close()
	for _, mark := range []byte{0, 1} {
		if _, _, e = a.WriteMsgUnix([]byte{mark}, unix.UnixRights(int(r.Fd())), nil); e != nil {
			t.Fatal(e)
		}
		fd, e := nativeDescriptor(b)
		if mark == 0 {
			if e == nil {
				unix.Close(fd)
				t.Fatal("wrong marker")
			}
			continue
		}
		if e != nil {
			t.Fatal(e)
		}
		defer unix.Close(fd)
		if _, e = w.Write([]byte{42}); e != nil {
			t.Fatal(e)
		}
		var msg [1]byte
		if n, e := unix.Read(fd, msg[:]); n != 1 || e != nil || msg[0] != 42 {
			t.Fatal(n, e, msg)
		}
	}
}

// The OS interface is emulated. The socket protocol, FD handoff, authorization
// rechecks and disconnect API are the same ones used by the app.
func TestMacHandoff(t *testing.T) {
	key, e := lan.Key(filepath.Join(t.TempDir(), "local"))
	if e != nil {
		t.Fatal(e)
	}
	peer, e := lan.Key(filepath.Join(t.TempDir(), "peer"))
	if e != nil {
		t.Fatal(e)
	}
	u, e := net.ListenPacket("udp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	port := uint16(u.LocalAddr().(*net.UDPAddr).Port)
	u.Close()
	l := tcpTestListener(t)
	local := uint16(l.Addr().(*net.TCPAddr).Port)
	l.Close()
	cfg := lan.Config{IP: "10.91.1.2", Enabled: true, Managed: true, Listen: port, Peers: []lan.Peer{{IP: "10.91.1.1", PublicKey: lan.Public(peer)}}, Ports: []lan.Port{{Peer: "10.91.1.1", Local: local, Remote: 8000}}}
	active, e := lan.Start(t.Context(), cfg, key)
	if e != nil {
		t.Fatal(e)
	}
	defer active.Close()
	m := &manager{ctx: t.Context(), path: filepath.Join(t.TempDir(), "client.json"), lan: localLAN{active: active, platform: "darwin", effective: cfg, cfg: cfg, until: time.Now().Add(time.Minute)}}
	for _, stage := range []string{"before", "after", "success"} {
		a, b := localSocketPair(t)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer b.Close()
			m.serveNativeVPN(b, func(f *os.File, mtu int) (tun.Device, error) {
				defer f.Close()
				if stage != "success" {
					t.Error("accepted expired lease")
				}
				d, _, e := netstack.CreateNetTUN([]netip.Addr{netip.MustParseAddr(cfg.IP)}, nil, mtu)
				return d, e
			})
		}()
		var plan struct {
			Local string
			Peers []string
		}
		if e = json.NewDecoder(a).Decode(&plan); e != nil || plan.Local != cfg.IP || len(plan.Peers) != 1 || plan.Peers[0] != cfg.Peers[0].IP {
			t.Fatal(plan, e)
		}
		expire := func() { m.Lock(); m.lan.until = time.Time{}; m.Unlock() }
		if stage == "before" {
			expire()
		}
		if _, e = a.Write([]byte{2}); e != nil {
			t.Fatal(e)
		}
		var ack [1]byte
		if stage != "before" {
			if _, e = a.Read(ack[:]); e != nil || ack[0] != 2 {
				t.Fatal(e, ack)
			}
			if stage == "after" {
				expire()
			}
			f, e := os.Open(os.DevNull)
			if e != nil {
				t.Fatal(e)
			}
			_, _, e = a.WriteMsgUnix([]byte{1}, unix.UnixRights(int(f.Fd())), nil)
			f.Close()
			if e != nil {
				t.Fatal(e)
			}
		}
		n, e := a.Read(ack[:])
		if stage == "success" {
			if e != nil || n != 1 || ack[0] != 1 {
				t.Fatal(n, e, ack)
			}
			a.Close()
			m.Lock()
			attached := active.InterfaceDone() != nil
			m.Unlock()
			if !attached {
				t.Fatal("helper exit detached the interface")
			}
			w := httptest.NewRecorder()
			m.lanAPI(w, httptest.NewRequest("POST", "/api/lan?detach=1", nil))
			if w.Code != 200 {
				t.Fatal(w.Code)
			}
		} else if e == nil || n != 0 {
			t.Fatal(stage, "expired grant accepted")
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("handoff goroutine leaked")
		}
		if active.InterfaceDone() != nil {
			t.Fatal("interface still active")
		}
		m.lan.until = time.Now().Add(time.Minute)
	}
}

func TestProtectedHelper(t *testing.T) {
	for _, bad := range []string{"", "link", "uid", "mode", "setuid", "parent", "missing"} {
		ok := protectedHelper("/Library/PrivilegedHelperTools/local.portrelay.lan", func(path string, st *unix.Stat_t) error {
			st.Mode = unix.S_IFDIR | 0755
			if path == "/Library" && bad == "parent" {
				st.Mode |= 0020
			}
			if filepath.Base(path) == "local.portrelay.lan" {
				st.Mode = unix.S_IFREG | 0755
				switch bad {
				case "link":
					st.Mode = unix.S_IFLNK | 0755
				case "uid":
					st.Uid = 501
				case "mode":
					st.Mode |= 0002
				case "setuid":
					st.Mode |= 04000
				case "missing":
					return os.ErrNotExist
				}
			}
			return nil
		})
		if ok != (bad == "") {
			t.Fatal(bad, ok)
		}
	}
}
