package core

import (
	"context"
	"math"
	"time"
)

// A light request can reuse an observation, but must retain its original
// timestamp. Manual throughput tests always take a new sample.
func (m *mesh) recent(route, via string, now int64) (pathStat, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.paths[route][via]
	if p == nil || p.At == 0 || p.At > now {
		return pathStat{}, false
	}
	age := now - p.At
	ttl := int64(90)
	if p.Error != "" {
		ttl = 15
	}
	if age >= ttl {
		return pathStat{}, false
	}
	v := *p
	v.Source = "cached"
	return v, true
}

// A failed automatic scan gets one independent retry, bounded by the
// original signed grant. No background scan can extend the grant or learn
// new destinations. Coalesce simultaneous requests from multiple clients.
func (m *mesh) retryProbe(q meshRequest, list []meshExit, results []pathStat) {
	if !q.Probe || !q.Light || !q.validWindow(time.Now().Unix()) || q.Until-time.Now().Unix() < 25 {
		return
	}
	pending := map[string]int64{}
	for _, p := range results {
		if p.Error != "" && p.Source != "cached" {
			pending[p.Via] = p.At
		}
	}
	if len(pending) == 0 || !m.rechecking.CompareAndSwap(false, true) {
		return
	}
	time.AfterFunc(18*time.Second, func() {
		defer m.rechecking.Store(false)
		select {
		case m.probes <- struct{}{}:
			defer func() { <-m.probes }()
		default:
			return
		}
		m.recheck(q, list, pending)
	})
}
func (m *mesh) recheck(q meshRequest, list []meshExit, pending map[string]int64) {
	if !q.Probe || !q.Light || !q.validWindow(time.Now().Unix()) {
		return
	}
	ctx, cancel := context.WithDeadline(context.Background(), minTime(time.Now().Add(10*time.Second), time.Unix(q.Until, 0)))
	defer cancel()
	for _, e := range list {
		// Signed chains authorize a single data request. Wait for fresh grants.
		if e.chain != nil {
			continue
		}
		at, ok := pending[e.host]
		if !ok || ctx.Err() != nil {
			continue
		}
		m.mu.Lock()
		p := m.paths[q.Route][e.host]
		stale := p == nil || p.At != at || p.Error == "" || p.Active > 0
		m.mu.Unlock()
		if stale {
			continue
		}
		attempt, stop := context.WithTimeout(ctx, 4*time.Second)
		started := time.Now()
		var measure pathStat
		c, err := m.dial(attempt, e, q, &measure)
		if c != nil {
			c.Close()
		}
		stop()
		if ctx.Err() == nil {
			measure.Source = "retry"
			m.observe(q.Route, e.host, time.Since(started), err, 0, measure)
		}
	}
}
func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// Keep the last successful path when the score improvement is marginal.
// Never retain a failed, expired or no-longer-authorized exit.
func (m *mesh) preferRecent(route string, list []meshExit, now int64, large bool) {
	if len(list) < 2 {
		return
	}
	best := m.stat(route, list[0].host).cost(now, large)
	var last int64
	pick := 0
	for i, e := range list {
		p := m.stat(route, e.host)
		if p.LastUsed <= last || now-p.LastUsed/int64(time.Second) > 90 || p.Error != "" || p.At == 0 || now-p.At > 300 {
			continue
		}
		if p.cost(now, large) <= best+math.Max(8, best*.08) {
			pick, last = i, p.LastUsed
		}
	}
	if pick != 0 {
		selected := list[pick]
		copy(list[1:pick+1], list[:pick])
		list[0] = selected
	}
}

func scanDelay(rows []topologyRow, base time.Duration, idle bool) time.Duration {
	for _, row := range rows {
		if row.Error != "" {
			return min(base, time.Minute)
		}
		for _, v := range row.Paths {
			if v.Error != "" {
				return min(base, time.Minute)
			}
		}
	}
	if idle {
		return min(base*2, max(base, 15*time.Minute))
	}
	return base
}

var networkEvents = func(context.Context) <-chan struct{} { return nil }

func (m *manager) refreshNetwork(ctx context.Context, event bool) {
	id := networkID()
	m.Lock()
	defer m.Unlock()
	if ctx.Err() == nil && m.network != "" {
		// Android republishes unchanged routes after screen wake. Resume
		// sync without disturbing UDP associations or LAN connections.
		if event && id == m.network {
			m.agent.reconnect()
			return
		}
		m.switchNetwork(id)
	}
}

// At most one managed entry per round, only for mappings using UDP or
// automatic QUIC. Skip recent business observations and high utilization.
func (m *manager) autoDatagram(ctx context.Context, now time.Time) {
	if m.diagnosing || m.paused || m.cfg.TopologyMinutes < 0 || len(m.testing) > 0 || ctx.Err() != nil {
		return
	}
	eligible := map[string]bool{}
	for _, e := range m.entries {
		r := e.state
		if r == nil || r.Disabled || r.Policy.Direct == "only" || r.Policy.Mode == "off" || (!r.Datagram && r.Transport != "auto") {
			continue
		}
		_, n := r.stats.snapshot(now.Unix())
		if n >= 640<<10 {
			return
		}
		for _, p := range r.pools {
			eligible[p.Host] = true
		}
	}
	var chosen *pool
	var oldest int64
	for _, p := range m.pools {
		if !eligible[p.Host] || p.Type == "tcp" || p.meter == nil || p.client == nil || len(p.pin) == 0 {
			continue
		}
		p.meter.Lock()
		d := p.meter.probe
		recent := max(p.meter.transports["QUIC"].At, p.meter.transports["QUIC DATAGRAM"].At)
		p.meter.Unlock()
		delay := max(300, int64(topologyInterval(m.cfg.TopologyMinutes)/time.Second))
		if d.Sent > 0 && d.Received*2 < d.Sent {
			delay = 120
		}
		if now.Unix()-max(recent, d.At) < delay {
			continue
		}
		if chosen == nil || d.At < oldest {
			chosen, oldest = p, d.At
		}
	}
	if chosen == nil {
		return
	}
	m.diagnosing = true
	go func() {
		attempt, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		d := chosen.diagnose(attempt)
		m.Lock()
		defer m.Unlock()
		m.diagnosing = false
		if ctx.Err() != nil {
			return
		}
		chosen.meter.Lock()
		chosen.meter.probe = d
		chosen.meter.Unlock()
		m.noteQuality(chosen, nil)
	}()
}
