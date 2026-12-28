package core

import (
	"context"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

func TestDirectTLSReply(t *testing.T) {
	for _, name := range []string{"late", "prompt", "upload", "partial", "cancel", "stale", "closed"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				client, peer := net.Pipe()
				defer client.Close()
				defer peer.Close()
				r := new(routeState)
				d := &directReply{Conn: client, route: r, ctx: ctx, wait: 3 * time.Second, retry: 15 * time.Second}
				defer d.stop()
				data := []byte{22, 3, 1, 0, 6, 1, 0, 0, 2, 3, 3}
				switch name {
				case "upload":
					data = []byte("one-way upload")
				case "partial":
					data = data[:7]
				}
				go io.Copy(io.Discard, peer)
				for _, part := range [][]byte{data[:2], data[2:6], data[6:]} {
					if _, err := d.Write(part); err != nil {
						t.Fatal(err)
					}
				}
				reply := func() {
					go peer.Write([]byte{42})
					var b [1]byte
					if _, err := io.ReadFull(d, b[:]); err != nil || b[0] != 42 {
						t.Fatal("reply lost", err)
					}
				}
				switch name {
				case "prompt":
					reply()
				case "cancel":
					cancel()
				case "stale":
					r.directState.Store(&directHealth{})
				case "closed":
					d.stop()
				}
				time.Sleep(4 * time.Second)
				synctest.Wait()
				if cooled := !r.directState.Load().ready(time.Now()); cooled != (name == "late") {
					t.Fatalf("cooldown = %v", cooled)
				}
				if name == "late" {
					reply()
					if !r.directState.Load().ready(time.Now()) {
						t.Fatal("reply did not restore direct routing")
					}
				}
			})
		})
	}
}
