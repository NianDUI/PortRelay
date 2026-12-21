package core

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"portrelay/internal/lan"
	"slices"
	"sync/atomic"
	"time"
)

// WireGuard remains the end-to-end security boundary. Only encrypted packets
// from the local WireGuard listener can enter the paired transport.
type lanLink struct {
	directBytes, relayBytes atomic.Uint64
	socket                  *net.UDPConn
	local                   *net.UDPAddr
	peer                    string
	node                    syncNode
	cert                    tls.Certificate
	relayed                 atomic.Bool
	direct                  atomic.Pointer[lanDirect]
	outbound                chan []byte
	rebind                  chan struct{}
}

func (l *lanLink) connect(ctx context.Context) (net.Conn, error) {
	c, err := openSync(ctx, l.node, l.cert)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	c.SetDeadline(time.Now().Add(25 * time.Second))
	var res syncResp
	err = syncWrite(c, syncReq{Op: "lanLink", ID: l.peer})
	if err == nil {
		err = syncRead(c, &res)
	}
	if err != nil || !res.Linked {
		c.Close()
		return nil, errors.New("未建立已授权的虚拟网络通道")
	}
	c.SetDeadline(time.Time{})
	return c, nil
}
func (l *lanLink) run(ctx context.Context) {
	defer l.socket.Close()
	stop := context.AfterFunc(ctx, func() { l.socket.Close() })
	defer stop()
	go l.readWire(ctx)
	// Keep WireGuard and its loopback endpoint alive while replacing
	// sockets bound to the previous network. Join both workers before
	// starting the next pair so old cleanup cannot clear the new state.
	for ctx.Err() == nil {
		active, cancel := context.WithCancel(ctx)
		done := make(chan struct{}, 2)
		go func() { l.discover(active); done <- struct{}{} }()
		go func() { l.relayLoop(active); done <- struct{}{} }()
		select {
		case <-ctx.Done():
		case <-l.rebind:
		}
		cancel()
		<-done
		<-done
	}
}

func (l *localLAN) networkChanged() {
	for _, link := range l.links {
		select {
		case link.rebind <- struct{}{}:
		default:
		}
	}
}

func (l *lanLink) relayLoop(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		c, err := l.connect(ctx)
		if err == nil {
			backoff = time.Second
			l.relayed.Store(true)
			l.pump(ctx, c)
			l.relayed.Store(false)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(20*time.Second, backoff*2)
	}
}
func wirePacket(b []byte) bool {
	if len(b) < 32 || len(b) > 1500 {
		return false
	}
	switch binary.LittleEndian.Uint32(b) {
	case 1:
		return len(b) == 148
	case 2:
		return len(b) == 92
	case 3:
		return len(b) == 64
	case 4:
		return true
	}
	return false
}
func (l *lanLink) readWire(ctx context.Context) {
	var b [1501]byte
	for ctx.Err() == nil {
		n, from, err := l.socket.ReadFromUDP(b[:])
		if err != nil {
			return
		}
		if from.Port != l.local.Port || !from.IP.Equal(l.local.IP) || !wirePacket(b[:n]) {
			continue
		}
		if d := l.direct.Load(); d != nil && d.send(b[:n]) {
			l.directBytes.Add(uint64(n))
			continue
		}
		if !l.relayed.Load() {
			continue
		}
		select {
		case l.outbound <- slices.Clone(b[:n]):
		default:
		}
	}
}
func (l *lanLink) pump(ctx context.Context, c net.Conn) {
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		var buf [1500]byte
		for {
			c.SetReadDeadline(time.Now().Add(65 * time.Second))
			if _, err := io.ReadFull(c, buf[:2]); err != nil {
				return
			}
			size := int(binary.BigEndian.Uint16(buf[:2]))
			if size == 0 {
				continue
			}
			if size > len(buf) || size < 32 {
				return
			}
			if _, err := io.ReadFull(c, buf[:size]); err != nil || !wirePacket(buf[:size]) {
				return
			}
			// When a peer loses UDP, reply on the paired relay before passing
			// its packet to WireGuard. Reset only a positive probe result.
			// A probe started in relay mode can still confirm recovery.
			if d := l.direct.Load(); d != nil {
				if last := d.last.Load(); last != 0 {
					d.last.CompareAndSwap(last, 0)
				}
			}
			if _, err := l.socket.WriteToUDP(buf[:size], l.local); err != nil {
				return
			}
		}
	}()
	defer func() { c.Close(); <-done }()
	keep := time.NewTicker(22 * time.Second)
	defer keep.Stop()
	var buf [1502]byte
	for {
		var b []byte
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case b = <-l.outbound:
		case <-keep.C:
		}
		binary.BigEndian.PutUint16(buf[:2], uint16(len(b)))
		copy(buf[2:], b)
		c.SetWriteDeadline(time.Now().Add(8 * time.Second))
		if _, err := c.Write(buf[:len(b)+2]); err != nil {
			return
		}
		l.relayBytes.Add(uint64(len(b)))
	}
}

func (m *manager) linkConfig(c lan.Config) (lan.Config, error) {
	dir := filepath.Dir(m.path)
	b, err := os.ReadFile(filepath.Join(dir, "sync-local.json"))
	var local localSync
	if err != nil || json.Unmarshal(b, &local) != nil || local.Pending || len(local.Nodes) == 0 {
		return c, errors.New("请先完成配对")
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "keys/client.crt"), filepath.Join(dir, "keys/client.key"))
	if err != nil {
		return c, err
	}
	if fingerprint(cert.Certificate[0]) != m.lan.policy.Self {
		return c, errors.New("本机身份与授权不符")
	}
	if len(c.Peers) > 32 {
		return c, errors.New("自动互联最多支持 32 台对端设备")
	}
	c.Peers = slices.Clone(c.Peers)
	m.lan.links = map[string]*lanLink{}
	for i, v := range c.Peers {
		var id string
		for _, member := range m.lan.policy.Members {
			if member.PublicKey == v.PublicKey && member.IP == v.IP {
				id = member.ID
				break
			}
		}
		if id == "" {
			return c, errors.New("未登记的对端")
		}
		socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return c, err
		}
		c.Peers[i].Endpoint = socket.LocalAddr().String()
		m.lan.links[v.IP] = &lanLink{local: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(c.Listen)}, socket: socket, peer: id, cert: cert, node: local.Nodes[0], outbound: make(chan []byte, 64), rebind: make(chan struct{}, 1)}
	}
	return c, nil
}
func (l *localLAN) stopLinks() {
	if l.cancel != nil {
		l.cancel()
		l.cancel = nil
	}
	for _, link := range l.links {
		link.socket.Close()
	}
	l.links = nil
}

type lanLinkView struct {
	RTT           float64 `json:",omitempty"`
	RelayReady    bool
	Misses        uint32 `json:",omitempty"`
	Status        string
	Direct, Relay uint64
}

func (l *localLAN) linkStatus() map[string]lanLinkView {
	out := map[string]lanLinkView{}
	for ip, v := range l.links {
		row := lanLinkView{Status: "等待对端", Direct: v.directBytes.Load(), Relay: v.relayBytes.Load(), RelayReady: v.relayed.Load()}
		if row.RelayReady {
			row.Status = "加密中转"
		}
		if d := v.direct.Load(); d != nil {
			row.Misses = d.misses.Load()
			if d.ready() {
				row.Status = "P2P 直连"
				row.RTT = float64(d.rttMicros.Load()) / 1000
			}
		}
		out[ip] = row
	}
	return out
}
