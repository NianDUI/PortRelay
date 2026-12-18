package core

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// A report is immutable once published. An absent direction is unknown.
const linkTTL = 10 * time.Minute

type linkSample struct {
	From     string  `json:"from"`
	To       string  `json:"to"`
	Sent     int     `json:"sent"`
	Arrived  int     `json:"arrived"`
	Returned int     `json:"returned"`
	Median   float64 `json:"medianMS"`
}
type linkReport struct {
	Network   string       `json:"network"`
	At        int64        `json:"at"`
	Interface string       `json:"interface"`
	Links     []linkSample `json:"links"`
	index     map[[2]string]linkSample
}

func (l *linkReport) fresh(now int64) bool {
	return l != nil && now >= l.At && now-l.At < int64(linkTTL/time.Second)
}
func targetHost(addr string) string {
	h, _, _ := net.SplitHostPort(addr)
	return h
}
func (l *linkReport) validate(c config, network string, now int64) error {
	if network == "" || l.Network != network || !l.fresh(now) || len(l.Links) == 0 || len(l.Links) > 1024 || len(l.Interface) > 64 {
		return errors.New("逐段检测已过期、网络不符或报告为空")
	}
	nodes, targets := map[string]bool{}, map[string]bool{}
	matching := map[string]bool{}
	for _, p := range c.Relays {
		if !p.Disabled && p.Type != "tcp" {
			nodes[p.Host] = true
			iface := displayInterface(p.Host, p.Interface)
			matching[p.Host] = iface == l.Interface || iface == "系统路由" && l.Interface == ""
		}
	}
	for _, r := range c.Routes {
		if !r.Disabled {
			targets[targetHost(r.Direct)] = true
		}
	}
	l.index = make(map[[2]string]linkSample, len(l.Links))
	for _, s := range l.Links {
		k := [2]string{s.From, s.To}
		if s.From == s.To || s.From != "local" && !nodes[s.From] || s.To == "" || (!nodes[s.To] && !targets[s.To]) || l.index[k].Sent != 0 ||
			s.Sent < 1 || s.Sent > 4096 || s.Returned < 0 || s.Arrived < s.Returned || s.Arrived > s.Sent || s.Median < 0 || s.Median > 60000 {
			return errors.New("检测链路或收发计数不合法")
		}
		l.index[k] = s
	}
	// Retain every leg for display, but only index the measured adapter for routing.
	for host, ok := range matching {
		if !ok {
			delete(l.index, [2]string{"local", host})
		}
	}
	return nil
}
func (m *manager) linkFile() string { return filepath.Join(filepath.Dir(m.path), "link-quality.json") }
func (m *manager) loadLinks() {
	var report linkReport
	data, e := os.ReadFile(m.linkFile())
	if e == nil && len(data) <= 256<<10 && json.Unmarshal(data, &report) == nil && report.validate(m.cfg, m.network, time.Now().Unix()) == nil {
		m.publishLinks(&report)
	} else {
		m.publishLinks(nil)
	}
}
func (m *manager) publishLinks(l *linkReport) {
	m.links = l
	for _, entry := range m.entries {
		entry.state.links.Store(l)
	}
}
func (m *manager) linkAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method == "GET" {
		m.Lock()
		defer m.Unlock()
		nodes, targets := []string{}, []string{}
		for _, p := range m.cfg.Relays {
			if !p.Disabled && p.Type != "tcp" {
				nodes = append(nodes, p.Host)
			}
		}
		for _, v := range m.cfg.Routes {
			if !v.Disabled && v.Direct != "" {
				targets = append(targets, targetHost(v.Direct))
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"network": m.network, "report": m.links, "nodes": nodes, "targets": targets, "paused": m.paused})
		return
	}
	var l linkReport
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 192<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(&l) != nil || dec.Decode(new(any)) != io.EOF {
		http.Error(w, "逐段报告格式有误", 400)
		return
	}
	id := networkID()
	m.Lock()
	defer m.Unlock()
	if m.network != id || m.paused || m.links != nil && m.links.At >= l.At {
		http.Error(w, "网络变动、报告重复或转发暂停", 409)
		return
	}
	if err := l.validate(m.cfg, id, time.Now().Unix()); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if err := save(m.linkFile(), l); err != nil {
		http.Error(w, "无法保存逐段报告", 500)
		return
	}
	m.publishLinks(&l)
	w.WriteHeader(http.StatusNoContent)
}

// Three tiers. Never rank unknown as lossless, or delete the last fallback.
func (l *linkReport) tier(a, b string, now int64) int {
	if !l.fresh(now) {
		return 0
	}
	v := l.index[[2]string{a, b}]
	if v.Sent < 16 {
		return 0
	}
	lost := v.Sent - v.Returned
	if lost*2 >= v.Sent {
		return 2
	}
	if lost*5 >= v.Sent {
		return 1
	}
	return 0
}
func (r *routeState) ingressTier(p *pool, now int64) int {
	l := r.links.Load()
	if !l.fresh(now) || r.Policy.Mode == "off" {
		return 0
	}
	if p.meter != nil {
		p.meter.Lock()
		tcp, quic := p.meter.transports["TCP"], p.meter.transports["QUIC"]
		p.meter.Unlock()
		// Give current business-port evidence precedence over a temporary port.
		if (!tcp.OK && now-tcp.At < 30) || (quic.OK && quic.At >= l.At && now-quic.At < 30) {
			return 0
		}
	}
	return l.tier("local", p.Host, now)
}

// UDP chooses an entry transport and a UDP destination leg. Inter-relay
// transport uses TLS, so raw UDP loss there is only a diagnostic.
func (r *routeState) rankUDP(nodes []*pool, n int64, spill bool) {
	l := r.links.Load()
	now := time.Now()
	pin := r.Policy.preferredHost(n)
	if spill {
		pin = r.Policy.LargeNode
	}
	if !l.fresh(now.Unix()) || r.Policy.Mode == "off" || pin != "" && pin != "auto" {
		return
	}
	target := targetHost(r.Direct)
	type class struct {
		busy, forced, failed bool
		role                 int
	}
	groups := make(map[*pool]class, len(nodes))
	tiers := make(map[*pool]int, len(nodes))
	for _, p := range nodes {
		tier := l.tier(p.Host, target, now.Unix())
		if r.Transport == "auto" || r.Datagram {
			tier = max(tier, r.ingressTier(p, now.Unix()))
		}
		tiers[p] = tier
		u := p.usage(now.Unix())
		g := class{busy: u.Busy, forced: u.Forced}
		if spill || r.Policy.large(n) {
			g.role = p.BulkRole.tier()
		}
		groups[p] = g
	}
	penalty := r.penalty
	if penalty == 0 {
		penalty = time.Minute
	}
	r.stats.Lock()
	for _, p := range nodes {
		g := groups[p]
		g.failed = now.Sub(r.stats.failed[p.Host]) < penalty
		groups[p] = g
	}
	r.stats.Unlock()
	// Preserve the scheduler's cooldown, capacity and bulk-role boundaries.
	for len(nodes) > 1 {
		end := 1
		for end < len(nodes) && groups[nodes[end]] == groups[nodes[0]] {
			end++
		}
		sort.SliceStable(nodes[:end], func(i, j int) bool { return tiers[nodes[i]] < tiers[nodes[j]] })
		nodes = nodes[end:]
	}
}
