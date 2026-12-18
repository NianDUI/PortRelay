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
