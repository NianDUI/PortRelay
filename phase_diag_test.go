package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPhaseLocalDiag(t *testing.T) {
	dir := os.Getenv("PORTRELAY_TEST_CLIENT")
	if dir == "" {
		t.Skip()
	}
	b, e := os.ReadFile(filepath.Join(dir, "client.json"))
	if e != nil {
		t.Fatal(e)
	}
	cfg, e := parseConfig(b)
	if e != nil {
		t.Fatal(e)
	}
	tc, e := identity(dir, "client")
	if e != nil {
		t.Fatal(e)
	}
	for _, n := range cfg.Relays {
		if n.Disabled || n.Control == 0 {
			continue
		}
		t.Run(n.Host, func(t *testing.T) {
			t.Parallel()
			d := net.Dialer{Timeout: 6 * time.Second}
			if e := configureDialer(&d, n.Interface); e != nil {
				t.Fatal(e)
			}
			for i := 0; i < 2; i++ {
				ctx, stop := context.WithTimeout(context.Background(), 12*time.Second)
				start := time.Now()
				conn, e := d.DialContext(ctx, "tcp", net.JoinHostPort(n.Host, fmt.Sprint(n.Control)))
				tcp := time.Since(start).Milliseconds()
				if e != nil {
					t.Log("TCP", tcp, e)
					stop()
					continue
				}
				c := tc.Clone()
				c.NextProtos = []string{controlALPN}
				client := tls.Client(conn, c)
				e = client.HandshakeContext(ctx)
				t.Log("TCP", tcp, "TLS", time.Since(start).Milliseconds()-tcp, e)
				client.Close()
				stop()
			}
		})
	}
}
