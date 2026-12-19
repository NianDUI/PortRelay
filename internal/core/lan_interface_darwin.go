//go:build darwin && !ios

package core

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/tun"
)

const nativePlatform = "darwin"
const nativeSocketName = "lan-utun.sock"
const nativeTimeout = 90 * time.Second

// Only the installed app's private directory offers a system interface.
// Portable clients and isolated test clients keep their loopback mappings.
func nativeDirectory(path string) bool {
	home, err := os.UserHomeDir()
	abs, e := filepath.Abs(path)
	if err != nil || e != nil || abs != filepath.Join(home, "Library", "Application Support", "PortRelay") {
		return false
	}
	var st unix.Stat_t
	return unix.Lstat(abs, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR && st.Uid == uint32(os.Getuid()) && st.Mode&0022 == 0
}
func nativePeer(fd int) bool {
	cred, e := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	return e == nil && cred.Uid == 0
}

func nativeDevice(file *os.File, mtu int) (tun.Device, error) {
	// The helper already set the MTU. Passing zero avoids a privileged ioctl.
	d, e := tun.CreateTUNFromFile(file, 0)
	if e != nil {
		return nil, e
	}
	if value, e := d.MTU(); e != nil || value != mtu {
		d.Close()
		return nil, errors.New("系统网卡 MTU 不匹配")
	}
	// The route listener must never block while the network is changing.
	go func() {
		for range d.Events() {
		}
	}()
	return d, nil
}

// Availability hint only. The desktop and web UI never launch an executable
// or script with administrator privileges.
func nativeHelperReady() bool {
	return protectedHelper("/Library/PrivilegedHelperTools/local.portrelay.lan", unix.Lstat)
}
func protectedHelper(path string, stat func(string, *unix.Stat_t) error) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	for file := true; path != "/"; file = false {
		var st unix.Stat_t
		if stat(path, &st) != nil || st.Uid != 0 || st.Mode&0022 != 0 {
			return false
		}
		if file {
			if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0111 == 0 || st.Mode&06000 != 0 {
				return false
			}
		} else if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return false
		}
		path = filepath.Dir(path)
	}
	return true
}
