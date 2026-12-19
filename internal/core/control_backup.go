package core

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"
)

func validBackup(control, backup int, ports []int) bool {
	return backup == 0 || control > 0 && backup > 0 && backup <= 65535 && backup != control && (len(ports) == 0 || len(ports) == 2 && (backup < ports[0] || backup > ports[1]))
}

// Only dial and authenticate here. Never resend a request whose side effects
// may already have reached the peer. Both attempts share one deadline.
func dialWithBackup[T any](ctx context.Context, addr string, backup int, limit time.Duration, dial func(context.Context, string) (T, error)) (T, error) {
	if backup == 0 {
		return dial(ctx, addr)
	}
	var zero T
	host, port, err := net.SplitHostPort(addr)
	if err != nil || backup < 1 || backup > 65535 || port == strconv.Itoa(backup) {
		return zero, fmt.Errorf("备用控制端口无效")
	}
	if limit <= 0 {
		limit = timeout
	}
	total, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	deadline, _ := total.Deadline()
	first, stop := context.WithTimeout(total, time.Until(deadline)/2)
	conn, err := dial(first, addr)
	stop()
	if err == nil {
		return conn, nil
	}
	var invalid *tls.CertificateVerificationError
	if total.Err() != nil || errors.As(err, &invalid) {
		return zero, err
	}
	alt := net.JoinHostPort(host, strconv.Itoa(backup))
	conn, second := dial(total, alt)
	if second != nil {
		return zero, fmt.Errorf("主控制端口 %s: %w；备用控制端口 %d: %w", port, err, backup, second)
	}
	return conn, nil
}
func (c *client) controlTLS(ctx context.Context, addr string, backup int, cfg *tls.Config, limit time.Duration) (*tls.Conn, error) {
	return dialWithBackup(ctx, addr, backup, limit, func(d context.Context, a string) (*tls.Conn, error) { return c.dialControl(d, a, cfg, limit) })
}

// dialPeerControl overlaps only the authenticated control handshakes. A
// delayed primary remains eligible until the shared deadline. The caller
// sends the lease request on exactly one connection after this returns.
func dialPeerControl(parent context.Context, addr string, backup int, dial func(context.Context, string) (net.Conn, error)) (net.Conn, error) {
	if backup == 0 {
		return dial(parent, addr)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || backup < 1 || backup > 65535 || port == strconv.Itoa(backup) {
		return nil, fmt.Errorf("备用控制端口无效")
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	deadline, _ := ctx.Deadline()
	timer := time.NewTimer(min(500*time.Millisecond, time.Until(deadline)/4))
	defer timer.Stop()
	type result struct {
		index int
		conn  net.Conn
		err   error
	}
	// Unbuffered ownership transfer: if the caller exits, a late success
	// cannot be queued with nobody left to close the connection.
	results := make(chan result)
	start := func(i int, target string) {
		go func() {
			c, err := dial(ctx, target)
			select {
			case results <- result{i, c, err}:
			case <-ctx.Done():
				if c != nil {
					c.Close()
				}
			}
		}()
	}
	start(0, addr)
	delay := timer.C
	var failures [2]error
	failed := func() error {
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		if delay != nil {
			return fmt.Errorf("主控制端口 %s: %w", port, ctx.Err())
		}
		for i, err := range failures {
			if err == nil {
				failures[i] = ctx.Err()
			}
		}
		return fmt.Errorf("主控制端口 %s: %w；备用控制端口 %d: %w", port, failures[0], backup, failures[1])
	}
	for {
		select {
		case <-ctx.Done():
			return nil, failed()
		case <-delay:
		case r := <-results:
			if r.err == nil && ctx.Err() == nil {
				return r.conn, nil
			}
			if r.conn != nil {
				r.conn.Close()
			}
			if ctx.Err() != nil {
				return nil, failed()
			}
			var invalid *tls.CertificateVerificationError
			if errors.As(r.err, &invalid) {
				return nil, r.err
			}
			failures[r.index] = r.err
			if failures[0] != nil && failures[1] != nil {
				return nil, failed()
			}
		}
		if delay != nil && ctx.Err() == nil {
			delay = nil
			start(1, net.JoinHostPort(host, strconv.Itoa(backup)))
		}
	}
}
