package core

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"net"
	"sort"
	"time"
)

const peerPackets = 16

type peerLoss struct {
	At       int64   `json:"at"`
	Sent     int     `json:"sent"`
	Arrived  int     `json:"arrived"`
	Returned int     `json:"returned"`
	Median   float64 `json:"medianMS"`
}

func peerKey(conn *tls.Conn) []byte {
	state := conn.ConnectionState()
	key, err := state.ExportKeyingMaterial("portrelay/peer-loss/v1", nil, 32)
	if err != nil {
		return nil
	}
	return key
}
func peerPacket(key []byte, seq, dir byte) []byte {
	msg := []byte{seq, dir}
	h := hmac.New(sha256.New, key)
	h.Write(msg)
	return h.Sum(msg)
}

// The temporary diagnostic uses the already-authorized lease port, with
// independent request and reply MACs bound to this exact TLS connection.
func servePeerLoss(c *tls.Conn, reply meshReply) bool {
	local := c.LocalAddr().(*net.TCPAddr)
	remote := c.RemoteAddr().(*net.TCPAddr)
	key := peerKey(c)
	if key == nil {
		return false
	}
	u, err := net.ListenUDP("udp", &net.UDPAddr{IP: local.IP, Port: local.Port, Zone: local.Zone})
	if err != nil {
		return false
	}
	defer u.Close()
	reply.Echo = true
	if sendFrame(c, reply) != nil {
		return true
	}
	u.SetDeadline(time.Now().Add(1500 * time.Millisecond))
	var seen [peerPackets]bool
	count := 0
	var buf [64]byte
	for count < peerPackets {
		n, addr, e := u.ReadFromUDP(buf[:])
		if e != nil {
			break
		}
		seq := buf[0]
		if n != 34 || !addr.IP.Equal(remote.IP) || seq >= peerPackets || seen[seq] || !hmac.Equal(buf[:n], peerPacket(key, seq, 0)) {
			continue
		}
		seen[seq] = true
		count++
		u.WriteToUDP(peerPacket(key, seq, 1), addr)
	}
	sendFrame(c, count)
	return true
}

func measurePeerLoss(ctx context.Context, c *tls.Conn) *peerLoss {
	key := peerKey(c)
	if key == nil {
		return nil
	}
	addr := c.RemoteAddr().(*net.TCPAddr)
	u, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: addr.IP, Port: addr.Port, Zone: addr.Zone})
	if err != nil {
		return nil
	}
	defer u.Close()
	deadline := time.Now().Add(2100 * time.Millisecond)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	c.SetReadDeadline(deadline)
	u.SetDeadline(minTime(deadline, time.Now().Add(1250*time.Millisecond)))
	// Pass the monotonic timer to the receiver before each write.
	// The channel handoff also keeps timer publication race-free.
	timers := make([]chan func() time.Duration, peerPackets)
	for i := range timers {
		timers[i] = make(chan func() time.Duration, 1)
	}
	replies := make(chan float64, peerPackets)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(replies)
		var buf [64]byte
		var seen [peerPackets]bool
		for count := 0; count < peerPackets; {
			n, e := u.Read(buf[:])
			if e != nil {
				return
			}
			seq := buf[0]
			if n != 34 || seq >= peerPackets || seen[seq] || !hmac.Equal(buf[:n], peerPacket(key, seq, 1)) {
				continue
			}
			select {
			case elapsed := <-timers[seq]:
				replies <- elapsed().Seconds() * 1000
			case <-done:
				return
			default:
				continue
			}
			seen[seq] = true
			count++
		}
	}()
	for i := range timers {
		timers[i] <- startMeasurement()
		if _, err = u.Write(peerPacket(key, byte(i), 0)); err != nil {
			return nil
		}
		time.Sleep(6 * time.Millisecond)
	}
	var times []float64
	for ms := range replies {
		times = append(times, ms)
	}
	v := &peerLoss{At: time.Now().Unix(), Sent: peerPackets, Returned: len(times)}
	if readFrame(c, &v.Arrived) != nil || v.Arrived > peerPackets || v.Arrived < v.Returned {
		return nil
	}
	if len(times) > 0 {
		sort.Float64s(times)
		v.Median = (times[(len(times)-1)/2] + times[len(times)/2]) / 2
	}
	return v
}
