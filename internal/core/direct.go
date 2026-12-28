package core

import (
	"context"
	"encoding/binary"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// 备用地址使用系统路由，由操作系统选择 ZeroTier 等虚拟网卡。
func (c *client) dialDirect(parent context.Context, r *routeState, limit time.Duration) (net.Conn, string, error) {
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
	type result struct {
		conn  net.Conn
		label string
		err   error
	}
	results := make(chan result)
	connect := func(d net.Dialer, addr, label string, delay time.Duration) {
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return
			}
		}
		start := time.Now()
		conn, err := d.DialContext(ctx, "tcp", addr)
		if ctx.Err() != context.Canceled {
			trace(parent, label+" "+addr, start, err)
			r.stats.record(label+" "+addr, start, err)
		}
		select {
		case results <- result{conn, label, err}:
		case <-ctx.Done():
			if conn != nil {
				conn.Close()
			}
		}
	}
	n := 0
	if r.Direct != "" {
		n++
		go connect(c.dialer, r.Direct, "直连", 0)
	}
	if r.Alternate != "" {
		delay := min(limit/5, 150*time.Millisecond)
		if n == 0 {
			delay = 0
		}
		n++
		var alt net.Dialer
		configureDialer(&alt, "auto")
		go connect(alt, r.Alternate, "备用直连", delay)
	}
	for n > 0 {
		select {
		case v := <-results:
			n--
			if v.err == nil || n == 0 {
				return v.conn, v.label, v.err
			}
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
	}
	return nil, "", net.ErrClosed
}

// Only one failure per concurrent wave counts. A successful dial replaces the
// snapshot, so older timeouts cannot put a recovered route back on cooldown.
type directHealth struct {
	retrying          atomic.Bool
	failedAt, retryAt time.Time
}

func (h *directHealth) ready(now time.Time) bool {
	return h == nil || !now.Before(h.retryAt)
}

// Double only consecutive cooldowns, never shorten a configured long interval.
func (h *directHealth) backoff(interval time.Duration) time.Duration {
	if h == nil || h.retryAt.IsZero() {
		return interval
	}
	prior := h.retryAt.Sub(h.failedAt)
	return max(interval, min(time.Minute, 2*min(prior, time.Minute)))
}

func (r *routeState) failDirect(previous *directHealth, now time.Time, interval time.Duration) bool {
	next := &directHealth{failedAt: now}
	if previous != nil {
		last := previous.failedAt
		if !previous.retryAt.IsZero() {
			last = previous.retryAt
		}
		if !last.IsZero() && now.Sub(last) <= interval {
			next.retryAt = now.Add(previous.backoff(interval))
		}
	}
	return r.directState.CompareAndSwap(previous, next) && !next.retryAt.IsZero()
}

// Watch only the first TLS ClientHello record. Arbitrary TCP uploads may never
// receive a reply. A timeout changes future routing without replaying any data.
type directReply struct {
	net.Conn
	route       *routeState
	previous    *directHealth
	ctx         context.Context
	wait, retry time.Duration
	// Only the upload goroutine assembles the header.
	header [6]byte
	sent   int
	done   atomic.Bool
	mu     sync.Mutex
	timer  *time.Timer
}

func (d *directReply) CloseWrite() error {
	return d.Conn.(interface{ CloseWrite() error }).CloseWrite()
}

func (d *directReply) stop() {
	d.done.Store(true)
	d.mu.Lock()
	if d.timer != nil {
		d.timer.Stop()
	}
	d.mu.Unlock()
}

func (d *directReply) Read(b []byte) (int, error) {
	n, err := d.Conn.Read(b)
	if n > 0 && !d.done.Load() {
		d.stop()
		d.route.directState.CompareAndSwap(d.previous, &directHealth{})
	}
	return n, err
}

func (d *directReply) Write(b []byte) (int, error) {
	n, err := d.Conn.Write(b)
	if d.done.Load() || d.sent < 0 || n == 0 {
		return n, err
	}
	if d.sent < len(d.header) {
		copy(d.header[d.sent:], b[:n])
	}
	d.sent += n
	if d.sent < len(d.header) {
		return n, err
	}
	size := int(binary.BigEndian.Uint16(d.header[3:5]))
	if d.header[0] != 22 || d.header[1] != 3 || d.header[2] > 3 || d.header[5] != 1 || size < 4 || size > 16384 {
		d.sent = -1
		d.route.directState.CompareAndSwap(d.previous, &directHealth{})
		return n, err
	}
	if d.sent < size+5 {
		return n, err
	}
	d.sent = -1
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.done.Load() {
		d.timer = time.AfterFunc(d.wait, func() {
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.done.Load() || d.ctx.Err() != nil {
				return
			}
			now := time.Now()
			delay := d.previous.backoff(d.retry)
			next := &directHealth{failedAt: now, retryAt: now.Add(delay)}
			if d.route.directState.CompareAndSwap(d.previous, next) {
				d.previous = next
				log.Printf("%s 直连 %s 发出 TLS ClientHello 后 %s 无下行，新连接在 %s 内优先中转", d.route.Name, d.RemoteAddr(), d.wait, delay)
			}
		})
	}
	return n, err
}
