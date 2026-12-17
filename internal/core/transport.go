package core

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
)

type transportSample struct {
	At int64   `json:"at"`
	OK bool    `json:"ok"`
	MS float64 `json:"ms,omitempty"`
}

func (b *capacity) observeTransport(name string, start time.Time, ok bool) {
	if b == nil {
		return
	}
	b.Lock()
	defer b.Unlock()
	if b.transports == nil {
		b.transports = make(map[string]transportSample)
	}
	prev := b.transports[name]
	now := time.Now()
	ms := now.Sub(start).Seconds() * 1000
	if ok && prev.OK && now.Unix()-prev.At < 300 {
		ms = .75*prev.MS + .25*ms
	}
	b.transports[name] = transportSample{now.Unix(), ok, ms}
}

// Prefer fresh QUIC streams unless TCP has a clear setup-time advantage.
// Re-sample the losing transport periodically, only on new associations.
func (p *pool) preferQUIC() bool {
	now := time.Now()
	if p.quicRetry.Load() > now.UnixNano() {
		return false
	}
	b := p.meter
	if b == nil {
		return true
	}
	b.Lock()
	defer b.Unlock()
	q, t := b.transports["QUIC"], b.transports["TCP"]
	if now.Unix()-q.At >= 30 {
		return true
	}
	if !q.OK {
		return false
	}
	if !t.OK || now.Unix()-t.At >= 300 {
		return true
	}
	return q.MS <= t.MS*1.25+10
}

type quicPool struct {
	sync.Mutex
	opening chan struct{}
	current *quicLink
}
type quicLink struct {
	addr    string
	session *quic.Conn
	created time.Time
	active  int
	timer   *time.Timer
}

func (b *quicPool) release(l *quicLink) {
	b.Lock()
	defer b.Unlock()
	l.active--
	if l.active != 0 {
		return
	}
	l.timer = time.AfterFunc(30*time.Second, func() {
		b.Lock()
		if l.active != 0 {
			b.Unlock()
			return
		}
		if b.current == l {
			b.current = nil
		}
		b.Unlock()
		l.session.CloseWithError(0, "")
	})
}

func (p *pool) dialQUIC(ctx context.Context, addr string) (net.Conn, error) {
	b := &p.client.quic
	for {
		b.Lock()
		l := b.current
		if l != nil && l.addr == addr && l.session.Context().Err() == nil && time.Since(l.created) < 5*time.Minute && l.active < 64 {
			if l.timer != nil {
				l.timer.Stop()
			}
			l.active++
			b.Unlock()
			stream, err := l.session.OpenStreamSync(ctx)
			if err != nil {
				b.release(l)
				return nil, err
			}
			return &quicStream{Stream: stream, session: l.session, release: func() { b.release(l) }}, nil
		}
		if ready := b.opening; ready != nil {
			b.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-ready:
				continue
			}
		}
		b.opening = make(chan struct{})
		b.Unlock()
		session, err := p.openQUIC(ctx, addr)
		b.Lock()
		if err == nil {
			b.current = &quicLink{addr: addr, session: session, created: time.Now()}
		}
		close(b.opening)
		b.opening = nil
		b.Unlock()
		if err != nil {
			return nil, err
		}
	}
}
