package core

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"portrelay/internal/release"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const timeout = 6 * time.Second
const speedRoute = "\x00portrelay-speed-v1"
const speedLimit = 8 << 20
const uploadRoute = "\x00portrelay-upload-v1"
const uploadBlock = 32 << 10
const uploadBlocks = 16

type route struct {
	Compress      bool   `json:"compress,omitempty"`
	Datagram      bool   `json:"datagram,omitempty"`
	UDPBalance    bool   `json:"udpBalance,omitempty"`
	Protocol      string `json:"protocol,omitempty"`
	Transport     string `json:"transport,omitempty"`
	UDPIdle       string `json:"udpIdle,omitempty"`
	SharedListen  string `json:"sharedListen,omitempty"`
	ServerRoute   string `json:"serverRoute,omitempty"`
	Alternate     string `json:"alternate,omitempty"`
	Disabled      bool   `json:"disabled,omitempty"`
	DirectTimeout string `json:"directTimeout,omitempty"`
	RetryAfter    string `json:"retryAfter,omitempty"`

	Policy policy `json:"policy"`
	Direct string `json:"direct"`
	Name   string `json:"name"`
	Listen string `json:"listen"`
	Target string `json:"target,omitempty"`
}

func (r route) tcp() bool { return r.Protocol != "udp" }
func (r route) udp() bool { return r.Protocol == "udp" || r.Protocol == "both" }
func (r route) key() string {
	if r.ServerRoute != "" {
		return r.ServerRoute
	}
	return r.Name
}

type config struct {
	QUIC            bool   `json:"quic,omitempty"`
	BondExit        bool   `json:"bondExit,omitempty"`
	TopologyMinutes int    `json:"topologyMinutes,omitempty"`
	SpeedHours      int    `json:"speedHours,omitempty"`
	ControlBackup   int    `json:"controlBackup,omitempty"`
	Control         int    `json:"control,omitempty"`
	Penalty         string `json:"penalty,omitempty"`
	RelayTimeout    string `json:"relayTimeout,omitempty"`

	Policy        policy  `json:"policy"`
	Relays        []relay `json:"relays,omitempty"`
	Web           string  `json:"web,omitempty"`
	Interface     string  `json:"interface"`
	DirectTimeout string  `json:"directTimeout"`
	RetryAfter    string  `json:"retryAfter"`
	Mode          string  `json:"mode"`
	Host          string  `json:"host,omitempty"`
	Ports         []int   `json:"ports,omitempty"`
	Rotate        string  `json:"rotate"`
	Routes        []route `json:"routes"`
}

func load(path string) (config, error) {
	var c config
	data, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	return parseConfig(data)
}
func parseConfig(data []byte) (config, error) {
	var c config
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&c); err != nil {
		return c, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return c, fmt.Errorf("配置文件末尾存在多余内容")
	}
	if c.Mode != "client" && c.Mode != "server" {
		return c, fmt.Errorf("mode 应为 client 或 server")
	}
	if c.Mode == "client" {
		if c.ControlBackup != 0 || c.Control != 0 || c.QUIC {
			return c, fmt.Errorf("客户端请在节点内配置 control，在映射中设置 transport")
		}
		if err := c.validateClient(); err != nil {
			return c, err
		}
	} else if !validBackup(c.Control, c.ControlBackup, c.Ports) {
		return c, fmt.Errorf("备用控制端口须与主端口和数据范围分开")
	} else if !validRange(c.Ports, c.Control) || c.Host == "" || c.Web != "" || len(c.Relays) > 0 || c.Policy != (policy{}) {
		return c, fmt.Errorf("服务端需要 host 和有效 ports，不支持客户端策略")
	}
	if c.BondExit && (c.Mode != "server" || c.Control != 0) {
		return c, fmt.Errorf("聚合出口需要服务端固定端口")
	}
	if c.Mode == "server" && c.Rotate != "" {
		if d, e := time.ParseDuration(c.Rotate); e != nil || d < time.Second || d > 24*time.Hour {
			return c, fmt.Errorf("节点间 rotate 应为 1s 至 24h")
		}
	}
	if c.Mode == "client" {
		if c.DirectTimeout == "" {
			c.DirectTimeout = "2s"
		}
		if c.RetryAfter == "" {
			c.RetryAfter = "3s"
		}
		if c.Penalty == "" {
			c.Penalty = "60s"
		}
		if c.RelayTimeout == "" {
			c.RelayTimeout = "6s"
		}
		for key, value := range map[string]string{"relayTimeout": c.RelayTimeout, "penalty": c.Penalty, "directTimeout": c.DirectTimeout, "retryAfter": c.RetryAfter} {
			if d, e := time.ParseDuration(value); e != nil || d <= 0 {
				return c, fmt.Errorf("%s 应为正时长", key)
			}
		}
		if c.Rotate == "" {
			c.Rotate = "5m"
		}
		if interval, e := time.ParseDuration(c.Rotate); e != nil || interval <= 0 {
			return c, fmt.Errorf("rotate 应为正时长，例如 5m")
		}
	} else if c.RelayTimeout != "" || c.Penalty != "" || c.Interface != "" || c.DirectTimeout != "" || c.RetryAfter != "" {
		return c, fmt.Errorf("interface、directTimeout 和 retryAfter 仅用于客户端")
	}
	if len(c.Routes) == 0 {
		return c, fmt.Errorf("至少配置一组 routes")
	}
	names := map[string]bool{}
	for i := range c.Routes {
		r := &c.Routes[i]
		if strings.TrimSpace(r.Name) == "" || len(r.Name) > 255 || names[r.Name] {
			return c, fmt.Errorf("无效或重复的 name %q", r.Name)
		}
		names[r.Name] = true
		if r.Protocol != "" && r.Protocol != "tcp" && !r.udp() {
			return c, fmt.Errorf("%s: protocol 仅支持 tcp、udp 或 both", r.Name)
		}
		if c.BondExit && (c.QUIC || r.udp()) {
			return c, fmt.Errorf("聚合出口仅接受 TCP")
		}
		if r.Compress && (c.Mode != "client" || !r.tcp()) {
			return c, fmt.Errorf("%s: 压缩仅适用于客户端 TCP 映射", r.Name)
		}
		if r.Transport != "" && (c.Mode != "client" || (r.Transport != "auto" && r.Transport != "tls")) {
			return c, fmt.Errorf("%s: transport 仅支持客户端 auto 或 tls", r.Name)
		}
		if (r.Datagram || r.UDPBalance) && (c.Mode != "client" || !r.udp()) {
			return c, fmt.Errorf("UDP 调度仅适用于客户端 UDP 映射")
		}
		if r.UDPIdle != "" {
			d, e := time.ParseDuration(r.UDPIdle)
			if c.Mode != "client" || e != nil || d < time.Second || d > 5*time.Minute {
				return c, fmt.Errorf("%s: udpIdle 仅支持客户端 1s 至 5m", r.Name)
			}
		}
		addr := r.Target
		if c.Mode == "client" {
			for key, v := range map[string]string{"directTimeout": r.DirectTimeout, "retryAfter": r.RetryAfter} {
				if v != "" {
					if d, e := time.ParseDuration(v); e != nil || d <= 0 {
						return c, fmt.Errorf("%s 的 %s 应为正时长", r.Name, key)
					}
				}
			}
			if err := c.Policy.merge(r.Policy).validate(); err != nil {
				return c, fmt.Errorf("%s: %w", r.Name, err)
			}
			if r.Direct == "" && r.Alternate == "" && c.Policy.merge(r.Policy).Direct == "only" {
				return c, fmt.Errorf("%s 缺少直连目标", r.Name)
			}
			if r.SharedListen != "" && !validListen(r.SharedListen) {
				return c, fmt.Errorf("无效共享入口")
			}
			if len(r.ServerRoute) > 255 {
				return c, fmt.Errorf("服务端路由名过长")
			}
			if r.Target != "" {
				return c, fmt.Errorf("%s: target 应配置在服务器", r.Name)
			}
			if r.Listen == "" {
				r.Listen = "127.0.0.1:63821"
			}
			for _, address := range []string{r.Direct, r.Alternate} {
				if address == "" {
					continue
				}
				host, port, e := net.SplitHostPort(address)
				n, err := strconv.Atoi(port)
				if e != nil || host == "" || err != nil || n < 1 || n > 65535 || net.ParseIP(host).IsLoopback() || strings.EqualFold(host, "localhost") {
					return c, fmt.Errorf("%s: 无效直连目标 %q", r.Name, address)
				}
			}
			addr = r.Listen
		} else if r.Alternate != "" || r.Disabled || r.DirectTimeout != "" || r.RetryAfter != "" || r.Listen != "" || r.Direct != "" || r.Policy != (policy{}) {
			return c, fmt.Errorf("%s: listen 和 direct 应配置在客户端", r.Name)
		}
		host, port, e := net.SplitHostPort(addr)
		n, parseErr := strconv.Atoi(port)
		if e != nil || host == "" || parseErr != nil || n < 1 || n > 65535 {
			return c, fmt.Errorf("%s: 无效地址 %q", r.Name, addr)
		}
		if c.Mode == "client" && !net.ParseIP(host).IsLoopback() {
			return c, fmt.Errorf("本地入口仅允许回环 IP: %s", addr)
		}
	}
	return c, nil
}

func bridge(a, b net.Conn) {
	var wg sync.WaitGroup
	copyHalf := func(dst, src net.Conn) {
		defer wg.Done()
		_, err := io.Copy(dst, src)
		if err == nil {
			err = dst.(interface{ CloseWrite() error }).CloseWrite()
		}
		if err != nil {
			a.Close()
			b.Close()
		}
	}
	wg.Add(2)
	go copyHalf(a, b)
	go copyHalf(b, a)
	wg.Wait()
}

// 首字节为路由名长度，零长度只用于探测。服务端确认前不发送业务数据。
func serve(raw net.Conn, cfg *tls.Config, targets map[string]string) {
	serveData(raw, cfg, targets, nil)
}
func serveData(raw net.Conn, cfg *tls.Config, targets map[string]string, graph *mesh) {
	serveEndpoint(raw, cfg, targets, graph, nil)
}
func serveStatic(raw net.Conn, c config, cfg *tls.Config, targets map[string]string) {
	serveEndpoint(raw, cfg, targets, nil, c.Routes)
}
func serveEndpoint(raw net.Conn, cfg *tls.Config, targets map[string]string, graph *mesh, routes []route) {
	conn := tls.Server(raw, cfg)
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(timeout))
	if graph != nil || routes != nil {
		if conn.Handshake() != nil {
			return
		}
		switch conn.ConnectionState().NegotiatedProtocol {
		case udpALPN:
			serveTunnel(conn, routes, true, graph)
			return
		case syncALPN, exitALPN:
			return
		case meshALPN:
			if graph == nil {
				return
			}
			conn.SetDeadline(time.Now().Add(12 * time.Second))
			graph.forward(conn, targets)
			return
		}
	}
	var header [1]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return
	}
	if header[0] == 0 {
		conn.Write([]byte{0})
		return
	}
	name := make([]byte, int(header[0]))
	if _, err := io.ReadFull(conn, name); err != nil {
		return
	}
	// Reserved routes are handled only after mutual TLS authentication.
	if string(name) == uploadRoute {
		conn.SetDeadline(time.Now().Add(8 * time.Second))
		if _, err := conn.Write([]byte{0}); err != nil {
			return
		}
		for i := 1; i <= uploadBlocks; i++ {
			if _, err := io.CopyN(io.Discard, conn, uploadBlock); err != nil {
				return
			}
			if _, err := conn.Write([]byte{byte(i)}); err != nil {
				return
			}
		}
		return
	}
	if string(name) == speedRoute {
		if _, err := conn.Write([]byte{0}); err != nil {
			return
		}
		conn.SetWriteDeadline(time.Now().Add(8 * time.Second))
		block := make([]byte, 32*1024)
		for sent := 0; sent < speedLimit; sent += len(block) {
			if _, err := conn.Write(block); err != nil {
				return
			}
		}
		return
	}
	target, ok := targets[string(name)]
	if !ok {
		conn.Write([]byte{1})
		return
	}
	backend, err := net.DialTimeout("tcp", target, timeout)
	if err != nil {
		log.Printf("目标 %q 连接失败: %v", name, err)
		conn.Write([]byte{2})
		return
	}
	defer backend.Close()
	if _, err = conn.Write([]byte{0}); err != nil {
		return
	}
	conn.SetDeadline(time.Time{})
	var stream net.Conn = conn
	if conn.ConnectionState().NegotiatedProtocol == packedTLS {
		stream = pack(conn, nil)
	}
	bridge(stream, backend)
}

type routeState struct {
	tcpEntry, udpEntry entryHistory
	links              atomic.Pointer[linkReport]
	udpHistory         sync.Map
	udpCursor          atomic.Uint64
	route
	directState atomic.Pointer[directHealth]

	penalty time.Duration
	stats   *metrics
	pools   []*pool
}
type client struct {
	probeBackup               int
	quic                      quicPool
	capability                atomic.Int32
	dialer                    net.Dialer
	directTimeout, retryAfter time.Duration
	cfg                       *tls.Config
	endpoints                 []string
	current                   atomic.Int32
	lease                     *lease
}

func (c *client) connect(ctx context.Context, index int, name string) (net.Conn, error) {
	return c.connectData(ctx, index, name, false)
}
func (c *client) connectData(ctx context.Context, index int, name string, compress bool) (net.Conn, error) {
	cfg := c.cfg
	if compress {
		cfg = cfg.Clone()
		cfg.NextProtos = []string{packedTLS, udpALPN}
	}
	dialer := tls.Dialer{Config: cfg, NetDialer: &c.dialer}
	conn, err := dialer.DialContext(ctx, "tcp", c.endpoints[index])
	if err != nil {
		return nil, err
	}
	if compress && conn.(*tls.Conn).ConnectionState().NegotiatedProtocol == udpALPN {
		// Legacy UDP listeners cannot parse a TCP header. No route has been sent.
		conn.Close()
		return c.connect(ctx, index, name)
	}
	end := time.Now().Add(c.dialer.Timeout * 2)
	if d, ok := ctx.Deadline(); ok && d.Before(end) {
		end = d
	}
	conn.SetDeadline(end)
	var status [1]byte
	if _, err = conn.Write(append([]byte{byte(len(name))}, name...)); err == nil {
		_, err = io.ReadFull(conn, status[:])
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	if status[0] != 0 {
		conn.Close()
		return nil, targetError(status[0])
	}
	conn.SetDeadline(time.Time{})
	if compress && conn.(*tls.Conn).ConnectionState().NegotiatedProtocol == packedTLS {
		return pack(conn, nil), nil
	}
	return conn, nil
}

type targetError byte

func (e targetError) Error() string {
	if e == 1 {
		return "服务端未配置该路由"
	}
	return "服务端连接目标失败"
}
func (c *client) switchTo(old, next int) {
	if old != next && c.current.CompareAndSwap(int32(old), int32(next)) {
		log.Printf("新连接使用 %s", c.endpoints[next])
	}
}
func (c *client) rotate(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			old := int(c.current.Load())
			for _, next := range rand.Perm(len(c.endpoints)) {
				if next == old {
					continue
				}
				probe, err := c.connect(ctx, next, "")
				if err != nil {
					continue
				}
				probe.Close()
				c.switchTo(old, next)
				break
			}
		}
	}
}
func (c *client) forward(ctx context.Context, local net.Conn, r *routeState) {
	name := r.Name
	health := r.directState.Load()
	tryDirect := r.Policy.Direct != "relay" && (r.Direct != "" || r.Alternate != "")
	retry := tryDirect && r.Policy.Direct != "only" && health != nil && !health.retryAt.IsZero()
	probe := retry && len(r.pools) > 0
	if retry {
		tryDirect = health.ready(time.Now())
	}
	if tryDirect && probe {
		tryDirect = health.retrying.CompareAndSwap(false, true)
		if tryDirect && health != r.directState.Load() {
			health.retrying.Store(false)
			tryDirect = false
		}
	}
	if tryDirect {
		directTimeout, retryAfter := c.directTimeout, c.retryAfter
		if r.DirectTimeout != "" {
			directTimeout, _ = time.ParseDuration(r.DirectTimeout)
		}
		if r.RetryAfter != "" {
			retryAfter, _ = time.ParseDuration(r.RetryAfter)
		}
		remote, label, err := c.dialDirect(ctx, r, directTimeout)
		if probe && err == nil {
			// Release after publishing the next health state, or on connection close.
			defer health.retrying.Store(false)
		}
		if err == nil {
			defer remote.Close()
			if r.Policy.Direct != "only" && len(r.pools) > 0 {
				watch := &directReply{Conn: remote, route: r, previous: health, ctx: ctx,
					wait: max(3*time.Second, 2*directTimeout), retry: retryAfter}
				defer watch.stop()
				remote = watch
			} else {
				r.directState.Store(&directHealth{})
			}
			log.Printf("%s %s %s", name, label, remote.RemoteAddr())
			r.pipe(ctx, local, remote, label, nil)
			return
		}
		if ctx.Err() != nil {
			if probe {
				health.retrying.Store(false)
			}
			return
		}
		if r.Policy.Direct != "only" && r.failDirect(health, time.Now(), retryAfter) {
			log.Printf("%s 直连连续失败，%s 后允许重试: %v", name, health.backoff(retryAfter), err)
		} else {
			log.Printf("%s 本次直连失败: %v", name, err)
		}
		if probe {
			health.retrying.Store(false)
		}
	}

	if r.Policy.Direct == "only" {
		r.stats.status("直连失败")
		return
	}
	if r.stats == nil {
		return
	}
	_, bytes := r.stats.snapshot(time.Now().Unix())
	bytes = r.prediction(r.stats.recentPressure(time.Now().Unix(), bytes))
	plan := r.plan(bytes, false, true)
	ordered := plan.nodes
	if f := currentFlow(ctx); f != nil {
		f.setDecision(plan)
	}
	if r.Transport == "auto" && len(ordered) > 0 && ordered[0].Type != "tcp" {
		if r.quicTCP(ctx, local, ordered[0]) {
			return
		}
	}
	if r.Policy.Download == "bond" && len(ordered) > 0 && ordered[0].Type != "tcp" && r.bond(ctx, local, ordered, plan.large) {
		return
	}
	for pos, p := range ordered {
		if pos > 0 && r.Transport == "auto" && p.Type != "tcp" && r.quicTCP(ctx, local, p) {
			return
		}
		if p.Type == "tcp" {
			start := time.Now()
			addr := p.client.endpoints[0]
			conn, err := p.client.dialer.DialContext(ctx, "tcp", addr)
			trace(ctx, addr, start, err)
			r.stats.record(addr, start, err)
			r.stats.health(p.Host, err == nil)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				continue
			}
			defer conn.Close()
			log.Printf("%s 外部 TCP 中转 %s", name, addr)
			r.pipe(ctx, local, conn, "中转 "+addr, p.meter)
			return
		}
		if p.client.relayTo(ctx, local, r, p.Host, p.meter, plan.large) {
			return
		}
		if ctx.Err() != nil {
			return
		}
	}
	r.stats.status("无可用线路")
}
func (c *client) relayTo(ctx context.Context, local net.Conn, r *routeState, host string, meter *capacity, large bool) bool {
	if l := c.lease; l != nil {
		start := time.Now()
		selected, err := l.get(c, false)
		trace(ctx, host+" 控制", start, err)
		if err != nil {
			r.stats.record(host+" 控制", start, err)
			r.stats.health(host, false)
			return false
		}
		r.stats.record(host+" 控制", start, nil)
		if selected.relayTo(ctx, local, r, host, meter, large) {
			return true
		}
		l.Lock()
		if l.selected == selected {
			l.release()
		}
		l.Unlock()
		return false
	}
	name := r.Name
	old := int(c.current.Load())
	order := rand.Perm(len(c.endpoints))
	for i, index := range order {
		if index == old {
			order[0], order[i] = order[i], order[0]
			break
		}
	}
	for _, next := range order {
		start := time.Now()
		key := r.key()
		var remote net.Conn
		var err error
		var reply meshReply
		q := r.meshQuery(host, large)
		if r.Policy.Mesh == "adaptive" && len(q.entryPin) > 0 && len(q.Exits) > 0 {
			var primary *pool
			if r.Policy.Download != "off" && r.Policy.Mode != "off" && r.Policy.Traffic != "small" && r.Policy.Large == "bandwidth" && currentFlow(ctx) != nil {
				for _, p := range r.pools {
					if p.Host == host && p.Control != 0 && p.client.lease != nil && p.Mode != "off" {
						primary = p
						break
					}
				}
				if primary != nil {
					q.Download = r.Policy.Download
					if q.Download == "" || q.Download == "bond" {
						q.Download = "auto"
					}
				}
			}
			remote, reply, err = c.connectMesh(ctx, next, q)
			if err == nil && reply.Download {
				if primary == nil || reply.Via != "" {
					remote.Close()
					return false
				}
				raw := remote
				remote, err = downloadStream(ctx, raw, primary, currentFlow(ctx))
				if err == nil && reply.Packed {
					remote = pack(remote, nil)
				}
				if err != nil {
					raw.Close()
					return false
				}
			}
			r.stats.remember(host, reply.Paths)
			for _, path := range reply.Paths {
				if path.Error != "" {
					trace(ctx, host+" → "+path.label(), time.Now().Add(-time.Duration(path.MS)*time.Millisecond), fmt.Errorf("%s", path.Error))
				}
			}
		} else {
			remote, err = c.connectData(ctx, next, key, r.Compress)
		}
		trace(ctx, c.endpoints[next], start, err)
		if ctx.Err() == nil {
			meter.observeTransport("TCP", start, err == nil)
		}
		r.stats.record(c.endpoints[next], start, err)
		if err != nil {
			log.Printf("%s 经 %s 连接失败: %v", name, c.endpoints[next], err)
			if _, ok := err.(targetError); ok || ctx.Err() != nil {
				break
			}
			continue
		}
		defer remote.Close()
		c.switchTo(old, next)
		log.Printf("%s 中转 %s", name, c.endpoints[next])
		r.stats.health(host, true)
		label := "中转 " + c.endpoints[next]
		if reply.Via != "" {
			label += " → " + reply.Via
		}
		r.pipe(ctx, local, remote, label, meter)
		return true
	}
	r.stats.health(host, false)
	return false
}

// Preserve an explicit IPv4 or IPv6 bind, including wildcard addresses.
func listenNetwork(network, address string) string {
	host, _, _ := net.SplitHostPort(address)
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() != nil {
			return network + "4"
		}
		return network + "6"
	}
	return network
}

func run(path string) error {
	c, err := load(path)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if c.Mode == "client" {
		return runClient(ctx, path, c)
	}
	cfg, err := identity(filepath.Dir(path), c.Mode)
	if err != nil {
		return err
	}
	var graph *mesh
	if c.Control != 0 {
		graph, err = loadMesh(filepath.Dir(path), cfg)
		if graph != nil {
			graph.udpRoutes = map[string]string{}
			for _, r := range c.Routes {
				if r.udp() {
					graph.udpRoutes[r.Name] = r.Target
				}
			}
		}
		if err != nil {
			return err
		}
	}
	if !c.BondExit {
		cfg.NextProtos = append(cfg.NextProtos, packedTLS, udpALPN)
	}
	if graph != nil && graph.hub != nil {
		go graph.hub.mirrorLoop(ctx)
		go graph.hub.healthLoop(ctx)
	}
	var endpoints []string
	if c.Control != 0 {
		endpoints = []string{net.JoinHostPort(c.Host, strconv.Itoa(c.Control))}
		if c.ControlBackup != 0 {
			endpoints = append(endpoints, net.JoinHostPort(c.Host, strconv.Itoa(c.ControlBackup)))
		}
	} else {
		for p := c.Ports[0]; p <= c.Ports[1]; p++ {
			endpoints = append(endpoints, net.JoinHostPort(c.Host, strconv.Itoa(p)))
		}
	}
	routes := c.Routes
	targets := map[string]string{}
	for _, r := range routes {
		if r.tcp() {
			targets[r.Name] = r.Target
		}
	}
	routes = nil
	for _, addr := range endpoints {
		routes = append(routes, route{Listen: addr})
	}
	var listeners []net.Listener
	defer func() {
		for _, l := range listeners {
			l.Close()
		}
	}()
	for _, r := range routes {
		l, err := net.Listen(listenNetwork("tcp", r.Listen), r.Listen)
		if err != nil {
			return err
		}
		listeners = append(listeners, l)
	}
	var packetListeners []*quicServer
	if c.QUIC {
		for _, addr := range endpoints {
			listener, err := startQUIC(ctx, addr, c, cfg, graph)
			if err != nil {
				log.Printf("QUIC %s 未启用，保留 TCP/TLS: %v", addr, err)
				continue
			}
			defer listener.Close()
			packetListeners = append(packetListeners, listener)
		}
	}
	var accepts sync.WaitGroup
	failures := make(chan error, len(listeners))
	for i, l := range listeners {
		state := &routeState{route: routes[i]}
		log.Printf("监听 %s %s", l.Addr(), state.Name)
		accepts.Add(1)
		go func() {
			defer accepts.Done()
			for {
				conn, err := l.Accept()
				if err != nil {
					failures <- err
					return
				}
				business.Add(1)
				go func() {
					defer business.Done()
					defer conn.Close()
					if c.Control != 0 {
						serveLeaseGraph(conn, c, cfg, targets, graph)
					} else {
						if c.BondExit {
							serveBond(conn, cfg, targets)
						} else {
							serveStatic(conn, c, cfg, targets)
						}
					}
				}()
			}
		}()
	}
	notifySupervisor("ready")
	select {
	case <-drain:
		cancel()
		for _, l := range packetListeners {
			l.Close()
		}
		if graph != nil && graph.hub != nil {
			graph.hub.Lock()
			graph.hub.Unlock()
		}
		for _, l := range listeners {
			l.Close()
		}
		accepts.Wait()
		drainWorker()
		return nil
	case <-ctx.Done():
		return nil
	case err := <-failures:
		return err
	}
}

// Set only by the Windows GUI build. Workers always use the regular CLI path.
var desktopMain func() bool

// Main starts the configured desktop, supervisor or worker process.
func Main() {
	if !worker && desktopMain != nil && desktopMain() {
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "core-build" {
		fmt.Print(release.CoreBuild)
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "version" {
		fmt.Println(buildLabel)
		return
	}
	if len(os.Args) != 2 {
		log.Fatal("用法: portrelay init | portrelay client.json | portrelay server.json")
	}
	if os.Args[1] == "init" {
		if err := initKeys(); err != nil {
			log.Fatal(err)
		}
		log.Print("已生成 keys/，各端只需自己的私钥和双方证书")
		return
	}
	if !worker && runtime.GOOS != "android" {
		if err := supervise(os.Args[1]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if worker {
		go workerControl()
	}
	if err := run(os.Args[1]); err != nil {
		if err == errRestart {
			log.Print("正在重启核心")
			if os.Getenv("PORTRELAY_MANAGED") == "1" {
				os.Exit(75)
			}
			path, e := os.Executable()
			if e != nil {
				log.Fatal(e)
			}
			child := exec.Command(path, os.Args[1])
			child.Stdout, child.Stderr = os.Stdout, os.Stderr
			if e = child.Start(); e != nil {
				log.Fatal(e)
			}
			return
		}
		log.Fatal(err)
	}
}
