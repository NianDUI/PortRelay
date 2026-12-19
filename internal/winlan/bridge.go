// Package winlan connects an explicitly approved Windows adapter to the
// restricted service stack. No network listener is involved.
package winlan

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"

	"golang.zx2c4.com/wireguard/tun"
)

const MTU = 1280

type Service struct {
	Peer netip.Addr
	Port uint16
	UDP  bool
}
type Plan struct {
	Local    netip.Addr
	Services []Service
}

func (p Plan) Peers() ([]netip.Addr, error) {
	pool := netip.MustParsePrefix("10.91.1.0/24")
	ok := func(ip netip.Addr) bool { return pool.Contains(ip) && ip.As4()[3] != 0 && ip.As4()[3] != 255 }
	if !ok(p.Local) || len(p.Services) == 0 || len(p.Services) > 512 {
		return nil, errors.New("本机地址或授权数量无效")
	}
	var out []netip.Addr
	seen := map[netip.Addr]bool{}
	for _, s := range p.Services {
		if !ok(s.Peer) || s.Peer == p.Local || s.Port == 0 {
			return nil, errors.New("对端不在受管地址池内或端口无效")
		}
		if !seen[s.Peer] {
			out = append(out, s.Peer)
			seen[s.Peer] = true
		}
	}
	return out, nil
}

// PacketDevice is a bounded, length-prefixed byte stream over a local pipe.
type PacketDevice struct {
	net.Conn
	events chan tun.Event
	stop   sync.Once
}

func NewDevice(c net.Conn) *PacketDevice         { return &PacketDevice{Conn: c, events: make(chan tun.Event)} }
func (*PacketDevice) File() *os.File             { return nil }
func (*PacketDevice) Name() (string, error)      { return "PortRelay", nil }
func (*PacketDevice) MTU() (int, error)          { return MTU, nil }
func (d *PacketDevice) Events() <-chan tun.Event { return d.events }
func (*PacketDevice) BatchSize() int             { return 1 }
func (d *PacketDevice) Close() error {
	d.stop.Do(func() { d.Conn.Close(); close(d.events) })
	return nil
}
func (d *PacketDevice) Read(bufs [][]byte, sizes []int, off int) (int, error) {
	var h [2]byte
	if _, e := io.ReadFull(d.Conn, h[:]); e != nil {
		return 0, e
	}
	n := int(binary.BigEndian.Uint16(h[:]))
	if n < 20 || n > MTU || n > len(bufs[0])-off {
		return 0, errors.New("网卡数据包长度无效")
	}
	if _, e := io.ReadFull(d.Conn, bufs[0][off:off+n]); e != nil {
		return 0, e
	}
	sizes[0] = n
	return 1, nil
}
func (d *PacketDevice) Write(bufs [][]byte, off int) (int, error) {
	var frame [MTU + 2]byte
	for i, b := range bufs {
		n := len(b) - off
		if n < 20 || n > MTU {
			return i, io.ErrShortBuffer
		}
		binary.BigEndian.PutUint16(frame[:], uint16(n))
		copy(frame[2:], b[off:])
		d.Conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if _, e := d.Conn.Write(frame[:n+2]); e != nil {
			d.Close()
			return i, e
		}
	}
	return len(bufs), nil
}

// Only allow responses to flows actually emitted by the local OS. The
// unprivileged worker cannot choose arbitrary source/destination tuples.
type flow struct {
	Service
	localPort uint16
}
type filter struct {
	local   netip.Addr
	allowed map[Service]bool
	mu      sync.Mutex
	sent    map[flow]time.Time
}

func newFilter(p Plan) *filter {
	f := &filter{local: p.Local, allowed: map[Service]bool{}, sent: map[flow]time.Time{}}
	for _, s := range p.Services {
		f.allowed[s] = true
	}
	return f
}
func (f *filter) accept(b []byte, reply bool, now time.Time) bool {
	if len(b) < 28 || len(b) > MTU || b[0] != 0x45 || int(binary.BigEndian.Uint16(b[2:])) != len(b) || binary.BigEndian.Uint16(b[6:])&0xbfff != 0 {
		return false
	}
	udp := b[9] == 17
	if udp {
		if int(binary.BigEndian.Uint16(b[24:])) != len(b)-20 {
			return false
		}
	} else if b[9] != 6 || len(b) < 40 || b[32]>>4 < 5 || 20+int(b[32]>>4)*4 > len(b) {
		return false
	}
	src, dst := netip.AddrFrom4([4]byte(b[12:])), netip.AddrFrom4([4]byte(b[16:]))
	a, z := binary.BigEndian.Uint16(b[20:]), binary.BigEndian.Uint16(b[22:])
	if reply {
		src, dst, a, z = dst, src, z, a
	}
	k := flow{Service{dst, z, udp}, a}
	if src != f.local || a == 0 || !f.allowed[k.Service] {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if reply && !f.sent[k].After(now) {
		return false
	}
	if _, ok := f.sent[k]; !ok && len(f.sent) >= 4096 {
		for key, until := range f.sent {
			if !until.After(now) {
				delete(f.sent, key)
			}
		}
		if len(f.sent) >= 4096 {
			return false
		}
	}
	f.sent[k] = now.Add(5 * time.Minute)
	return true
}

// Bridge owns both devices and waits for both directions to stop.
func Bridge(osDev tun.Device, pipe *PacketDevice, p Plan) error {
	if _, e := p.Peers(); e != nil {
		pipe.Close()
		osDev.Close()
		return e
	}
	f := newFilter(p)
	done := make(chan error, 2)
	copyPackets := func(src, dst tun.Device, reply bool) {
		buf := make([]byte, MTU+1)
		size := make([]int, 1)
		for {
			n, e := src.Read([][]byte{buf}, size, 0)
			if e != nil {
				done <- e
				return
			}
			if n != 1 || size[0] < 0 || size[0] > len(buf) {
				done <- fmt.Errorf("异常网卡帧")
				return
			}
			b := buf[:size[0]]
			if !f.accept(b, reply, time.Now()) {
				continue
			}
			if _, e = dst.Write([][]byte{b}, 0); e != nil {
				done <- e
				return
			}
		}
	}
	go copyPackets(osDev, pipe, false)
	go copyPackets(pipe, osDev, true)
	first := <-done
	pipe.Close()
	osDev.Close()
	<-done
	return first
}
