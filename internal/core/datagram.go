package core

import (
	"context"
	"fmt"
	"io"
	"net"
	"time"
)

// Dedicated ALPN and one association per connection avoid any ambiguity
// between UDP clients, even if datagrams arrive before the control stream.
const datagramALPN = "portrelay-datagram-v1"

type packetResult struct {
	b   []byte
	err error
}
type nativePackets struct {
	net.Conn
	stream  *packetStream
	q       *quicStream
	packets chan packetResult
	cancel  context.CancelFunc
}

func packetChannel(conn net.Conn) net.Conn {
	stream := &packetStream{conn}
	q, ok := conn.(*quicStream)
	if !ok || q.session.ConnectionState().TLS.NegotiatedProtocol != datagramALPN {
		return stream
	}
	ctx, cancel := context.WithCancel(q.session.Context())
	n := &nativePackets{conn, stream, q, make(chan packetResult, 16), cancel}
	for _, native := range []bool{true, false} {
		go func() {
			for {
				var b []byte
				var err error
				if native {
					b, err = q.session.ReceiveDatagram(ctx)
				} else {
					var l int
					b = make([]byte, maxPacket)
					l, err = stream.Read(b)
					b = b[:l]
				}
				select {
				case n.packets <- packetResult{b, err}:
				case <-ctx.Done():
					return
				}
				if err != nil {
					return
				}
			}
		}()
	}
	return n
}
func (n *nativePackets) Close() error { n.cancel(); return n.Conn.Close() }
func (n *nativePackets) Read(b []byte) (int, error) {
	select {
	case <-n.q.session.Context().Done():
		return 0, net.ErrClosed
	case r := <-n.packets:
		if len(r.b) > len(b) {
			return 0, io.ErrShortBuffer
		}
		return copy(b, r.b), r.err
	}
}
func (n *nativePackets) Write(b []byte) (int, error) {
	if len(b) > 1000 {
		return n.stream.Write(b)
	}
	if err := n.q.session.SendDatagram(b); err != nil {
		return 0, err
	}
	return len(b), nil
}
func (p *pool) native(ctx context.Context, key string) (net.Conn, error) {
	start := time.Now()
	d, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	defer cancel()
	session, err := p.dialProtocol(d, p.endpoint(), datagramALPN)
	if err != nil {
		return nil, err
	}
	if !session.ConnectionState().SupportsDatagrams.Remote {
		session.CloseWithError(0, "")
		return nil, fmt.Errorf("未协商 DATAGRAM")
	}
	stream, err := session.OpenStreamSync(d)
	if err != nil {
		session.CloseWithError(0, "")
		return nil, err
	}
	q := &quicStream{Stream: stream, session: session, release: func() { session.CloseWithError(0, "") }}
	stop := context.AfterFunc(ctx, func() { q.Close() })
	defer stop()
	q.SetDeadline(start.Add(5 * time.Second))
	var ack [1]byte
	if _, err = q.Write(append([]byte{17, byte(len(key))}, key...)); err == nil {
		_, err = io.ReadFull(q, ack[:])
	}
	if err != nil || ack[0] != 0 {
		q.Close()
		if err == nil {
			err = targetError(ack[0])
		}
		return nil, err
	}
	q.SetDeadline(time.Time{})
	return q, nil
}

// Allocate whole associations. A peer must keep a stable source address.
func (r *routeState) balanceUDP(nodes []*pool) {
	now := time.Now()
	var choices []int
	for i, p := range nodes {
		u := p.usage(now.Unix())
		r.stats.Lock()
		failed := now.Sub(r.stats.failed[p.Host]) < r.penalty
		r.stats.Unlock()
		if failed || u.Busy || u.Forced || u.Penalty >= .4 {
			continue
		}
		choices = append(choices, i)
	}
	if len(choices) > 1 {
		i := choices[(r.udpCursor.Add(1)-1)%uint64(len(choices))]
		nodes[0], nodes[i] = nodes[i], nodes[0]
	}
}
