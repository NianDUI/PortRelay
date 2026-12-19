package core

import (
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"time"
)

// A relay is a rendezvous for two existing authenticated connections, never
// an outbound dial. A peer must request the exact inverse pair independently.
type lanPair struct{ local, peer string }
type lanWait struct {
	done   chan struct{}
	paired chan *tls.Conn
}

func (h *syncHub) canPair(pair lanPair) bool {
	owner := fingerprint(h.owner)
	if !h.primary() || pair.local == pair.peer {
		return false
	}
	for _, id := range []string{pair.local, pair.peer} {
		if h.data.LANKeys[id] == "" || id != owner && !h.trusted(id) {
			return false
		}
	}
	for _, r := range h.data.LANRules {
		if r.From == pair.local && r.To == pair.peer || r.From == pair.peer && r.To == pair.local {
			return true
		}
	}
	return false
}
func (h *syncHub) serveLANRelay(c *tls.Conn, raw []byte, id string) {
	p := lanPair{fingerprint(raw), id}
	inverse := lanPair{id, p.local}
	h.Lock()
	if !certValid(raw, false) || !h.canPair(p) || h.lanWait[p] != nil || h.lanConnected[p] {
		h.Unlock()
		syncWrite(c, syncResp{Error: "虚拟网络通道未授权或已连接"})
		return
	}
	if h.lanWait == nil {
		h.lanWait = map[lanPair]*lanWait{}
		h.lanConnected = map[lanPair]bool{}
	}
	if other := h.lanWait[inverse]; other != nil {
		delete(h.lanWait, inverse)
		h.lanConnected[p], h.lanConnected[inverse] = true, true
		other.paired <- c
		h.Unlock()
		// The waiting side owns both streams until shutdown.
		<-other.done
		return
	}
	wait := &lanWait{done: make(chan struct{}), paired: make(chan *tls.Conn, 1)}
	h.lanWait[p] = wait
	h.Unlock()
	var remote *tls.Conn
	select {
	case remote = <-wait.paired:
	case <-time.After(20 * time.Second):
	case <-drain:
	}
	if remote == nil {
		h.Lock()
		if h.lanWait[p] == wait {
			delete(h.lanWait, p)
			h.Unlock()
			return
		}
		h.Unlock()
		remote = <-wait.paired
	}
	defer func() {
		c.Close()
		remote.Close()
		h.Lock()
		delete(h.lanConnected, p)
		delete(h.lanConnected, inverse)
		h.Unlock()
		close(wait.done)
	}()
	if syncWrite(c, syncResp{Linked: true}) != nil || syncWrite(remote, syncResp{Linked: true}) != nil {
		return
	}
	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		defer func() { done <- struct{}{} }()
		var buf [1502]byte
		for {
			src.SetReadDeadline(time.Now().Add(65 * time.Second))
			if _, err := io.ReadFull(src, buf[:2]); err != nil {
				return
			}
			n := int(binary.BigEndian.Uint16(buf[:2]))
			if n > len(buf)-2 {
				return
			}
			if _, err := io.ReadFull(src, buf[2:n+2]); err != nil || n != 0 && !wirePacket(buf[2:n+2]) {
				return
			}
			dst.SetWriteDeadline(time.Now().Add(8 * time.Second))
			if _, err := dst.Write(buf[:n+2]); err != nil {
				return
			}
		}
	}
	go pipe(c, remote)
	go pipe(remote, c)
	for {
		h.Lock()
		valid, changed := h.canPair(p), h.changed
		h.Unlock()
		if !valid {
			return
		}
		select {
		case <-done:
			return
		case <-drain:
			return
		case <-changed:
		}
	}
}
