package core

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestBackupConfig(t *testing.T) {
	for _, c := range []struct {
		primary, backup int
		ok              bool
	}{
		{31000, 0, true}, {31000, 31001, true}, {31000, 31000, false}, {31000, 32001, false}, {31000, 33000, false}, {31000, -1, false}, {31000, 65536, false}, {0, 31000, false},
	} {
		ports := fmt.Sprintf(`"control":%d,"controlBackup":%d,"ports":[32001,33000]`, c.primary, c.backup)
		for _, raw := range []string{
			`{"mode":"server","host":"127.0.0.1",` + ports + `,"routes":[{"name":"test","target":"127.0.0.1:40000"}]}`,
			`{"mode":"client","relays":[{"host":"127.0.0.1",` + ports + `}],"routes":[{"name":"test","listen":"127.0.0.1:41000"}]}`,
		} {
			if _, err := parseConfig([]byte(raw)); (err == nil) != c.ok {
				t.Fatalf("%s: %v", raw, err)
			}
		}
	}
}

func TestBackupDeadlineAndIdentity(t *testing.T) {
	const addr = "[::1]:32000"
	for _, kind := range []string{"ok", "timeout", "certificate", "cancel"} {
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		got, err := dialWithBackup(ctx, addr, 31999, 300*time.Millisecond, func(ctx context.Context, a string) (string, error) {
			calls++
			if calls == 1 {
				switch kind {
				case "timeout":
					<-ctx.Done()
					return "", ctx.Err()
				case "certificate":
					return "", &tls.CertificateVerificationError{Err: errors.New("wrong identity")}
				case "cancel":
					cancel()
					return "", ctx.Err()
				}
			}
			return a, ctx.Err()
		})
		cancel()
		switch kind {
		case "timeout":
			if err != nil || got != "[::1]:31999" || calls != 2 {
				t.Fatalf("fallback: %s %v", got, err)
			}
		case "ok":
			if err != nil || calls != 1 || got != addr {
				t.Fatal("primary skipped")
			}
		default:
			if err == nil || calls != 1 {
				t.Fatal("unexpected retry", kind)
			}
		}
	}
}

func TestPeerControlOverlap(t *testing.T) {
	const primary = "[::1]:32000"
	const backup = "[::1]:31999"
	for _, tc := range []struct {
		name               string
		main, alt, elapsed time.Duration
		winner             int
	}{
		{"fast primary", 100, 200, 100, 0},
		{"slow primary survives halfway", 1900, 2300, 1900, 0},
		{"backup wins", 2600, 700, 1200, 1},
		{"simultaneous success", 1200, 700, 1200, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				start := time.Now()
				var calls atomic.Int32
				x, a := net.Pipe()
				y, b := net.Pipe()
				defer a.Close()
				defer b.Close()
				got, err := dialPeerControl(ctx, primary, 31999, func(d context.Context, target string) (net.Conn, error) {
					calls.Add(1)
					end, _ := d.Deadline()
					if end.Sub(start) != 3*time.Second {
						t.Errorf("deadline shortened: %v", end.Sub(start))
					}
					// Deliberately finish after cancellation to test late result disposal.
					if target == primary {
						time.Sleep(tc.main * time.Millisecond)
						return x, nil
					}
					if target != backup || time.Since(start) != 500*time.Millisecond {
						t.Errorf("unexpected backup %s at %v", target, time.Since(start))
					}
					time.Sleep(tc.alt * time.Millisecond)
					return y, nil
				})
				if err != nil || got == nil || time.Since(start) != tc.elapsed*time.Millisecond {
					t.Fatalf("completed at %v: %v", time.Since(start), err)
				}
				if tc.winner == 0 && got != x || tc.winner == 1 && got != y {
					t.Fatal("wrong connection")
				}
				got.Close()
				if tc.elapsed < 500 {
					if calls.Load() != 1 {
						t.Fatal("unnecessary backup")
					}
					y.Close()
				} else if calls.Load() != 2 {
					t.Fatal("missing backup")
				}
				for _, c := range []net.Conn{a, b} {
					c.SetReadDeadline(start.Add(4 * time.Second))
					if _, err := c.Read(make([]byte, 1)); err != io.EOF {
						t.Fatal("unclosed connection", err)
					}
				}
			})
		})
	}
}

func TestPeerControlFailure(t *testing.T) {
	for _, kind := range []string{"refused", "certificate", "cancel", "deadline", "both"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				start := time.Now()
				var calls atomic.Int32
				refused := errors.New("refused")
				altErr := errors.New("backup unavailable")
				invalid := &tls.CertificateVerificationError{Err: errors.New("identity mismatch")}
				conn, err := dialPeerControl(ctx, "127.0.0.1:32000", 31999, func(d context.Context, a string) (net.Conn, error) {
					calls.Add(1)
					switch kind {
					case "certificate":
						return nil, invalid
					case "cancel":
						cancel()
						return nil, d.Err()
					case "deadline":
						<-d.Done()
						return nil, d.Err()
					}
					if a == "127.0.0.1:32000" {
						return nil, refused
					}
					if kind == "both" {
						return nil, altErr
					}
					c, p := net.Pipe()
					p.Close()
					return c, nil
				})
				if conn != nil {
					conn.Close()
				}
				switch kind {
				case "certificate":
					if calls.Load() != 1 || !errors.Is(err, invalid) {
						t.Fatal(err)
					}
				case "cancel":
					if calls.Load() != 1 || !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
				case "deadline":
					if calls.Load() != 2 || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
						t.Fatal(err)
					}
				case "both":
					if !errors.Is(err, refused) || !errors.Is(err, altErr) {
						t.Fatal(err)
					}
				default:
					if err != nil || conn == nil || time.Since(start) != 0 {
						t.Fatal("did not fail over immediately", err)
					}
				}
			})
		})
	}
}

func TestPeerHandshakeReordersOnlyFailedLinks(t *testing.T) {
	failed := failedLinks{}
	paths := []meshExit{{addr: "a", host: "a1"}, {addr: "b", host: "b1"}, {addr: "a", host: "a2"}, {addr: "c", host: "c1"}, {addr: "b", host: "b2"}}
	check := func(want string) {
		t.Helper()
		var got string
		for _, p := range paths {
			got += p.host
		}
		if got != want {
			t.Fatalf("path order %s, want %s", got, want)
		}
	}
	failed.reorder("a", errors.New("downstream unavailable"), paths)
	check("a1b1a2c1b2")
	failed.reorder("a", &peerHandshakeError{err: context.DeadlineExceeded}, paths)
	check("b1c1b2a1a2")
	failed.reorder("b", &peerHandshakeError{port: 32500, err: context.DeadlineExceeded}, paths)
	check("c1b1b2a1a2")
	failed.reorder("c", &peerHandshakeError{err: context.DeadlineExceeded}, paths)
	check("c1b1b2a1a2")
}
