package core

import (
	"context"
	"net"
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
	failedAt, retryAt time.Time
}

func (h *directHealth) ready(now time.Time) bool {
	return h == nil || !now.Before(h.retryAt)
}

func (r *routeState) failDirect(previous *directHealth, now time.Time, interval time.Duration) bool {
	next := &directHealth{failedAt: now}
	if previous != nil {
		last := previous.failedAt
		if !previous.retryAt.IsZero() {
			last = previous.retryAt
		}
		if !last.IsZero() && now.Sub(last) <= interval {
			next.retryAt = now.Add(interval)
		}
	}
	return r.directState.CompareAndSwap(previous, next) && !next.retryAt.IsZero()
}
