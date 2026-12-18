package core

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// 直接绑定，避免“先检查再监听”之间的端口争用。
func randomListener(host string, ports []int) (net.Listener, error) {
	return randomListenerExcept(host, ports, 0)
}
func randomListenerExcept(host string, ports []int, previous int) (net.Listener, error) {
	order := rand.Perm(ports[1] - ports[0] + 1)
	for i, v := range order {
		if v+ports[0] == previous {
			order[i], order[len(order)-1] = order[len(order)-1], v
			break
		}
	}
	for _, off := range order {
		l, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(ports[0]+off)))
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("候选端口均被占用")
}
func serveLease(raw net.Conn, c config, cfg *tls.Config, targets map[string]string) {
	serveLeaseGraph(raw, c, cfg, targets, nil)
}
func serveLeaseGraph(raw net.Conn, c config, cfg *tls.Config, targets map[string]string, graph *mesh) {
	control := tls.Server(raw, cfg)
	defer control.Close()
	control.SetDeadline(time.Now().Add(timeout))
	if graph != nil || len(cfg.NextProtos) > 0 {
		if control.Handshake() != nil {
			return
		}
		switch control.ConnectionState().NegotiatedProtocol {
		case udpALPN:
			serveTunnel(control, c.Routes, true, graph)
			return
		case syncALPN:
			graph.hub.serve(control)
			return
		case exitALPN:
			graph.terminal(control, targets, &c, cfg)
			return
		case meshALPN:
			control.SetDeadline(time.Now().Add(12 * time.Second))
			graph.forward(control, targets)
			return
		}
	}
	var request [1]byte
	if _, err := io.ReadFull(control, request[:]); err != nil || request[0] != 1 {
		return
	}
	l, err := randomListener(c.Host, c.Ports)
	if err != nil {
		log.Print(err)
		return
	}
	defer l.Close()
	finished := make(chan struct{})
	defer close(finished)
	go func() {
		select {
		case <-drain:
			l.Close()
			control.Close()
		case <-finished:
		}
	}()
	var reply [2]byte
	binary.BigEndian.PutUint16(reply[:], uint16(l.Addr().(*net.TCPAddr).Port))
	if _, err = control.Write(reply[:]); err != nil {
		return
	}
	log.Printf("分配中转端口 %s", l.Addr())
	// 控制连接关闭或心跳超时后停止接受新连接，已经接受的连接独立运行。
	go func() {
		defer l.Close()
		for {
			control.SetReadDeadline(time.Now().Add(90 * time.Second))
			if _, err := io.ReadFull(control, request[:]); err != nil || request[0] != 0 {
				return
			}
		}
	}()
	for {
		conn, e := l.Accept()
		if e != nil {
			return
		}
		business.Add(1)
		go func() { defer business.Done(); serveData(conn, cfg, targets, graph) }()
	}
}

type lease struct {
	sync.Mutex
	node      relay
	ctx       context.Context
	control   net.Conn
	selected  *client
	lastError string
}

func (l *lease) release() {
	if l.control != nil {
		l.control.Close()
	}
	l.control = nil
	l.selected = nil
}
func (l *lease) acquire(c *client) (*client, error) {
	return l.acquireFor(c, l.ctx, true)
}

// An immediate authenticated business dial replaces the redundant probe on
// cold start. Rotations still verify the new port before retiring the old one.
func (l *lease) acquireFor(c *client, ctx context.Context, probePort bool) (*client, error) {
	cfg := c.cfg.Clone()
	cfg.NextProtos = []string{controlALPN}
	limit := c.dialer.Timeout
	if limit <= 0 {
		limit = timeout
	}
	conn, err := c.controlTLS(ctx, net.JoinHostPort(l.node.Host, strconv.Itoa(l.node.Control)), l.node.ControlBackup, cfg, limit)
	if err != nil {
		return nil, err
	}
	if conn.ConnectionState().NegotiatedProtocol == controlALPN {
		c.capability.Store(1)
	} else {
		c.capability.Store(-1)
	}
	var reply [2]byte
	end := time.Now().Add(limit)
	if d, ok := ctx.Deadline(); ok && d.Before(end) {
		end = d
	}
	conn.SetDeadline(end)
	if _, err = conn.Write([]byte{1}); err == nil {
		_, err = io.ReadFull(conn, reply[:])
	}
	port := int(binary.BigEndian.Uint16(reply[:]))
	if err != nil || port < l.node.Ports[0] || port > l.node.Ports[1] {
		conn.Close()
		if err != nil {
			return nil, fmt.Errorf("获取数据端口失败: %w", err)
		}
		return nil, fmt.Errorf("分配端口 %d 超出客户端范围", port)
	}
	conn.SetDeadline(time.Time{})
	next := &client{cfg: c.cfg, dialer: c.dialer, endpoints: []string{net.JoinHostPort(l.node.Host, strconv.Itoa(port))}}
	if probePort {
		probe, err := next.connect(ctx, 0, "")
		if err != nil {
			conn.Close()
			return nil, fmt.Errorf("数据端口 %d 验证失败: %w", port, err)
		}
		probe.Close()
	}
	l.release()
	l.control = conn
	l.selected = next
	l.lastError = ""
	return next, nil
}
func (l *lease) get(c *client, rotate bool) (*client, error) {
	l.Lock()
	defer l.Unlock()
	if l.selected != nil && !rotate {
		return l.selected, nil
	}
	if rotate && l.selected == nil {
		return nil, nil
	}
	n, err := l.acquire(c)
	if err != nil {
		l.lastError = err.Error()
	}
	return n, err
}
func (l *lease) run(c *client, interval time.Duration) {
	heartbeat := time.NewTicker(25 * time.Second)
	rotate := time.NewTicker(interval)
	defer heartbeat.Stop()
	defer rotate.Stop()
	for {
		select {
		case <-l.ctx.Done():
			l.Lock()
			l.release()
			l.Unlock()
			return
		case <-rotate.C:
			l.get(c, true)
		case <-heartbeat.C:
			l.Lock()
			if l.control != nil {
				l.control.SetWriteDeadline(time.Now().Add(timeout))
				if _, err := l.control.Write([]byte{0}); err != nil {
					l.lastError = err.Error()
					l.release()
				}
			}
			l.Unlock()
		}
	}
}
func (l *lease) status() (string, string, int) {
	if !l.TryLock() {
		return "分配中", "", 0
	}
	defer l.Unlock()
	if l.selected != nil {
		var port int
		if l.control != nil {
			if addr, ok := l.control.RemoteAddr().(*net.TCPAddr); ok {
				port = addr.Port
			}
		}
		return l.selected.endpoints[0], l.lastError, port
	}
	return "", l.lastError, 0
}

func (l *lease) bondClient(ctx context.Context, c *client) (*client, error) {
	l.Lock()
	defer l.Unlock()
	if err := l.ctx.Err(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if l.selected != nil {
		return l.selected, nil
	}
	next, err := l.acquireFor(c, ctx, false)
	if err != nil {
		l.lastError = err.Error()
	}
	return next, err
}

func (c *client) dialControl(ctx context.Context, addr string, cfg *tls.Config, limit time.Duration) (*tls.Conn, error) {
	if limit <= 0 {
		limit = timeout
	}
	dialCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	raw, err := c.dialer.DialContext(dialCtx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("控制端口 TCP 建连失败: %w", err)
	}
	conn := tls.Client(raw, cfg)
	if err = conn.HandshakeContext(dialCtx); err != nil {
		raw.Close()
		return nil, fmt.Errorf("控制通道 TLS 握手失败: %w", err)
	}
	return conn, nil
}
