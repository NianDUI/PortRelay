package core

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// Only exercise the explicitly selected, configured relay. Each lease probes
// the assigned data port with an empty route, without opening a business stream.
func TestControlBackupLive(t *testing.T) {
	path, host := os.Getenv("PORTRELAY_LIVE_CONFIG"), os.Getenv("PORTRELAY_LIVE_RELAY")
	if path == "" || host == "" {
		t.Skip("requires explicit client config and relay")
	}
	cfg, err := load(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range cfg.Relays {
		if cfg.Mode != "client" || r.Host != host || r.Disabled || r.Type == "tcp" || r.ControlBackup == 0 {
			continue
		}
		dir := filepath.Dir(path)
		tc, err := identity(dir, "client")
		if err != nil {
			t.Fatal(err)
		}
		pin := readNodeCert(dir, r.Host, tc.RootCAs)
		if len(pin) == 0 {
			t.Fatal("missing relay certificate")
		}
		tc.VerifyConnection = func(s tls.ConnectionState) error {
			if len(s.PeerCertificates) == 0 || !bytes.Equal(s.PeerCertificates[0].Raw, pin) {
				return errors.New("unexpected relay identity")
			}
			return nil
		}
		limit, _ := time.ParseDuration(cfg.RelayTimeout)
		if limit <= 0 {
			limit = timeout
		}
		cl := &client{cfg: tc, dialer: net.Dialer{Timeout: limit}}
		if err = configureDialer(&cl.dialer, r.Interface); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 4*limit)
		defer cancel()
		l := lease{node: r, ctx: ctx}
		defer l.release()
		main := net.JoinHostPort(r.Host, strconv.Itoa(r.Control))
		bind := cl.dialer.Control
		cl.dialer.Control = func(network, address string, fd syscall.RawConn) error {
			if address == main {
				return errors.New("simulated primary failure in test dialer")
			}
			if bind != nil {
				return bind(network, address, fd)
			}
			return nil
		}
		for _, want := range []int{r.ControlBackup, r.Control} {
			if _, err = l.acquire(cl); err != nil {
				t.Fatalf("expected %d: %v", want, err)
			}
			_, _, got := l.status()
			if got != want {
				t.Fatalf("expected control %d, got %d", want, got)
			}
			t.Logf("control %d: lease and data probe passed", got)
			cl.dialer.Control = bind
		}
		return
	}
	t.Fatal("no enabled managed relay with a backup port matches the selected host")
}
