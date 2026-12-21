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
	done, paired, replaced chan struct{}
	remote                 *tls.Conn // guarded by the hub lock until paired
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
	if !certValid(raw, false) || !h.canPair(p) {
		h.Unlock()
		syncWrite(c, syncResp{Error: "虚拟网络通道未授权"})
		return
	}
	if h.lanWait == nil {
		h.lanWait = map[lanPair]*lanWait{}
	}
	// A network change can strand the old TCP session without FIN/RST.
	// Only a newly authenticated endpoint of this exact pair can retire it.
	// Both directions of an active pair point at the same owner.
	if old := h.lanWait[p]; old != nil {
		delete(h.lanWait, p)
		if h.lanWait[inverse] == old {
			delete(h.lanWait, inverse)
		}
		close(old.replaced)
	}
	if other := h.lanWait[inverse]; other != nil {
		h.lanWait[p] = other
		other.remote = c
		close(other.paired)
		h.Unlock()
		<-other.done
		return
	}
	wait := &lanWait{done: make(chan struct{}), paired: make(chan struct{}), replaced: make(chan struct{})}
	h.lanWait[p] = wait
	h.Unlock()
	select {
	case <-wait.paired:
	case <-wait.replaced:
	case <-time.After(20 * time.Second):
	case <-drain:
	}
	// Pairing can race timeout or replacement. Once the inverse has
	// handed over a stream, always take ownership and unblock its handler.
	h.Lock()
	remote := wait.remote
	if remote == nil && h.lanWait[p] == wait {
		delete(h.lanWait, p)
	}
	h.Unlock()
	if remote == nil {
		return
	}
	defer func() {
		select {
		case <-wait.replaced:
			// A newly authenticated pair already owns both directions. An
			// abandoned stream can block TLS close_notify for 5s per end.
			// Close both transports first to wake blocked readers and writers.
			c.NetConn().Close()
			remote.NetConn().Close()
		default:
		}
		c.Close()
		remote.Close()
		h.Lock()
		if h.lanWait[p] == wait {
			delete(h.lanWait, p)
			delete(h.lanWait, inverse)
		}
		h.Unlock()
		close(wait.done)
	}()
	select {
	case <-wait.replaced:
		return
	default:
	}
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
		case <-wait.replaced:
			return
		case <-done:
			return
		case <-drain:
			return
		case <-changed:
		}
	}
}
