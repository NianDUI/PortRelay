// Local-only compatibility experiments. No PortRelay configuration or listeners.
package transport

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestUDP(t *testing.T) {
	s, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	check(t, err)
	defer s.Close()
	c, err := net.DialUDP("udp4", nil, s.LocalAddr().(*net.UDPAddr))
	check(t, err)
	defer c.Close()
	deadline := time.Now().Add(5 * time.Second)
	check(t, s.SetDeadline(deadline))
	check(t, c.SetDeadline(deadline))
	for _, size := range []int{64, 512, 1200, 1400} {
		data := make([]byte, size)
		buf := make([]byte, 2048)
		for i := 0; i < 32; i++ {
			_, err = rand.Read(data)
			check(t, err)
			_, err = c.Write(data)
			check(t, err)
			n, from, err := s.ReadFromUDP(buf)
			check(t, err)
			_, err = s.WriteToUDP(buf[:n], from)
			check(t, err)
			n, err = c.Read(buf)
			check(t, err)
			if !bytes.Equal(data, buf[:n]) {
				t.Fatal("datagram mismatch")
			}
		}
		t.Logf("%d bytes: 32/32", size)
	}
}

func TestQUIC(t *testing.T) {
	// Reuse the Go test server's ephemeral test environment and public test cert.
	fixture := httptest.NewTLSServer(nil)
	defer fixture.Close()
	roots := x509.NewCertPool()
	roots.AddCert(fixture.Certificate())
	server := &tls.Config{Certificates: fixture.TLS.Certificates, NextProtos: []string{"lab-v1"}, MinVersion: tls.VersionTLS13}
	client := &tls.Config{RootCAs: roots, NextProtos: server.NextProtos, MinVersion: tls.VersionTLS13}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	l, err := quic.ListenAddr("127.0.0.1:0", server, nil)
	check(t, err)
	defer l.Close()
	c, err := quic.DialAddr(ctx, l.Addr().String(), client, nil)
	check(t, err)
	defer c.CloseWithError(0, "")
	s, err := l.Accept(ctx)
	check(t, err)
	defer s.CloseWithError(0, "")
	data := make([]byte, 1<<20)
	_, err = rand.Read(data)
	check(t, err)
	for i := 0; i < 2; i++ {
		stream, err := c.OpenStreamSync(ctx)
		check(t, err)
		done := make(chan error, 1)
		go func() {
			_, e := stream.Write(data)
			if e == nil {
				e = stream.Close()
			}
			done <- e
		}()
		in, err := s.AcceptStream(ctx)
		check(t, err)
		deadline, _ := ctx.Deadline()
		check(t, in.SetReadDeadline(deadline))
		got, err := io.ReadAll(io.LimitReader(in, int64(len(data)+1)))
		check(t, err)
		check(t, <-done)
		if !bytes.Equal(data, got) {
			t.Fatal("stream mismatch")
		}
		check(t, in.Close())
	}
	t.Log("two 1 MiB streams verified on one connection")
}

func TestCompression(t *testing.T) {
	random := make([]byte, 1<<20)
	_, err := rand.Read(random)
	check(t, err)
	for name, data := range map[string][]byte{"random": random, "repetitive": bytes.Repeat([]byte("0123456789abcdef"), 65536)} {
		var out bytes.Buffer
		w, err := flate.NewWriter(&out, flate.BestSpeed)
		check(t, err)
		_, err = w.Write(data)
		check(t, err)
		check(t, w.Close())
		t.Logf("%s: %d -> %d", name, len(data), out.Len())
		r := flate.NewReader(&out)
		got, err := io.ReadAll(io.LimitReader(r, int64(len(data)+1)))
		check(t, err)
		check(t, r.Close())
		if !bytes.Equal(got, data) {
			t.Fatal("compression mismatch")
		}
	}
}
