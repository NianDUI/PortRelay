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

type route struct {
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
type config struct {
	BondExit        bool   `json:"bondExit,omitempty"`
	TopologyMinutes int    `json:"topologyMinutes,omitempty"`
	SpeedHours      int    `json:"speedHours,omitempty"`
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
		if c.Control != 0 {
			return c, fmt.Errorf("客户端请在节点内配置 control")
		}
		if err := c.validateClient(); err != nil {
			return c, err
		}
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
	conn := tls.Server(raw, cfg)
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(timeout))
	if graph != nil {
		if conn.Handshake() != nil {
			return
		}
		switch conn.ConnectionState().NegotiatedProtocol {
		case syncALPN, exitALPN:
			return
		case meshALPN:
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
	// 零字节开头的保留路由仅用于双向 TLS 内的限量下载测试。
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
	bridge(conn, backend)
}

type routeState struct {
	route
	directState atomic.Pointer[directHealth]
	penalty     time.Duration
	stats       *metrics
	pools       []*pool
}
type client struct {
	capability                atomic.Int32
	dialer                    net.Dialer
	directTimeout, retryAfter time.Duration
	cfg                       *tls.Config
	endpoints                 []string
	current                   atomic.Int32
	lease                     *lease
}

func (c *client) connect(ctx context.Context, index int, name string) (net.Conn, error) {
	dialer := tls.Dialer{Config: c.cfg, NetDialer: &c.dialer}
	conn, err := dialer.DialContext(ctx, "tcp", c.endpoints[index])
	if err != nil {
		return nil, err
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
	if r.Policy.Direct != "relay" && (r.Direct != "" || r.Alternate != "") && (r.Policy.Direct == "only" || health.ready(time.Now())) {
		directTimeout, retryAfter := c.directTimeout, c.retryAfter
		if r.DirectTimeout != "" {
			directTimeout, _ = time.ParseDuration(r.DirectTimeout)
		}
		if r.RetryAfter != "" {
			retryAfter, _ = time.ParseDuration(r.RetryAfter)
		}
		remote, label, err := c.dialDirect(ctx, r, directTimeout)
		if err == nil {
			defer remote.Close()
			r.directState.Store(&directHealth{})
			log.Printf("%s %s %s", name, label, remote.RemoteAddr())
			r.pipe(ctx, local, remote, label, nil)
			return
		}
		if ctx.Err() != nil {
			return
		}
		if r.Policy.Direct != "only" && r.failDirect(health, time.Now(), retryAfter) {
			log.Printf("%s 直连连续失败，%s 后允许重试: %v", name, retryAfter, err)
		} else {
			log.Printf("%s 本次直连失败: %v", name, err)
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
	ordered, spill := r.choose(bytes)
	r.distribute(ordered, r.Policy.large(bytes) || spill)
	if f := currentFlow(ctx); f != nil {
		f.setDecision(r.Policy.large(bytes) || spill, spill)
	}
	if r.Policy.Download == "bond" && len(ordered) > 0 && ordered[0].Type != "tcp" && r.bond(ctx, local, ordered, r.Policy.large(bytes) || spill) {
		return
	}
	for _, p := range ordered {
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
		if p.client.relayTo(ctx, local, r, p.Host, p.meter, r.Policy.large(bytes) || spill) {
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
		key := name
		if r.ServerRoute != "" {
			key = r.ServerRoute
		}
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
			remote, err = c.connect(ctx, next, key)
		}
		trace(ctx, c.endpoints[next], start, err)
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
		if err != nil {
			return err
		}
	}
	if graph != nil && graph.hub != nil {
		go graph.hub.mirrorLoop(ctx)
	}
	var endpoints []string
	if c.Control != 0 {
		endpoints = []string{net.JoinHostPort(c.Host, strconv.Itoa(c.Control))}
	} else {
		for p := c.Ports[0]; p <= c.Ports[1]; p++ {
			endpoints = append(endpoints, net.JoinHostPort(c.Host, strconv.Itoa(p)))
		}
	}
	routes := c.Routes
	targets := map[string]string{}
	for _, r := range routes {
		targets[r.Name] = r.Target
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
		network := "tcp"
		host, _, _ := net.SplitHostPort(r.Listen)
		if ip := net.ParseIP(host); ip != nil {
			network = "tcp6"
			if ip.To4() != nil {
				network = "tcp4"
			}
		}
		l, err := net.Listen(network, r.Listen)
		if err != nil {
			return err
		}
		listeners = append(listeners, l)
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
							serve(conn, cfg, targets)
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
