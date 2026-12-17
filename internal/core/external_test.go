package core

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNativeHTTPSMeasurement(t *testing.T) {
	body := make([]byte, 256<<10)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "example.com" {
			t.Errorf("unexpected Host %q", r.Host)
		}
		switch r.URL.Path {
		case "/short":
			w.Write(body[:1024])
			return
		case "/redirect":
			http.Redirect(w, r, "https://example.com/full", 302)
			return
		case "/compressed":
			w.Header().Set("Content-Encoding", "gzip")
		case "/full":
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		w.Write(body)
	}))
	defer srv.Close()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	trust := &tls.Config{RootCAs: roots}
	addr := srv.Listener.Addr().String()
	p := &pool{relay: relay{Host: "relay.invalid", Type: "tcp"}, client: &client{endpoints: []string{addr}}}
	m := &manager{path: filepath.Join(t.TempDir(), "client.json"), pools: []*pool{p}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	got, err := p.measureHTTPS(ctx, "https://example.com/full", trust)
	if err != nil || got.Mbps <= 0 || got.Method != "https" {
		t.Fatal(got, err)
	}
	for _, target := range []string{"http://example.com/full", "https://name:secret@example.com/full", "https://other.invalid/full", "https://example.com/redirect", "https://example.com/short", "https://example.com/compressed"} {
		if v, e := p.measureHTTPS(ctx, target, trust); e == nil || v.Mbps != 0 {
			t.Error(target, v, e)
		}
	}
	if m.externalModes()[p.Host] != "vless" {
		t.Fatal("legacy mode")
	}
	path := filepath.Join(filepath.Dir(m.path), "speed-helper.json")
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(fmt.Sprintf(`{"https":{%q:"https://example.com/full"}}`, addr))
	if m.externalModes()[p.Host] != "https" {
		t.Fatal("native mode")
	}
	if _, err = m.measureExternal(ctx, p, "https"); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatal("untrusted certificate", err)
	}
	if _, err = m.measureExternal(ctx, p, "vless"); err == nil || !strings.Contains(err.Error(), "重新确认") {
		t.Fatal("stale mode", err)
	}
	write("{")
	if m.externalModes()[p.Host] != "invalid" {
		t.Fatal("invalid settings")
	}
	if _, err = m.measureExternal(ctx, p, "https"); err == nil {
		t.Fatal("invalid settings accepted")
	}
}

func TestExternalPassivePeak(t *testing.T) {
	now := time.Now().Unix()
	p := &pool{relay: relay{Type: "tcp"}, meter: &capacity{}}
	for i := int64(1); i <= 5; i++ {
		p.meter.add(now-i, 125000, false)
	}
	p.learn(now)
	u := p.usage(now)
	if u.Peak != 1 || u.PeakAt != now || u.Mbps != 0 || u.At != 0 {
		t.Fatal(u)
	}
	if v := p.usage(now + 21600); v.Peak != 0 || v.PeakAt != 0 {
		t.Fatal(v)
	}
}
