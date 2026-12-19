package core

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/tun"
)

const nativePlatform = "android"
const nativeSocketName = "vpn.sock"
const nativeTimeout = 15 * time.Second

func nativeDirectory(string) bool { return true }
func nativePeer(fd int) bool {
	cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	return err == nil && cred.Uid == uint32(os.Getuid())
}
func nativeDevice(file *os.File, mtu int) (tun.Device, error) {
	return &androidTun{file: file, mtu: mtu, events: make(chan tun.Event)}, nil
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

func nativeHelperReady() bool { return true }
