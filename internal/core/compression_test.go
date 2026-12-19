package core

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

type wireBuffer struct {
	net.Conn
	data bytes.Buffer
}

func (w *wireBuffer) Write(b []byte) (int, error) { return w.data.Write(b) }
func (w *wireBuffer) Read(b []byte) (int, error)  { return w.data.Read(b) }

func TestPackedBlocks(t *testing.T) {
	random := make([]byte, 1<<20)
	rand.Read(random)
	for name, body := range map[string][]byte{"text": bytes.Repeat([]byte("log: 1234567890\n"), 65536), "random": random, "tiny": []byte("a")} {
		t.Run(name, func(t *testing.T) {
			buf := new(wireBuffer)
			var savings atomic.Int64
			c := pack(buf, &savings)
			if n, err := c.Write(body); err != nil || n != len(body) {
				t.Fatal(n, err)
			}
			wire := buf.data.Len()
			if name == "text" && wire >= len(body)/4 || name == "random" && wire > len(body)+128 || savings.Load() != int64(len(body)-wire) {
				t.Fatal(wire, savings.Load())
			}
			t.Logf("plain=%d framed=%d", len(body), wire)
			out, err := io.ReadAll(c)
			if err != nil || !bytes.Equal(out, body) || savings.Load() != int64(2*(len(body)-wire)) {
				t.Fatal(err, len(out), savings.Load())
			}
		})
	}
}
func TestPackedMalformed(t *testing.T) {
	buf := new(wireBuffer)
	if _, err := pack(buf, nil).Write(make([]byte, blockLimit)); err != nil {
		t.Fatal(err)
	}
	frame := buf.data.Bytes()
	small := bytes.Clone(frame)
	binary.BigEndian.PutUint16(small, 1024)
	extra := append(bytes.Clone(frame), 0)
	binary.BigEndian.PutUint16(extra[2:], uint16(len(extra)-4))
	trunc := bytes.Clone(frame[:len(frame)-1])
	binary.BigEndian.PutUint16(trunc[2:], uint16(len(trunc)-4))
	for i, b := range [][]byte{{0}, {0, 0, 0, 0}, {0, 1, 0, 2}, {128, 1, 0, 1}, {0, 2, 0, 2, 1}, {0, 4, 0, 1, 3}, small, extra, trunc} {
		if out, _, err := readBlock(bytes.NewReader(b)); err == nil || len(out) != 0 {
			t.Fatalf("accepted %d", i)
		}
	}
}
func TestPackedRelay(t *testing.T) {
	for _, kind := range []string{"TLS", "legacy", "QUIC", "off"} {
		t.Run(kind, func(t *testing.T) {
			dir := testKeys(t)
			target := dualEcho(t)
			node := testRelayWithPacking(t, dir, target, kind == "QUIC", kind != "legacy")
			r := route{Name: "echo", Protocol: "both", Compress: kind != "off"}
			if kind == "QUIC" {
				r.Transport = "auto"
			}
			m, addr := testManager(t, dir, r, node)
			udp := testConn(t, "udp", addr)
			assertPacket(t, udp, []byte("UDP unchanged"))
			c := testConn(t, "tcp", addr).(*net.TCPConn)
			c.SetDeadline(time.Now().Add(8 * time.Second))
			data := bytes.Repeat([]byte("abcdefgh"), 8192)
			if _, err := c.Write(data); err != nil {
				t.Fatal(err)
			}
			echo := make([]byte, len(data))
			if _, err := io.ReadFull(c, echo); err != nil || !bytes.Equal(echo, data) {
				t.Fatal(err)
			}
			m.Lock()
			var tcp flowView
			for _, f := range m.flows {
				v := f.view(false, false)
				if v.Protocol == "tcp" {
					tcp = v
				} else if v.Packed {
					m.Unlock()
					t.Fatal("unexpected UDP compression")
				}
			}
			m.Unlock()
			expected := kind == "TLS" || kind == "QUIC"
			if tcp.ID == "" || tcp.Packed != expected || expected && tcp.Saved <= 0 || (tcp.Transport == "QUIC") != (kind == "QUIC") {
				t.Fatalf("%+v", tcp)
			}
			if err := c.CloseWrite(); err != nil {
				t.Fatal(err)
			}
			if b, err := io.ReadAll(c); err != nil || len(b) != 0 {
				t.Fatal(err, len(b))
			}
		})
	}
}
