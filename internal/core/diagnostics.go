package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

type diagnostic struct {
	At             int64
	TCP, Datagram  string
	Sent, Received int
	RTT            float64
}
type hourly struct {
	Hour            int64
	Checks, Success int
	MS              int64
	Mbps            float64
}
type profileQuality struct {
	Exits         map[string]exitSpeed `json:",omitempty"`
	CheckedAt     int64                `json:",omitempty"`
	CheckFailures int                  `json:",omitempty"`
	History       [24]hourly
	Speed         measurement
	Probe         diagnostic
}
type networkLog map[string]map[string]profileQuality

// Store only a digest, not interface addresses or WiFi names.
func networkID() string {
	var fields []string
	if f := os.Getenv("PORTRELAY_NETWORKS"); f != "" {
		if b, e := os.ReadFile(f); e == nil {
			fields = append(fields, string(b))
		}
	}
	links, _ := net.Interfaces()
	for _, l := range links {
		if l.Flags&net.FlagUp == 0 || l.Flags&net.FlagLoopback != 0 || l.Flags&net.FlagPointToPoint != 0 {
			continue
		}
		addrs, _ := l.Addrs()
		for _, a := range addrs {
			ip, sub, e := net.ParseCIDR(a.String())
			if e == nil && ip.IsGlobalUnicast() {
				fields = append(fields, l.Name+sub.String())
			}
		}
	}
	sort.Strings(fields)
	sum := sha256.Sum256([]byte(fmt.Sprint(fields)))
	return fmt.Sprintf("%x", sum[:8])
}
func (m *manager) logPath() string { return filepath.Join(filepath.Dir(m.path), "quality.json") }
func (m *manager) loadQuality() {
	m.network = networkID()
	b, _ := os.ReadFile(m.logPath())
	var data networkLog
	if json.Unmarshal(b, &data) == nil {
		m.qualityLog = data
	}
	if m.qualityLog == nil {
		m.qualityLog = networkLog{}
	}
}
func (m *manager) restoreQuality() {
	now := time.Now().Unix()
	for host, s := range m.qualityLog[m.network] {
		b := &capacity{exits: maps.Clone(s.Exits), sample: s.Speed, probe: s.Probe}
		// Hourly totals are useful for display but cannot establish freshness
		// on their own. Older files without CheckedAt await a new check.
		if s.CheckedAt > 0 && now >= s.CheckedAt && now-s.CheckedAt < 600 {
			for _, h := range s.History {
				if h.Checks <= 0 || h.Hour != s.CheckedAt/3600 || h.Success < 0 || h.Success > h.Checks {
					continue
				}
				b.qualityAt = s.CheckedAt
				b.checkFailures = s.CheckFailures
				b.failRate = 1 - float64(h.Success)/float64(h.Checks)
				if h.Success > 0 {
					b.latencyValid = b.checkFailures == 0
					b.latency = float64(h.MS) / float64(h.Success)
				}
			}
		}
		m.meters[host] = b
	}
}

// Caller holds manager lock. Retain at most 8 recently used networks.
func (m *manager) noteQuality(p *pool, ob *observation) {
	if m.qualityLog == nil {
		return
	}
	sec := time.Now().Unix()
	now := sec / 3600
	if m.qualityLog[m.network] == nil {
		if len(m.qualityLog) >= 8 {
			var victim string
			old := int64(1 << 62)
			for id, peers := range m.qualityLog {
				last := int64(0)
				for _, v := range peers {
					for _, h := range v.History {
						last = max(last, h.Hour)
					}
				}
				if last < old {
					old = last
					victim = id
				}
			}
			delete(m.qualityLog, victim)
		}
		m.qualityLog[m.network] = map[string]profileQuality{}
	}
	x := m.qualityLog[m.network][p.Host]
	h := &x.History[now%24]
	if h.Hour != now {
		*h = hourly{Hour: now}
	}
	if ob != nil {
		x.CheckedAt = sec
		h.Checks++
		if ob.Error == "" {
			h.Success++
			h.MS += ob.MS
		}
	}
	p.meter.Lock()
	if ob != nil {
		x.CheckFailures = p.meter.checkFailures
	}
	x.Speed = p.meter.sample
	x.Exits = maps.Clone(p.meter.exits)
	x.Probe = p.meter.probe
	p.meter.Unlock()
	if x.Speed.At/3600 == now {
		h.Mbps = x.Speed.Mbps
	}
	m.qualityLog[m.network][p.Host] = x
	if err := save(m.logPath(), m.qualityLog); err != nil {
		m.warning = err.Error()
	}
}
func (m *manager) switchNetwork(id string) {
	if id == m.network || m.paused {
		return
	}
	m.agent.reconnect()
	previous, meters := m.network, m.meters
	m.network = id
	m.meters = map[string]*capacity{}
	m.restoreQuality()
	// Returning to a known network warrants a fresh test after the cooldown.
	for _, b := range m.meters {
		b.retest = true
	}
	if err := m.applyRuntime(m.cfg, false, false); err != nil {
		m.network = previous
		m.meters = meters
		m.warning = err.Error()
		return
	}
	// Leave pending replies intact. The next datagram from each client
	// replaces its upstream, even if the network switched A -> B -> A.
	m.udpGeneration++
	m.lan.networkChanged()
	for _, e := range m.entries {
		s := e.state.stats
		s.Lock()
		clear(s.failed)
		clear(s.paths)
		clear(s.bondStats)
		clear(s.probes)
		s.Unlock()
	}
	m.checkLocked()
	m.nextProbe = time.Time{}
	m.nextQuality = time.Now().Add(5 * time.Minute)
	m.autoTopology(m.checkContext, time.Now())
	m.autoDatagram(m.checkContext, time.Now())
}
func (p *pool) diagnose(ctx context.Context) diagnostic {
	d := diagnostic{At: time.Now().Unix()}
	start := time.Now()
	if p.Type == "tcp" {
		c, e := p.client.dialer.DialContext(ctx, "tcp", p.endpoint())
		if e != nil {
			d.TCP = e.Error()
		} else {
			c.Close()
			d.TCP = fmt.Sprintf("TCP %d ms", time.Since(start).Milliseconds())
		}
		d.Datagram = "外部 TCP"
		return d
	}
	cfg := p.client.cfg.Clone()
	cfg.NextProtos = []string{udpALPN}
	control, e := p.client.controlTLS(ctx, p.endpoint(), p.ControlBackup, cfg, 5*time.Second)
	if e != nil {
		d.TCP = e.Error()
	} else {
		control.Close()
		d.TCP = fmt.Sprintf("TLS %d ms", time.Since(start).Milliseconds())
		if p.ControlBackup != 0 {
			_, port, _ := net.SplitHostPort(control.RemoteAddr().String())
			d.TCP += " · 端口 " + port
		}
	}
	c, e := p.native(ctx, "")
	if e != nil {
		d.Datagram = e.Error()
		return d
	}
	ch := packetChannel(c)
	defer ch.Close()
	ch.SetDeadline(time.Now().Add(3 * time.Second))
	var sent [8]func() time.Duration
	for i := range sent {
		b := make([]byte, 16)
		b[0] = byte(i)
		sent[i] = startMeasurement()
		if _, e = ch.Write(b); e != nil {
			d.Datagram = e.Error()
			break
		}
		d.Sent++
	}
	seen := [8]bool{}
	for d.Received < d.Sent {
		var b [16]byte
		n, e := ch.Read(b[:])
		if e != nil {
			d.Datagram = e.Error()
			break
		}
		i := int(b[0])
		if n != 16 || i >= d.Sent || seen[i] {
			continue
		}
		seen[i] = true
		d.Received++
		d.RTT += sent[i]().Seconds() * 1000
	}
	if d.Received > 0 {
		d.RTT /= float64(d.Received)
	}
	return d
}
func (m *manager) diagnose(w http.ResponseWriter, r *http.Request) {
	m.Lock()
	if m.paused || m.diagnosing {
		m.Unlock()
		http.Error(w, "转发已暂停或正在诊断", 409)
		return
	}
	m.diagnosing = true
	nodes := append([]*pool(nil), m.pools...)
	ctx, cancel := context.WithTimeout(m.checkContext, 15*time.Second)
	stop := context.AfterFunc(r.Context(), cancel)
	m.Unlock()
	defer stop()
	defer cancel()
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(18 * time.Second))
	results := m.runDiagnostics(ctx, nodes)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(results)
}
func (m *manager) runDiagnostics(parent context.Context, nodes []*pool) map[string]diagnostic {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	results := map[string]diagnostic{}
	for _, p := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := p.diagnose(ctx)
			m.Lock()
			defer m.Unlock()
			if ctx.Err() != nil {
				return
			}
			p.meter.Lock()
			p.meter.probe = d
			p.meter.Unlock()
			m.noteQuality(p, nil)
			results[p.Host] = d
		}()
	}
	wg.Wait()
	m.Lock()
	m.diagnosing = false
	m.Unlock()
	return results
}

func stability(u utilization) float64 {
	delay := u.latencyMS
	if delay > 10000 {
		delay = 500
	}
	return delay*(1+u.Penalty) + u.Penalty*2000
}
