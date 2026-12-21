package core

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A lease belongs to one authenticated entry, never to an arbitrary address.
// Every accepted connection still needs its own signed route authorization.
type peerPort struct {
	port  int
	until time.Time
}
type peerPorts struct {
	sync.Mutex
	inbound  map[[32]byte]peerPort
	outbound map[string]peerPort
}

func reusablePort(ports []int, left, interval time.Duration) bool {
	// A zero port asks the OS to choose a free port. It can overlap the old
	// listener while a real fixed port must wait for that listener to close.
	fixed := ports[0] > 0 && ports[0] == ports[1]
	return left > min(2*time.Second, interval/4) || (left > 0 && fixed)
}

func (m *mesh) offerPort(peer [32]byte, c config, cfg *tls.Config, targets map[string]string) meshReply {
	p := &m.ports
	p.Lock()
	defer p.Unlock()
	select {
	case <-drain:
		return meshReply{Error: "出口正在切换核心"}
	default:
	}
	if p.inbound == nil {
		p.inbound = make(map[[32]byte]peerPort)
	}
	interval, _ := time.ParseDuration(c.Rotate)
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	current := p.inbound[peer]
	if left := time.Until(current.until); reusablePort(c.Ports, left, interval) {
		return meshReply{Port: current.port, TTL: max(1, left.Milliseconds())}
	}
	listener, err := randomListenerExcept(c.Host, c.Ports, current.port)
	if err != nil {
		return meshReply{Error: "节点间无可用数据端口"}
	}
	lease := peerPort{listener.Addr().(*net.TCPAddr).Port, time.Now().Add(interval)}
	p.inbound[peer] = lease
	log.Printf("节点间数据端口 %d，有效期 %s", lease.port, interval)
	business.Add(1)
	go func() {
		defer business.Done()
		// Retain only the previous port briefly to avoid immediately picking it again.
		defer func() {
			time.AfterFunc(10*time.Minute, func() {
				p.Lock()
				if p.inbound[peer] == lease {
					delete(p.inbound, peer)
				}
				p.Unlock()
			})
		}()
		done := make(chan struct{})
		defer close(done)
		defer listener.Close()
		go func() {
			timer := time.NewTimer(time.Until(lease.until))
			defer timer.Stop()
			select {
			case <-drain:
			case <-timer.C:
			case <-done:
				return
			}
			listener.Close()
		}()
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			business.Add(1)
			go func() {
				defer business.Done()
				conn := tls.Server(raw, cfg)
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(timeout))
				if conn.Handshake() != nil {
					return
				}
				state := conn.ConnectionState()
				if state.NegotiatedProtocol != exitALPN || len(state.PeerCertificates) == 0 || sha256.Sum256(state.PeerCertificates[0].Raw) != peer {
					return
				}
				m.terminal(conn, targets, nil, nil)
			}()
		}
	}()
	return meshReply{Port: lease.port, TTL: interval.Milliseconds()}
}

func (p *peerPorts) cached(addr string) peerPort {
	p.Lock()
	defer p.Unlock()
	v := p.outbound[addr]
	if time.Now().Before(v.until) {
		return v
	}
	delete(p.outbound, addr)
	return peerPort{}
}

// A concurrent connection may already have installed a renewed lease.
func (p *peerPorts) forget(addr string, stale peerPort) {
	p.Lock()
	defer p.Unlock()
	if p.outbound[addr] == stale {
		delete(p.outbound, addr)
	}
}

func (p *peerPorts) remember(addr string, v peerPort) {
	p.Lock()
	defer p.Unlock()
	if p.outbound == nil {
		p.outbound = make(map[string]peerPort)
	}
	if len(p.outbound) >= 1024 {
		clear(p.outbound)
	}
	p.outbound[addr] = v
}

// Only a local handshake failure proves the next hop itself could not
// be reached. A downstream target error must not penalize that hop.
type peerHandshakeError struct {
	port int
	err  error
}

func (e *peerHandshakeError) Error() string {
	if e.port == 0 {
		return "节点互联失败（控制端口）: " + e.err.Error()
	}
	return fmt.Sprintf("节点互联失败（数据端口 %d）: %v", e.port, e.err)
}
func (e *peerHandshakeError) Unwrap() error { return e.err }

func openPeer(ctx context.Context, e meshExit, port int, cached bool) (net.Conn, error) {
	addr := e.addr
	if port != 0 {
		host, _, err := net.SplitHostPort(e.addr)
		if err != nil {
			return nil, err
		}
		addr = net.JoinHostPort(host, strconv.Itoa(port))
	}
	backup := e.backup
	if port != 0 {
		backup = 0
	}
	// Reserve time for a fresh lease if a cached port silently drops packets.
	// Only limit the handshake, keeping the request deadline unchanged.
	dialCtx := ctx
	if deadline, ok := ctx.Deadline(); ok && cached {
		var cancel context.CancelFunc
		dialCtx, cancel = context.WithTimeout(ctx, time.Until(deadline)/2)
		defer cancel()
	}
	conn, err := dialPeerControl(dialCtx, addr, backup, func(ctx context.Context, addr string) (net.Conn, error) {
		conn, err := (&tls.Dialer{Config: e.cfg}).DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		if conn.(*tls.Conn).ConnectionState().NegotiatedProtocol != exitALPN {
			conn.Close()
			return nil, fmt.Errorf("出口未启用网状转发")
		}
		return conn, nil
	})
	if err != nil {
		return nil, &peerHandshakeError{port, err}
	}
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	return conn, nil
}

func (m *mesh) dialPeer(ctx context.Context, e meshExit, q meshRequest, st *pathStat) (net.Conn, error) {
	elapsed := startMeasurement()
	q.Exits = nil
	q.Chains = nil
	q.Chain = e.chain
	if q.Chain != nil {
		q.Download = ""
		q.Echo = false
	}
	q.Token = e.token
	cached := m.ports.cached(e.addr)
	port := cached.port
	// Only retry a stale address before sending the application request.
	// Once an exit might have connected to the target, never replay it.
	for attempt := 0; attempt < 3; attempt++ {
		if port != 0 && len(e.ports) == 2 && (port < e.ports[0] || port > e.ports[1]) {
			return nil, fmt.Errorf("节点间端口超出配置范围")
		}
		usingCache := attempt == 0 && port != 0
		conn, err := openPeer(ctx, e, port, usingCache)
		if err != nil {
			var invalid *tls.CertificateVerificationError
			if usingCache && ctx.Err() == nil && !errors.As(err, &invalid) {
				m.ports.forget(e.addr, cached)
				port = 0
				continue
			}
			return nil, err
		}
		st.LinkMS = elapsed().Seconds() * 1000
		q.NeedPort = port == 0
		// The peer calculates remaining TTL after it receives this request.
		// Do not subtract the time spent on the previous port or TLS handshake.
		requested := time.Now()
		var reply meshReply
		if err = sendFrame(conn, q); err == nil {
			err = readFrame(conn, &reply)
		}
		if err != nil {
			conn.Close()
			return nil, err
		}
		if reply.Error != "" {
			conn.Close()
			return nil, fmt.Errorf("%s", reply.Error)
		}
		if reply.Port != 0 {
			conn.Close()
			if !q.NeedPort || reply.Port < 1 || reply.Port > 65535 || reply.TTL < 1 || reply.TTL > 86400000 || (len(e.ports) == 2 && (reply.Port < e.ports[0] || reply.Port > e.ports[1])) {
				return nil, fmt.Errorf("出口返回的节点间端口或租期无效")
			}
			port = reply.Port
			m.ports.remember(e.addr, peerPort{port, requested.Add(time.Duration(reply.TTL) * time.Millisecond)})
			continue
		}
		// Legacy exits ignore NeedPort and already have the target connected.
		if strings.HasPrefix(q.Route, downloadPrefix) && !reply.Download {
			conn.Close()
			return nil, fmt.Errorf("下载授权无效")
		}
		if reply.Packed && !q.Packed {
			conn.Close()
			return nil, fmt.Errorf("出口未协商压缩")
		}
		st.packed = reply.Packed
		st.PeerPort = port
		st.TargetMS = reply.TargetMS
		if reply.Echo && q.Probe && q.Echo && port != 0 {
			st.Loss = measurePeerLoss(ctx, conn.(*tls.Conn))
		}
		conn.SetDeadline(time.Time{})
		return conn, nil
	}
	return nil, fmt.Errorf("节点间端口协商失败")
}
