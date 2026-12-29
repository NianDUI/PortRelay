package core

import (
	"math"
	"sync/atomic"
	"time"
)

// Each route generation owns its history. An old connection finishing after
// a network change cannot nominate a relay on the new network.
type entryChoice struct {
	node *pool
	at   time.Time
}
type entryHistory struct {
	small, large atomic.Pointer[entryChoice]
}

func (r *routeState) recentEntry(udp, large bool) *atomic.Pointer[entryChoice] {
	h := &r.tcpEntry
	if udp {
		h = &r.udpEntry
	}
	if large {
		return &h.large
	}
	return &h.small
}

// Caller holds the metrics lock. Preserve cooldown, overload, pin and role
// boundaries. A measured improvement outside the dead band wins immediately.
func (r *routeState) keepEntry(nodes []*pool, loads map[string]utilization, n int64, udp bool, now time.Time, penalty time.Duration) bool {
	p := r.Policy
	large := p.large(n)
	if p.Mode != "learn" || (udp && r.UDPBalance) || (!large && p.Weighted == "weighted") {
		return false
	}
	if pin := p.preferredHost(n); pin != "" && pin != "auto" {
		return false
	}
	last := r.recentEntry(udp, large).Load()
	if last == nil || now.Sub(last.at) >= 30*time.Second || now.Before(last.at) || last.node == nodes[0] {
		return false
	}
	best := nodes[0]
	for i, node := range nodes {
		if node != last.node {
			continue
		}
		a, b := loads[best.Host], loads[node.Host]
		if node.Mode == "off" || best.Mode == "off" || b.Busy || b.Forced || b.degraded || b.Penalty > a.Penalty || now.Sub(r.stats.failed[node.Host]) < penalty || (large && node.BulkRole.tier() != best.BulkRole.tier()) {
			return false
		}
		if a.latencyMS > 10000 || b.latencyMS > 10000 {
			return false
		}
		switch p.preference(n) {
		case "stable":
			if stability(b) > stability(a)+math.Max(5, stability(a)*.08) {
				return false
			}
		case "bandwidth":
			if a.available() <= 0 || b.available() < a.available()*.95 || b.latencyMS > a.latencyMS+math.Max(5, a.latencyMS*.08) {
				return false
			}
		default:
			return false
		}
		copy(nodes[1:i+1], nodes[:i])
		nodes[0] = node
		return true
	}
	return false
}

type entryPlan struct {
	nodes        []*pool
	large, spill bool
	reason       string
}

// Monitoring shares the ordering rules, but must not consume round-robin credits.
func (r *routeState) plan(n int64, udp, dial bool) entryPlan {
	n = r.prediction(n)
	nodes, spill, kept := r.chooseFor(n, udp)
	large := r.Policy.large(n) || spill
	plan := entryPlan{nodes: nodes, large: large, spill: spill}
	if len(nodes) == 0 {
		return plan
	}
	pin, pref := r.Policy.preferredHost(n), r.Policy.preference(n)
	if spill {
		pin, pref = r.Policy.LargeNode, r.Policy.Large
	}
	switch {
	case pin != "" && pin != "auto" && pin == nodes[0].Host:
		plan.reason = "指定节点"
	case kept:
		plan.reason = "指标接近，沿用近期入口"
	case pref == "bandwidth":
		plan.reason = "剩余带宽优先"
	case pref == "stable" && r.Policy.Mode != "off":
		plan.reason = "低延迟与稳定性优先"
	default:
		plan.reason = "配置顺序"
	}
	first := nodes[0]
	if dial {
		r.distribute(nodes, large)
		if first != nodes[0] {
			plan.reason = "加权分流"
		}
	}
	if !udp && r.Policy.Download == "bond" && r.Policy.Mode != "off" && r.Policy.Traffic == "auto" && nodes[0].Type != "tcp" {
		now := time.Now()
		predicted := r.stats.predictUpload(now.Unix())
		// A busy mapping can carry concurrent uploads and downloads. Start
		// on the requested upload lane while retaining the download fan-out.
		pinned := r.Policy.UploadNode != "" && r.Policy.UploadNode != "auto"
		lo, _ := r.Policy.uploadRange()
		single := lo == 1
		auto := r.Policy.Upload == "adaptive" && !pinned
		if (pin == "" || pin == "auto") && (predicted || pinned && (!large || single) || auto && !large) {
			if r.preferUpload(nodes, now, predicted || !large) {
				plan.reason = "上传首选或剩余上行带宽优先"
				if predicted && r.stats.holdUntil() <= now.Unix() {
					plan.large = !single
				}
			}
		}
	}
	if udp {
		if dial && r.UDPBalance && len(nodes) > 1 && pin == "auto" {
			prev := nodes[0]
			r.balanceUDP(nodes)
			if prev != nodes[0] {
				plan.reason = "UDP 轮换"
			}
		}
		prev := nodes[0]
		r.rankUDP(nodes, n, spill)
		if prev != nodes[0] {
			plan.reason = "UDP 分段丢包较低"
		}
	}
	return plan
}

// Use only fresh upload measurements for automatic promotion. Unknown paths
// retain their ordinary ordering until a sample becomes available.
func (r *routeState) preferUpload(nodes []*pool, now time.Time, allowMeasured bool) bool {
	penalty := r.penalty
	if penalty <= 0 {
		penalty = time.Minute
	}
	best, score := -1, 0.
	measured := false
	for i, p := range nodes {
		if p.Type == "tcp" || p.BulkRole == roleBackup || !allowMeasured && p.Host != r.Policy.UploadNode {
			continue
		}
		u := p.usage(now.Unix())
		if !p.uploadReady(u) {
			continue
		}
		m := r.stats
		m.Lock()
		v := m.bondStats[p.Host]
		var delivered float64
		if r.Policy.Upload == "adaptive" && v != nil && now.Unix()-v.uploadAt < 60 {
			delivered = v.uploadMbps
		}
		blocked := now.Sub(m.failed[p.Host]) < penalty || v != nil && (now.Before(v.retryAfter) || v.Slow && now.Unix()-v.LastAck < 15 || v.Error != "" && now.Unix()-v.LastDial < 15)
		m.Unlock()
		if blocked {
			continue
		}
		if p.Host == r.Policy.UploadNode {
			best = i
			break
		}
		available := u.UploadLimit - u.Up
		if delivered > 0 {
			if u.UploadLimit <= 0 {
				available = delivered
			} else {
				available = min(available, delivered)
			}
		}
		w := available * u.Egress.factor(true) * (1 - u.Penalty) * m.bondFactor(p.Host, now.Unix())
		if u.Exit != nil {
			w *= u.Exit.score()
		}
		if measured && u.Exit == nil {
			continue
		}
		if w > 0 && (w > score*1.1 || !measured && u.Exit != nil) {
			measured = u.Exit != nil
			best, score = i, w
		}
	}
	if best < 0 {
		return false
	}
	first := nodes[best]
	copy(nodes[1:best+1], nodes[:best])
	nodes[0] = first
	return true
}
