package core

import (
	"bytes"
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
)

// A row is one node's own observations of authenticated control handshakes.
// Only the TLS identity identifies the reporter. No reported address is dialed.
type peerSample struct {
	To                          string
	At                          int64
	MS, Jitter                  float64
	Attempts, Success, Failures int
}
type peerView struct {
	From string
	peerSample
}
type peerTable map[string]map[string]peerSample

func (s peerSample) fresh(now int64) bool {
	return s.At > 0 && s.At <= now && now-s.At < 300
}
func (s peerSample) next() int64 {
	if s.Failures > 0 {
		return s.At + min(int64(180), 20<<min(s.Failures-1, 4))
	}
	if s.Attempts >= 4 && s.Jitter < 30 {
		return s.At + 150
	}
	return s.At + 60
}
func (s peerSample) observe(now int64, ms float64, ok bool) peerSample {
	if !s.fresh(now) {
		s = peerSample{To: s.To}
	}
	if s.Attempts >= 64 {
		s.Attempts /= 2
		s.Success /= 2
	}
	s.At = now
	s.Attempts++
	if !ok {
		s.Failures = min(32, s.Failures+1)
		return s
	}
	if s.Success > 0 {
		s.Jitter = .75*s.Jitter + .25*math.Abs(ms-s.MS)
	}
	s.MS = ms
	s.Failures = 0
	s.Success++
	return s
}

// The caller holds the hub lock. A disconnected replica cannot keep probing
// with an expired registration list.
func (h *syncHub) peerRegistry() map[string]syncNode {
	if !h.primary() && time.Since(h.lastReplica) >= 5*time.Minute {
		return nil
	}
	nodes := make(map[string]syncNode, len(h.data.Nodes))
	for _, n := range h.data.Nodes {
		nodes[fingerprint(n.Cert)] = n
	}
	if _, ok := nodes[fingerprint(h.self)]; !ok {
		return nil
	}
	return nodes
}
func (h *syncHub) peerReply(raw []byte, now int64) (syncResp, error) {
	nodes := h.peerRegistry()
	if _, ok := nodes[fingerprint(raw)]; !ok || bytes.Equal(h.self, raw) || !certValid(raw, true) {
		return syncResp{}, errors.New("未授权节点")
	}
	out := syncResp{HealthOK: true}
	for id, s := range h.health[fingerprint(h.self)] {
		if _, ok := nodes[id]; ok && s.fresh(now) {
			out.Samples = append(out.Samples, s)
		}
	}
	return out, nil
}
func (h *syncHub) healthView(now int64) []peerView {
	nodes := h.peerRegistry()
	var out []peerView
	for src, row := range h.health {
		from, ok := nodes[src]
		if !ok {
			continue
		}
		for dst, s := range row {
			to, ok := nodes[dst]
			if !ok || !s.fresh(now) {
				continue
			}
			s.To = to.Host
			out = append(out, peerView{from.Host, s})
		}
	}
	slices.SortFunc(out, func(a, b peerView) int {
		if a.From != b.From {
			return strings.Compare(a.From, b.From)
		}
		return strings.Compare(a.To, b.To)
	})
	return out
}
func (h *syncHub) recordPeer(n syncNode, res syncResp, err error, now int64, ms float64) {
	nodes := h.peerRegistry()
	src, dst := fingerprint(h.self), fingerprint(n.Cert)
	if current, ok := nodes[dst]; !ok || current.Host != n.Host || current.ControlBackup != n.ControlBackup || current.Control != n.Control || src == dst {
		return
	}
	if h.health == nil {
		h.health = peerTable{}
	}
	if h.health[src] == nil {
		h.health[src] = map[string]peerSample{}
	}
	s := h.health[src][dst]
	s.To = dst
	// Old servers that don't implement this operation are not failed paths.
	if err != nil || !res.HealthOK {
		if res.Error == "" && err != nil {
			h.health[src][dst] = s.observe(now, 0, false)
		}
		return
	}
	h.health[src][dst] = s.observe(now, ms, true)
	if len(res.Samples) > len(nodes)-1 {
		return
	}
	row := map[string]peerSample{}
	for _, v := range res.Samples {
		if _, ok := nodes[v.To]; !ok || v.To == dst || !v.fresh(now) || v.Attempts < 1 || v.Attempts > 64 || v.Success < 0 || v.Success > v.Attempts || v.Failures < 0 || v.Failures > 32 || v.MS < 0 || v.MS > 30000 || v.Jitter < 0 || v.Jitter > 30000 {
			continue
		}
		row[v.To] = v
	}
	h.health[dst] = row
}
func (h *syncHub) healthLoop(ctx context.Context) {
	retry := map[string]int64{}
	src := fingerprint(h.self)
	for ctx.Err() == nil {
		h.Lock()
		nodes := h.peerRegistry()
		now := time.Now().Unix()
		var target syncNode
		earliest := now + 60
		for id := range retry {
			if _, ok := nodes[id]; !ok {
				delete(retry, id)
			}
		}
		for id, n := range nodes {
			if id == src {
				continue
			}
			due := max(retry[id], h.health[src][id].next())
			if due < earliest {
				target = n
				earliest = due
			}
		}
		change := h.changed
		h.Unlock()
		if earliest > now || target.Host == "" {
			select {
			case <-ctx.Done():
				return
			case <-change:
			case <-time.After(time.Duration(max(1, earliest-now)) * time.Second):
			}
			continue
		}
		probe, cancel := context.WithTimeout(ctx, 8*time.Second)
		elapsed := startMeasurement()
		res, err := exchange(probe, target, h.cert, syncReq{Op: "peerHealth"})
		ms := float64(elapsed()) / float64(time.Millisecond)
		cancel()
		if ctx.Err() != nil {
			return
		}
		now = time.Now().Unix()
		retry[fingerprint(target.Cert)] = now + 180
		if res.HealthOK || err != nil && res.Error == "" {
			delete(retry, fingerprint(target.Cert))
		}
		h.Lock()
		h.recordPeer(target, res, err, now, ms)
		h.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

// Only our own repeated failures affect sorting. Reports from peers are
// informational, and a working data path takes precedence over a failed check.
func (h *syncHub) unhealthyExits(list []meshExit, now int64) map[string]bool {
	if h == nil || len(list) < 2 {
		return nil
	}
	h.Lock()
	defer h.Unlock()
	bad := map[string]bool{}
	nodes := h.peerRegistry()
	row := h.health[fingerprint(h.self)]
	for _, e := range list {
		if e.cfg == nil {
			continue
		}
		id := fingerprint(e.cert)
		if n, ok := nodes[id]; ok && n.Host == e.host {
			if s := row[id]; s.fresh(now) && s.Failures >= 2 {
				bad[e.host] = true
			}
		}
	}
	return bad
}
func peerCost(p *pathStat, now int64, large, unhealthy bool) float64 {
	cost := p.cost(now, large)
	if unhealthy && p.Via != "" && p.Active == 0 && now-p.Success > 90 {
		cost += 6000
	}
	return cost
}
