package core

import (
	"fmt"
	"time"
)

type observation struct {
	At    string `json:"at"`
	MS    int64  `json:"ms"`
	Error string `json:"error,omitempty"`
}

func (m *metrics) record(label string, start time.Time, err error) {
	if m == nil {
		return
	}
	m.Lock()
	defer m.Unlock()
	ob := observation{At: time.Now().Format("15:04:05"), MS: time.Since(start).Milliseconds()}
	if err != nil {
		ob.Error = err.Error()
	}
	if m.attempts == nil {
		m.attempts = map[string]observation{}
	}
	m.attempts[label] = ob
}
func (m *metrics) begin(label string) func() {
	m.Lock()
	if m.active == nil {
		m.active = map[string]int{}
	}
	m.active[label]++
	m.last = label
	m.Unlock()
	return func() {
		m.Lock()
		defer m.Unlock()
		m.active[label]--
		if m.active[label] == 0 {
			delete(m.active, label)
		}
	}
}
func (r *routeState) report() map[string]any {
	now := time.Now()
	m := r.stats
	last, total := m.snapshot(now.Unix())
	pred := r.prediction(m.recentPressure(now.Unix(), total))
	plan := r.plan(pred, !r.tcp(), false)
	order, spill := plan.nodes, plan.spill
	next := ""
	speeds := map[string]exitSpeed{}
	var candidates []string
	for _, p := range order {
		candidates = append(candidates, p.Host)
		if p.exitKey != "" && p.meter != nil {
			p.meter.Lock()
			if v, ok := p.meter.exits[p.exitKey]; ok {
				speeds[p.Host] = v
			}
			p.meter.Unlock()
		}
	}
	if len(candidates) > 0 {
		next = candidates[0]
	}
	pin, pref := r.Policy.preferredHost(pred), r.Policy.preference(pred)
	if spill {
		pin, pref = r.Policy.LargeNode, r.Policy.Large
	}
	m.Lock()
	defer m.Unlock()
	summary, active, count := r.menuStatusLocked()
	attempts := map[string]observation{}

	for k, v := range m.attempts {
		attempts[k] = v
	}
	var up, down int64
	for _, b := range m.window {
		if b.sec == now.Unix()-1 || b.sec == now.Unix()-2 {
			up += b.up
			down += b.bytes - b.up
		}
	}
	retry := int64(0)
	if health := r.directState.Load(); r.Policy.Direct == "prefer" && !health.ready(now) {
		retry = int64((health.retryAt.Sub(now) + time.Second - 1) / time.Second)
	}
	return map[string]any{"selectionReason": plan.reason, "candidates": candidates, "supportsAutoTopology": true, "supportsBulkRoles": true, "exitSpeeds": speeds, "supportsAdaptiveUpload": true, "supportsUpload": true, "supportsBond": true, "holdLeft": max(0, m.holdUntil()-now.Unix()), "last": last, "bytes": total, "next": next, "spill": spill, "preference": pref, "policy": r.Policy,
		"active": active, "count": count, "summary": summary, "attempts": attempts, "upload": m.upload, "download": m.download,
		"upRate": up / 2, "downRate": down / 2, "retry": retry, "large": r.Policy.large(pred) || spill, "preferredHost": pin}
}

// Caller holds the route metrics lock. Menu polling never probes interfaces or ranks nodes.
func (r *routeState) menuStatusLocked() (string, map[string]int, int) {
	active := make(map[string]int, len(r.stats.active))
	count := 0
	for k, v := range r.stats.active {
		active[k] = v
		count += v
	}
	summary := fmt.Sprintf("%d 条连接", count)
	if count == 0 {
		summary = "空闲"
	}
	if r.Disabled {
		summary = "已暂停"
	}

	return summary, active, count
}
