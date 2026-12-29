package core

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"sync"
	"time"

	"github.com/xtaci/smux"
)

const bondMuxProtocol = "portrelay-bond-mux/1"
const muxStreams = 8
const muxIdle = 60 * time.Second

func muxOptions() *smux.Config {
	c := smux.DefaultConfig()
	c.Version = 2
	c.MaxFrameSize = 16384
	c.MaxStreamBuffer = 512 << 10
	c.MaxReceiveBuffer = 8 << 20
	c.KeepAliveInterval = 15 * time.Second
	c.KeepAliveTimeout = 45 * time.Second
	return c
}

// The authenticated TLS peer owns every stream on this transport. Each stream
// still carries its own session ID and route and gets its own target socket.
func serveBond(raw net.Conn, cfg *tls.Config, targets map[string]string) {
	cfg = cfg.Clone()
	cfg.NextProtos = []string{bondMuxProtocol}
	c := tls.Server(raw, cfg)
	defer c.Close()
	c.SetDeadline(time.Now().Add(20 * time.Second))
	if c.Handshake() != nil {
		return
	}
	state := c.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return
	}
	if acceptHop(c, state) {
		return
	}
	owner := fingerprint(state.PeerCertificates[0].Raw)
	if state.NegotiatedProtocol != bondMuxProtocol {
		serveBondStream(c, owner, targets)
		return
	}
	c.SetDeadline(time.Time{})
	session, err := smux.Server(c, muxOptions())
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	defer session.Close()
	slots := make(chan struct{}, muxStreams*2)
	for {
		stream, err := session.AcceptStream()
		if err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-slots }()
				defer stream.Close()
				serveBondStream(stream, owner, targets)
			}()
		default:
			stream.Close()
		}
	}
}

// Each pool belongs to one mapping and relay. Retiring a transport only
// prevents new streams; the last user closes it after draining.
type bondTransport struct {
	sync.Mutex
	opening chan struct{}
	current *muxLink
}
type muxLink struct {
	session  *smux.Session
	selected *client
	refs     int
	idle     *time.Timer
}

func (t *bondTransport) retireLocked(link *muxLink) {
	if t.current == link {
		t.current = nil
	}
	if link.idle != nil {
		link.idle.Stop()
		link.idle = nil
	}
	if link.refs == 0 {
		go link.session.Close()
	}
}
func (t *bondTransport) release(link *muxLink, broken bool) {
	t.Lock()
	defer t.Unlock()
	link.refs--
	if broken || link != t.current {
		t.retireLocked(link)
		return
	}
	if link.refs == 0 {
		link.idle = time.AfterFunc(muxIdle, func() {
			t.Lock()
			defer t.Unlock()
			if t.current == link && link.refs == 0 {
				t.retireLocked(link)
			}
		})
	}
}

type pooledStream struct {
	net.Conn
	once    sync.Once
	reused  bool
	release func()
	drain   func()
}

func (c *pooledStream) Close() error {
	var e error
	c.once.Do(func() { e = c.Conn.Close(); c.release() })
	return e
}
func (t *bondTransport) stream(ctx context.Context, link *muxLink, reused bool) (net.Conn, error) {
	type result struct {
		conn net.Conn
		err  error
	}
	ch := make(chan result)
	go func() {
		stream, err := link.session.OpenStream()
		select {
		case ch <- result{stream, err}:
		case <-ctx.Done():
			if stream != nil {
				stream.Close()
			}
			t.release(link, true)
		}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-ch:
		if r.err != nil {
			t.release(link, true)
			return nil, r.err
		}
		return &pooledStream{Conn: r.conn, reused: reused, drain: func() {
			t.Lock()
			if t.current == link {
				t.retireLocked(link)
			}
			t.Unlock()
		}, release: func() { t.release(link, false) }}, nil
	}
}
func (t *bondTransport) ready() bool {
	t.Lock()
	defer t.Unlock()
	return t.current != nil && !t.current.session.IsClosed()
}
func (p *pool) openBond(ctx context.Context, roots *x509.CertPool, w *warmLane) (net.Conn, error) {
	selected := p.client
	if l := selected.lease; l != nil {
		var err error
		selected, err = l.bondClient(ctx, selected)
		if err != nil {
			return nil, err
		}
	}
	t := &w.transport
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		t.Lock()
		if link := t.current; link != nil {
			if link.selected != selected || link.session.IsClosed() {
				t.retireLocked(link)
			} else if link.refs >= muxStreams {
				// A busy shared link must not block a new connection.
				t.Unlock()
				return p.dialTransport(ctx, roots, selected, false)
			} else {
				if link.idle != nil {
					link.idle.Stop()
					link.idle = nil
				}
				link.refs++
				t.Unlock()
				c, err := t.stream(ctx, link, true)
				if err == nil {
					return c, nil
				}
				// No hello or application data has been sent on a failed open.
				continue
			}
		}
		if wait := t.opening; wait != nil {
			t.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		t.opening = make(chan struct{})
		t.Unlock()
		c, err := p.dialTransport(ctx, roots, selected, true)
		var link *muxLink
		if err == nil && c.ConnectionState().NegotiatedProtocol == bondMuxProtocol {
			var session *smux.Session
			session, err = smux.Client(c, muxOptions())
			if err != nil {
				c.Close()
			} else {
				link = &muxLink{session: session, selected: selected, refs: 1}
			}
		}
		t.Lock()
		close(t.opening)
		t.opening = nil
		if link != nil {
			t.current = link
		}
		t.Unlock()
		if err != nil {
			return nil, err
		}
		if link == nil {
			return c, nil
		}
		if l := p.client.lease; l != nil {
			go func() {
				select {
				case <-l.ctx.Done():
				case <-link.session.CloseChan():
					return
				}
				t.Lock()
				if t.current == link {
					t.retireLocked(link)
				}
				t.Unlock()
			}()
		}
		return t.stream(ctx, link, false)
	}
}
