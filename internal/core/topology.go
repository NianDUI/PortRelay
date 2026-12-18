package core

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

type topologyRow struct {
	Entry string `json:"entry"`
	meshReply
}

type probeResult struct {
	At     int64  `json:"at"`
	Error  string `json:"error,omitempty"`
	Source string `json:"source"`
}

func topologyInterval(minutes int) time.Duration {
	if minutes < 0 {
		return 0
	}
	if minutes == 0 {
		minutes = 5
	}
	return time.Duration(minutes) * time.Minute
}
func meshEnabled(r *routeState) bool {
	return r != nil && r.tcp() && !r.Disabled && r.Policy.Direct != "only" && r.Policy.Mesh == "adaptive"
}

// Called with the manager lock, on the existing minute tick. Skip busy periods
// and rotate mappings so adding more mappings doesn't multiply probe traffic.
func (m *manager) autoTopology(ctx context.Context, now time.Time) {
	interval := topologyInterval(m.cfg.TopologyMinutes)
	if interval == 0 || m.paused || m.probing || len(m.testing) > 0 || now.Before(m.nextProbe) || ctx.Err() != nil {
		return
	}
	var total int64
	for _, e := range m.entries {
		_, n := e.state.stats.snapshot(now.Unix())
		total += n
		if total >= 640<<10 {
			return
		}
	}
	routes := m.cfg.Routes
	for i := 0; i < len(routes); i++ {
		at := (m.probeCursor + i) % len(routes)
		r := m.entries[routes[at].Listen].state
		if !meshEnabled(r) {
			continue
		}
		found := false
		for _, p := range r.pools {
			if p.Control != 0 && p.Type != "tcp" && len(p.pin) > 0 {
				found = true
				break
			}
		}
		if !found {
			continue
		}
		m.nextProbe = now.Add(interval)
		m.probeCursor = (at + 1) % len(routes)
		m.probing = true
		go func() {
			rows := m.runTopology(ctx, r, true)
			m.Lock()
			defer m.Unlock()
			if ctx.Err() == nil && m.entries[r.Listen].state == r && m.nextProbe.Equal(now.Add(interval)) {
				m.nextProbe = now.Add(scanDelay(rows, interval, total == 0))
			}
		}()
		return
	}
}
func (m *manager) runTopology(parent context.Context, route *routeState, auto bool) []topologyRow {
	defer func() { m.Lock(); m.probing = false; m.Unlock() }()
	ctx, cancel := context.WithTimeout(parent, 18*time.Second)
	defer cancel()
	source := "manual"
	if auto {
		source = "auto"
	}
	var rows []topologyRow
	var nodes []*pool
	for _, p := range route.pools {
		if p.Type == "tcp" || p.Control == 0 || auto && len(p.pin) == 0 {
			continue
		}
		nodes = append(nodes, p)
		rows = append(rows, topologyRow{Entry: p.Host})
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i, p := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				rows[i].Error = ctx.Err().Error()
				return
			}
			defer func() { <-slots }()
			q := route.meshQuery(p.Host, false)
			q.Probe = true
			q.Light = auto
			q.Echo = true
			c := client{probeBackup: p.ControlBackup, cfg: p.client.cfg, dialer: p.client.dialer, endpoints: []string{net.JoinHostPort(p.Host, strconv.Itoa(p.Control))}}
			conn, reply, err := c.connectMesh(ctx, 0, q)
			if conn != nil {
				conn.Close()
			}
			if parent.Err() != nil {
				return
			}
			if err != nil {
				reply.Error = err.Error()
			} else {
				for j := range reply.Paths {
					if reply.Paths[j].Source == "" {
						reply.Paths[j].Source = source
					}
				}
				route.stats.remember(p.Host, reply.Paths)
				// Only the entry handshake is proven here. Never use a whole mesh scan
				// as a latency sample or attribute a target failure to the entry.
				if len(reply.Paths) > 0 && p.meter != nil {
					p.meter.Lock()
					p.meter.failRate *= .75
					p.meter.Unlock()
				}
			}
			rows[i].meshReply = reply
			stats := route.stats
			stats.Lock()
			if stats.probes == nil {
				stats.probes = map[string]probeResult{}
			}
			stats.probes[p.Host] = probeResult{time.Now().Unix(), reply.Error, source}
			stats.Unlock()
		}()
	}
	wg.Wait()
	if m.agent != nil && parent.Err() == nil {
		go m.agent.shareMeasurements(route.Name, rows)
	}
	return rows
}
func (m *manager) topology(w http.ResponseWriter, r *http.Request) {
	m.Lock()
	route := m.entries[r.URL.Query().Get("listen")].state
	if !meshEnabled(route) {
		m.Unlock()
		http.Error(w, "请选择已启用网状中转的映射", 400)
		return
	}
	if m.probing || len(m.testing) > 0 {
		m.Unlock()
		http.Error(w, "正在测速或检测路径，请稍后再试", 409)
		return
	}
	m.probing = true
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(m.checkContext, cancel)
	m.Unlock()
	defer cancel()
	defer stop()
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(20 * time.Second))
	rows := m.runTopology(ctx, route, false)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rows)
}

func (m *manager) meshStatus() map[string]any {
	m.Lock()
	defer m.Unlock()
	capabilities := map[string]string{}
	probes := map[string]map[string]probeResult{}
	quality := map[string]map[string]bondQuality{}
	paths := map[string]map[string][]pathStat{}
	for _, p := range m.pools {
		if p.Type == "tcp" || p.Control == 0 {
			continue
		}
		status := "待确认"
		switch p.client.capability.Load() {
		case 1:
			status = "支持双跳"
		case -1:
			status = "仅单跳"
		}
		if len(p.pin) == 0 {
			status = "缺少独立证书"
		}
		capabilities[p.Host] = status
	}
	now := time.Now().Unix()
	for addr, e := range m.entries {
		stats := e.state.stats
		stats.Lock()
		probes[addr] = map[string]probeResult{}
		quality[addr] = map[string]bondQuality{}
		for host, v := range stats.probes {
			if now-v.At < 3600 {
				probes[addr][host] = v
			}
		}
		for host, v := range stats.bondStats {
			if now-v.At < 300 {
				quality[addr][host] = *v
			}
		}
		paths[addr] = map[string][]pathStat{}
		for h, results := range stats.paths {
			if _, ok := capabilities[h]; !ok {
				continue
			}
			for via, x := range results {
				if _, ok := capabilities[via]; via != "" && !ok {
					continue
				}
				if now-x.At < 3600 {
					paths[addr][h] = append(paths[addr][h], x)
				}
			}
		}
		stats.Unlock()
	}
	hist := map[string][]hourly{}
	probesUDP := map[string]diagnostic{}
	for _, p := range m.pools {
		v := m.qualityLog[m.network][p.Host]
		for _, h := range v.History {
			if h.Hour > now/3600-24 && h.Hour <= now/3600 {
				hist[p.Host] = append(hist[p.Host], h)
			}
		}
		if v.Probe.At > 0 {
			probesUDP[p.Host] = v.Probe
		}
	}
	var health []peerView
	if m.agent != nil {
		m.agent.mu.Lock()
		for _, v := range m.agent.health {
			if v.fresh(now) {
				health = append(health, v)
			}
		}
		m.agent.mu.Unlock()
	}
	return map[string]any{"peerHealth": health, "links": m.links, "linksFresh": m.links.fresh(now), "history": hist, "diagnostics": probesUDP, "capabilities": capabilities, "paths": paths, "probes": probes, "quality": quality, "probing": m.probing, "interval": int(topologyInterval(m.cfg.TopologyMinutes).Minutes())}
}
