package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"portrelay/icons"
	"portrelay/internal/release"
	"portrelay/web"
	"strconv"
	"sync"
	"time"
)

var page = web.Page()

type mapping struct {
	packets  *net.UDPConn
	listener net.Listener
	state    *routeState
}

var errRestart = errors.New("restart requested")

type manager struct {
	links             *linkReport
	lan               localLAN
	network           string
	udpGeneration     uint64
	qualityLog        networkLog
	diagnosing        bool
	nextQuality       time.Time
	probing           bool
	nextProbe         time.Time
	probeCursor       int
	paused, autoStart bool
	login             loginItem
	agent             *syncAgent
	history           []flowView
	meters            map[string]*capacity
	testing           map[string]bool
	speedError        map[string]string
	flows             map[string]*flow
	sampleWake        chan struct{}
	sequence          uint64
	checks            map[string]observation
	checkContext      context.Context
	restart           chan struct{}
	sessions          context.Context
	disconnect        context.CancelFunc
	sync.Mutex
	path    string
	ctx     context.Context
	cancel  context.CancelFunc
	cfg     config
	entries map[string]mapping
	warning string
	base    *client
	pools   []*pool
	cert    string
	started time.Time
}

func (m *manager) accept(l net.Listener, addr string) {
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		m.Lock()
		entry := m.entries[addr]
		base := m.base
		if entry.listener != l {
			m.Unlock()
			conn.Close()
			continue
		}
		business.Add(1)
		sessions, finish := m.track(m.sessions, conn, entry.state)
		m.Unlock()
		go func() {
			defer business.Done()
			defer finish()
			defer conn.Close()
			stop := context.AfterFunc(sessions, func() { conn.Close() })
			defer stop()
			base.forward(sessions, conn, entry.state)
		}()
	}
}
func save(path string, c any) error {
	b, e := json.MarshalIndent(c, "", "  ")
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".relay-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_, e = f.Write(append(b, '\n'))
	closeErr := f.Close()
	if e != nil {
		return e
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

// 先验证并预占新增端口，全部成功后再替换配置和入口。
func (m *manager) apply(c config, persist bool) error {
	m.Lock()
	defer m.Unlock()
	return m.applyLocked(c, persist)
}
func (m *manager) reset() error {
	m.Lock()
	defer m.Unlock()
	if err := m.applyLocked(m.cfg, false); err != nil {
		return err
	}
	m.disconnect()
	m.stopLAN()
	m.startLAN()
	m.sessions, m.disconnect = context.WithCancel(m.ctx)
	log.Print("已断开所有业务连接，等待新连接")
	return nil
}
func (m *manager) applyLocked(c config, persist bool) error {
	return m.applyRuntime(c, persist, m.paused)
}
func (m *manager) applyRuntime(c config, persist, paused bool) error {
	select {
	case <-drain:
		return fmt.Errorf("正在切换核心")
	default:
	}
	if m.sessions == nil {
		m.sessions, m.disconnect = context.WithCancel(m.ctx)
	}
	if c.Mode != "client" || persist && c.Web != m.cfg.Web {
		return fmt.Errorf("管理页不能修改运行模式和 Web 地址")
	}
	base := &client{dialer: net.Dialer{Timeout: timeout}}
	base.directTimeout, _ = time.ParseDuration(c.DirectTimeout)
	base.retryAfter, _ = time.ParseDuration(c.RetryAfter)
	{
		if e := configureDialer(&base.dialer, c.Interface); e != nil {
			return e
		}
	}
	m.loadMeters()
	var pools []*pool
	penalty, _ := time.ParseDuration(c.Penalty)
	relayTimeout, _ := time.ParseDuration(c.RelayTimeout)
	if relayTimeout == 0 {
		relayTimeout = timeout
	}
	enabled := 0
	for _, n := range c.Relays {
		if !n.Disabled && n.Type != "tcp" {
			enabled++
		}
	}
	cert := "未配置"

	warning := ""
	tlsCfg, err := identity(filepath.Dir(m.path), "client")
	if err == nil {
		leaf := tlsCfg.Certificates[0].Leaf
		cert = "已加载"
		if leaf != nil {
			cert = "到期 " + leaf.NotAfter.Local().Format("2006-01-02")
			if time.Now().After(leaf.NotAfter) {
				err = fmt.Errorf("客户端证书已过期")
				cert = "已过期"
			}
		}
	}
	if enabled > 0 && err != nil {
		if c.Web == "" {
			return err
		}
		warning = "PortRelay 节点证书未就绪。外部 TCP 和直连不受影响。"
		tlsCfg = nil
	}
	{
		for _, n := range c.Relays {
			if n.Disabled || n.Type != "tcp" && tlsCfg == nil {
				continue
			}
			cl := &client{cfg: tlsCfg, dialer: net.Dialer{Timeout: relayTimeout}}
			if e := configureDialer(&cl.dialer, n.Interface); e != nil {
				return e
			}
			if n.Control != 0 {
				cl.lease = &lease{node: n}
			} else {
				for port := n.Ports[0]; port <= n.Ports[1]; port++ {
					cl.endpoints = append(cl.endpoints, net.JoinHostPort(n.Host, strconv.Itoa(port)))
				}
				cl.current.Store(int32(rand.IntN(len(cl.endpoints))))
			}
			if m.meters[n.Host] == nil {
				m.meters[n.Host] = &capacity{}
			}
			n.tuning = defaults.overlay(c.Policy.tuning).overlay(n.tuning)
			var pin []byte
			if n.Control != 0 && tlsCfg != nil {
				pin = readNodeCert(filepath.Dir(m.path), n.Host, tlsCfg.RootCAs)
			}
			pools = append(pools, &pool{pin: pin, relay: n, client: cl, meter: m.meters[n.Host]})
		}
	}
	next := map[string]mapping{}
	fresh := map[string]net.Listener{}
	packets := map[string]*net.UDPConn{}
	defer func() {
		for _, u := range packets {
			u.Close()
		}
	}()
	defer func() {
		for _, l := range fresh {
			l.Close()
		}
	}()
	for _, r := range c.Routes {
		if _, ok := next[r.Listen]; ok {
			return fmt.Errorf("重复入口 %s", r.Listen)
		}
		override := r.Policy.tuning
		r.Policy = c.Policy.merge(r.Policy)
		key := ""
		if r.Policy.Download == "bond" && r.tcp() {
			key = exitID(r.Policy.ExitCert)
		}
		eligible := make([]*pool, 0, len(pools))
		for _, p := range pools {
			if p.Type != "tcp" || (r.tcp() && p.Route == r.Name) {
				node := p.relay
				node.tuning = node.tuning.overlay(override)
				eligible = append(eligible, &pool{exitKey: key, pin: p.pin, relay: node, client: p.client, meter: p.meter})
			}
		}
		if r.udp() && !r.Disabled && enabled == 0 && (r.Policy.Direct == "relay" || r.Direct == "" && r.Alternate == "") {
			return fmt.Errorf("%s 缺少 UDP 目标，外部 TCP 节点不能转发 UDP", r.Name)
		}
		if !r.Disabled && len(eligible) == 0 && enabled == 0 && (r.Policy.Direct == "relay" || r.Direct == "" && r.Alternate == "") {
			return fmt.Errorf("%s 没有可用目标", r.Name)
		}
		old := m.entries[r.Listen]
		l := old.listener
		if r.Disabled || paused || !r.tcp() {
			l = nil
		} else if l == nil {
			l, err = net.Listen("tcp", r.Listen)
			if err != nil {
				return err
			}
			fresh[r.Listen] = l
		}
		u := old.packets
		if r.Disabled || paused || !r.udp() {
			u = nil
		} else if u == nil {
			a, e := net.ResolveUDPAddr("udp", r.Listen)
			if e != nil {
				return e
			}
			u, e = net.ListenUDP("udp", a)
			if e != nil {
				return e
			}
			packets[r.Listen] = u
		}
		stats := &metrics{}
		if old.state != nil && old.state.network == m.network && old.state.Policy.ExitCert == r.Policy.ExitCert && old.state.Name == r.Name && old.state.ServerRoute == r.ServerRoute && old.state.Direct == r.Direct && old.state.Alternate == r.Alternate {
			stats = old.state.stats
		}
		next[r.Listen] = mapping{packets: u, listener: l, state: &routeState{network: m.network, route: r, stats: stats, pools: eligible, penalty: penalty}}
	}
	if persist {
		if err = save(m.path, c); err != nil {
			return err
		}
	}
	// Commit the local switch only after every requested listener was acquired.
	if paused != m.paused {
		if paused {
			err = save(m.path+".paused", true)
		} else {
			err = os.Remove(m.path + ".paused")
			if os.IsNotExist(err) {
				err = nil
			}
		}
		if err != nil {
			return err
		}
		m.paused = paused
	}
	if m.cancel != nil {
		m.cancel()
	}
	ctx, cancel := context.WithCancel(m.ctx)
	m.cancel = cancel
	for _, e := range next {
		r := e.state
		if r != nil && e.listener != nil && len(r.pools) > 0 && r.Policy.Direct == "prefer" {
			r.recoverDirect = func(h *directHealth, interval time.Duration) { go base.probeDirect(ctx, r, h, interval) }
		}
	}
	m.checkContext = ctx
	m.nextProbe = time.Now().Add(time.Minute)
	m.sampleWake = make(chan struct{}, 1)
	if !paused {
		go m.sampleLoop(ctx, m.sampleWake)
	}
	m.testing = map[string]bool{}
	m.speedError = map[string]string{}
	m.checks = map[string]observation{}
	for addr, old := range m.entries {
		if old.packets != nil && old.packets != next[addr].packets {
			old.packets.Close()
		}
		if old.listener != nil && next[addr].listener != old.listener {
			old.listener.Close()
		}
	}
	m.pools, m.cert = pools, cert
	m.cfg, m.entries, m.warning, m.base = c, next, warning, base
	m.loadLinks()
	if paused {
		m.stopLAN()
	} else {
		m.startLAN()
	}
	if warning != "" {
		log.Print(warning)
	}
	for addr, l := range fresh {
		log.Print("监听 ", addr)
		go m.accept(l, addr)
	}
	fresh = nil
	for addr, u := range packets {
		log.Print("监听 UDP ", addr)
		go m.acceptUDP(u, addr)
	}
	packets = nil
	if paused {
		return nil
	}
	interval, _ := time.ParseDuration(c.Rotate)
	for _, p := range pools {
		if l := p.client.lease; l != nil {
			l.ctx = ctx
			go l.run(p.client, interval)
		} else if len(p.client.endpoints) > 1 {
			go p.client.rotate(ctx, interval)
		}
	}
	// Prime the primary and one eligible upload helper without dialing a target.
	for _, e := range next {
		r := e.state
		if e.listener == nil || r.Policy.Download != "bond" || r.Policy.Upload != "adaptive" || r.Policy.Mode == "off" || r.Policy.Direct == "only" {
			continue
		}
		order := r.plan(0, false, false).nodes
		if len(order) > 0 && order[0].client.lease != nil {
			if roots, err := exitRoots(r.Policy.ExitCert); err == nil {
				order[0].warmBond(roots, &order[0].warm)
				if lo, hi := r.Policy.uploadRange(); hi > lo {
					for _, p := range order[1:] {
						if p.client.lease != nil && p.BulkRole != roleBackup && p.uploadReady(p.usage(time.Now().Unix())) {
							p.warmBond(roots, &p.bulkWarm)
							break
						}
					}
				}
			}
		}
	}
	if persist {
		m.checkLocked()
	}
	return nil
}
func (m *manager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.Lock()
	host := m.cfg.Web
	m.Unlock()
	if r.Host != host {
		http.Error(w, "Host 无效", 403)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'")
	switch {
	case r.Method == "GET" && (r.URL.Path == "/relay.png" || r.URL.Path == "/relay-dark.png" || r.URL.Path == "/favicon.ico"):
		name := r.URL.Path
		if name == "/favicon.ico" {
			name = "/relay.png"
		}
		data, err := icons.PNG.ReadFile(name[1:])
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(data)
	case r.URL.Path == "/" && r.Method == "GET":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		body := page
		if m.agent != nil && !r.URL.Query().Has("builtin") {
			body, _ = m.agent.webPage()
		}
		w.Write(body)
	case r.URL.Path == "/api/package" && r.Method == "GET" && m.agent != nil:
		name := release.Files[release.Platform]
		if name == "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Disposition", "attachment; filename="+name)
		http.ServeFile(w, r, filepath.Join(m.agent.dir, "updates", name))
	case r.URL.Path == "/api/sync" && m.agent != nil && (r.Method == "GET" || r.Method == "POST"):
		if r.Method == "POST" && (r.Header.Get("Origin") != "http://"+host || r.Header.Get("X-PortRelay") != "save" || r.Header.Get("Content-Type") != "application/json") {
			http.Error(w, "来源无效", 403)
			return
		}
		http.NewResponseController(w).SetWriteDeadline(time.Now().Add(90 * time.Second))
		m.agent.api(w, r)
	case r.URL.Path == "/api/links" && r.Method == "GET":
		m.linkAPI(w, r)
	case (r.URL.Path == "/api/links" || r.URL.Path == "/api/topology" || r.URL.Path == "/api/diagnose" || r.URL.Path == "/api/lan") && r.Method == "POST":
		if r.Header.Get("Origin") != "http://"+host || r.Header.Get("X-PortRelay") != "save" || r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "来源无效", 403)
			return
		}
		if r.URL.Path == "/api/links" {
			m.linkAPI(w, r)
			return
		}
		if r.URL.Path == "/api/lan" {
			m.lanAPI(w, r)
			return
		}
		if r.URL.Path == "/api/diagnose" {
			m.diagnose(w, r)
		} else {
			m.topology(w, r)
		}
	case r.URL.Path == "/api/connections" && r.Method == "GET":
		m.listFlows(w, r.URL.Query().Get("history") == "1")
	case (r.URL.Path == "/api/runtime" || r.URL.Path == "/api/speed" || r.URL.Path == "/api/clear" || r.URL.Path == "/api/close" || r.URL.Path == "/api/check" || r.URL.Path == "/api/config" || r.URL.Path == "/api/disconnect" || r.URL.Path == "/api/restart") && r.Method == "POST":
		if r.Header.Get("Origin") != "http://"+host || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-PortRelay") != "save" {
			http.Error(w, "来源无效", 403)
			return
		}
		if r.URL.Path == "/api/runtime" {
			m.changeRuntime(w, r)
			return
		}
		if r.URL.Path == "/api/speed" {
			m.speedTest(w, r.URL.Query().Get("host"), r.URL.Query().Get("mode"))
			return
		}
		if r.URL.Path == "/api/clear" {
			m.Lock()
			m.history = nil
			m.Unlock()
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/api/close" {
			m.closeFlow(w, r.URL.Query().Get("id"))
			return
		}
		if r.URL.Path == "/api/check" {
			m.Lock()
			m.checkLocked()
			m.Unlock()
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if r.URL.Path == "/api/restart" {
			c, err := load(m.path)
			if err != nil || c.Mode != "client" || c.Web != host {
				http.Error(w, "请检查磁盘上的客户端配置及 Web 地址", 400)
				return
			}
			select {
			case m.restart <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if r.URL.Path == "/api/disconnect" {
			notifySupervisor("disconnect")
			if err := m.reset(); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			w.WriteHeader(204)
			return
		}
		b, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if e == nil {
			var c config
			c, e = parseConfig(b)
			if e == nil {
				m.Lock()
				if expected := r.Header.Get("X-Config-Version"); expected != "" && expected != configDigest(m.cfg) {
					e = fmt.Errorf("编辑期间其他设备已修改配置，请重新打开后再保存")
				} else {
					e = m.applyLocked(c, true)
				}
				m.Unlock()
				if e == nil && m.agent != nil {
					m.agent.signal()
				}
			}
		}
		if e != nil {
			http.Error(w, e.Error(), 400)
			return
		}
		w.WriteHeader(204)
	case r.URL.Path == "/api/menu" && r.Method == "GET":
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("login") == "refresh" && m.login.native != "" {
			m.Lock()
			if active, err := m.login.macStatus("status"); err == nil {
				m.autoStart = active
			}
			m.Unlock()
		}
		json.NewEncoder(w).Encode(m.menuSnapshot())
	case r.URL.Path == "/api/state" && r.Method == "GET":
		body := m.snapshot(&metadataCache{})

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(body)
	case r.URL.Path == "/api/events" && r.Method == "GET":
		m.events(w, r)
	default:
		http.NotFound(w, r)
	}
}

var startNativeLAN func(*manager) func()

func runClient(ctx context.Context, path string, c config) error {
	m := &manager{restart: make(chan struct{}, 1), path: path, ctx: ctx, started: time.Now()}
	if err := m.readPause(); err != nil {
		return err
	}
	m.loadQuality()
	m.loadLAN()
	m.login = startupItem(path)
	m.autoStart = m.login.installed()
	loadRules(filepath.Dir(path))
	m.agent = newSyncAgent(m)
	if err := m.apply(c, false); err != nil {
		return err
	}
	defer func() {
		m.Lock()
		defer m.Unlock()
		m.cancel()
		m.stopLAN()
		for _, e := range m.entries {
			if e.packets != nil {
				e.packets.Close()
			}
			if e.listener != nil {
				e.listener.Close()
			}
		}
	}()
	stopEntries := func() {
		m.Lock()
		m.stopLAN()
		m.cancel()
		for addr, v := range m.entries {
			if v.packets != nil {
				v.packets.Close()
				v.packets = nil
				m.entries[addr] = v
			}
			if v.listener != nil {
				v.listener.Close()
				v.listener = nil
				m.entries[addr] = v
			}
		}
		m.Unlock()
		drainWorker()
	}
	if c.Web == "" {
		notifySupervisor("ready")
		select {
		case <-ctx.Done():
		case <-drain:
			stopEntries()
		}
		return nil
	}
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	go m.agent.run(watchCtx)
	m.Lock()
	if !m.paused {
		m.checkLocked()
	}
	m.Unlock()
	l, e := net.Listen("tcp4", c.Web)
	if e != nil {
		return e
	}
	// Start only after claiming the management port. Release the socket
	// before notifying the supervisor so a draining process cannot unlink
	// the next worker's descriptor channel.
	stopNative := func() {}
	if startNativeLAN != nil {
		m.Lock()
		stopNative = sync.OnceFunc(startNativeLAN(m))
		m.Unlock()
		defer stopNative()
	}
	streamCtx, stopStreams := context.WithCancel(ctx)
	defer stopStreams()
	srv := &http.Server{BaseContext: func(net.Listener) context.Context { return streamCtx }, Handler: m, ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}
	defer srv.Close()
	log.Print("管理页 http://", c.Web)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(l) }()
	notifySupervisor("ready")
	select {
	case <-ctx.Done():
		return nil
	case <-drain:
		stopNative()
		stopStreams()
		stopWatch()
		srv.Close()
		stopEntries()
		return nil
	case <-m.restart:
		stopNative()
		stopStreams()
		stop, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(stop)
		return errRestart
	case e := <-done:
		return e
	}
}

// 检查仅验证节点的 TLS 控制与数据通道，不占用业务租约，也不连接目标。
func (m *manager) checkLocked() {
	ctx := m.checkContext
	for _, p := range m.pools {
		if v, ok := m.checks[p.Host]; ok && v.At == "" {
			continue
		}
		m.checks[p.Host] = observation{}
		go func() {
			start := time.Now()
			var err error
			if p.Type == "tcp" {
				conn, e := p.client.dialer.DialContext(ctx, "tcp", p.client.endpoints[0])
				err = e
				if conn != nil {
					conn.Close()
				}
			} else if p.Control != 0 {
				temp := lease{ctx: ctx, node: p.relay}
				_, err = temp.acquire(p.client)
				temp.release()
			} else {
				probe, e := p.client.connect(ctx, int(p.client.current.Load()), "")
				err = e
				if probe != nil {
					probe.Close()
				}
			}
			ob := observation{At: time.Now().Format("15:04:05"), MS: time.Since(start).Milliseconds()}
			if err != nil {
				ob.Error = err.Error()
			}
			m.Lock()
			defer m.Unlock()
			if ctx.Err() == nil {
				m.checks[p.Host] = ob
				p.meter.quality(ob)
				m.noteQuality(p, &ob)
			}
		}()
	}
}

func displayInterface(host, mode string) string {
	if mode == "system" {
		return "系统路由"
	}
	if mode != "" && mode != "auto" {
		return mode
	}
	name, err := autoInterface(net.ParseIP(host))
	if err != nil {
		return "无出口"
	}
	if name == "" {
		return "系统路由"
	}
	return name
}
