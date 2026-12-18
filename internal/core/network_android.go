package core

import (
	"bytes"
	"context"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
)

// NetworkMonitor writes an AtomicFile from ConnectivityManager callbacks.
// Watch renames in the parent rather than holding a deleted inode open.
func init() {
	networkEvents = func(ctx context.Context) <-chan struct{} {
		path := os.Getenv("PORTRELAY_NETWORKS")
		if path == "" {
			return nil
		}
		fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
		if err != nil {
			return nil
		}
		f := os.NewFile(uintptr(fd), "network-monitor")
		if _, err = unix.InotifyAddWatch(fd, filepath.Dir(path), unix.IN_MOVED_TO|unix.IN_CLOSE_WRITE); err != nil {
			f.Close()
			return nil
		}
		out := make(chan struct{}, 1)
		go func() {
			defer f.Close()
			stop := context.AfterFunc(ctx, func() { f.Close() })
			defer stop()
			var buf [4096]byte
			name := append([]byte(filepath.Base(path)), 0)
			for {
				n, err := f.Read(buf[:])
				if err != nil {
					return
				}
				if bytes.Contains(buf[:n], name) {
					select {
					case out <- struct{}{}:
					default:
					}
				}
			}
		}()
		return out
	}
}
