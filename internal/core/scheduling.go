package core

import (
	"context"
	"fmt"
	"math"
	"time"
)

// Zero values inherit the parent setting. A mapping can refine a node's defaults.
type tuning struct {
	Mode     string `json:"schedule,omitempty"`
	LargePct int    `json:"largePct,omitempty"`
	LargeSec int    `json:"largeSec,omitempty"`
	BurstPct int    `json:"burstPct,omitempty"`
	BurstSec int    `json:"burstSec,omitempty"`
	Spill    int    `json:"spillPct,omitempty"`
	Force    int    `json:"forcePct,omitempty"`
	Resume   int    `json:"resumePct,omitempty"`
	Reserve  int    `json:"reservePct,omitempty"`
	Fallback int    `json:"fallbackKBps,omitempty"`
}

var defaults = tuning{Mode: "learn", LargePct: 20, LargeSec: 3, BurstPct: 40, BurstSec: 1, Spill: 60, Force: 80, Resume: 55, Reserve: 25, Fallback: 256}

func (t tuning) overlay(o tuning) tuning {
	if o.Mode != "" {
		t.Mode = o.Mode
	}
	if o.LargePct != 0 {
		t.LargePct = o.LargePct
	}
	if o.LargeSec != 0 {
		t.LargeSec = o.LargeSec
	}
	if o.BurstPct != 0 {
		t.BurstPct = o.BurstPct
	}
	if o.BurstSec != 0 {
		t.BurstSec = o.BurstSec
	}
	if o.Spill != 0 {
		t.Spill = o.Spill
	}
	if o.Force != 0 {
		t.Force = o.Force
	}
	if o.Resume != 0 {
		t.Resume = o.Resume
	}
	if o.Reserve != 0 {
		t.Reserve = o.Reserve
	}
	if o.Fallback != 0 {
		t.Fallback = o.Fallback
	}
	return t
}
func (t tuning) validateTuning() error {
	if t.Mode != "learn" && t.Mode != "measured" && t.Mode != "off" {
		return fmt.Errorf("智能调度模式无效")
	}
	if t.LargePct < 1 || t.LargePct >= t.BurstPct || t.BurstPct > 100 || t.LargeSec < 1 || t.LargeSec > 60 || t.BurstSec < 1 || t.BurstSec > t.LargeSec {
		return fmt.Errorf("大流量比例应小于超大流量比例（1–100%%），持续时间为 1–60 秒，超大流量时间不能更长")
	}
	if t.Resume < 1 || t.Resume >= t.Spill || t.Spill >= t.Force || t.Force > 100 || t.Reserve < 1 || t.Resume >= 100-t.Reserve {
		return fmt.Errorf("需满足恢复 < 开始分流 < 强制分流 ≤ 100%%，恢复与预留之和应小于 100%%")
	}
	if t.Fallback < 1 || t.Fallback > 100000000 {
		return fmt.Errorf("未知带宽阈值超出范围")
	}
	return nil
}

type classifier struct {
	up, down     int64
	last         time.Time
	large, burst int
	level        string
	threshold    float64
}

func (c *classifier) update(now time.Time, up, down int64, limit float64, t tuning) {
	dt := now.Sub(c.last).Seconds()
	if dt < 0.9 {
		return
	}
	rate := float64(max(up-c.up, down-c.down)) / dt / 1000
	c.last, c.up, c.down = now, up, down
	c.threshold = float64(t.Fallback)
	if limit > 0 {
		c.threshold = limit * 125 * float64(t.LargePct) / 100
	}
	c.threshold *= runningRules.Load().TrafficScale
	c.level = "小流量"
	if dt > 2.5 {
		c.large, c.burst = 0, 0
		return
	}
	if rate >= c.threshold {
		c.large++
	} else {
		c.large = 0
	}
	if rate >= c.threshold*float64(t.BurstPct)/float64(t.LargePct) {
		c.burst++
	} else {
		c.burst = 0
	}
	if c.large >= t.LargeSec {
		c.level = "大流量"
	}
	if c.burst >= t.BurstSec {
		c.level = "超大流量"
	}
}

// Short bursts prime subsequent dials. Confirmed downloads also qualify
// for a second downstream path on a negotiated managed connection.
func (m *metrics) noteTraffic(now int64, threshold float64, confirmed, upload bool, policy policy) {
	if policy.Traffic != "auto" || policy.Mode == "off" {
		return
	}
	hold := policy.Hold
	if hold == 0 {
		hold = 60
	}
	hot, learned := &m.hotUntil, &m.learnedUntil
	if upload {
		hot, learned = &m.uploadUntil, &m.uploadLearned
		hold = min(5, hold)
	}
	if policy.Mode == "learn" && learned.Load() > now {
		threshold *= 0.5
	}
	if confirmed {
		m.lastBulk.Store(now)
		if policy.Mode == "learn" {
			learned.Store(now + 300)
		}
	} else {
		m.Lock()
		var recent int64
		for _, b := range m.window {
			if b.sec >= now-2 && b.sec <= now {
				if upload {
					recent += b.up
				} else {
					recent += b.bytes - b.up
				}
			}
		}
		m.Unlock()
		if float64(recent) < max(65536, threshold*1000) {
			return
		}
		hold = min(hold, 5)
	}
	until := now + int64(hold)
	for old := hot.Load(); old < until; old = hot.Load() {
		if hot.CompareAndSwap(old, until) {
			break
		}
	}
}
func (f *flow) sampleTraffic(now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.connected == 0 || f.route == nil {
		return
	}
	t := f.route.Policy.tuning
	limit := 0.0
	if f.node != nil {
		t = f.node.tuning
		u := f.node.usage(now.Unix())
		limit = u.Limit
		if u.UploadLimit > 0 && f.upload.Load()-f.class.up > f.download.Load()-f.class.down {
			limit = u.UploadLimit
		}
	}
	if t.Mode == "off" {
		return
	}
	down := f.download.Load()
	diff := down - f.class.down
	up := f.upload.Load()
	sent := up - f.class.up
	uploading := sent > diff && f.route.Policy.Download == "bond"
	before := f.class.last
	f.class.update(now, up, down, limit, t)
	if before == f.class.last {
		return
	}
	big := f.class.level == "大流量" || f.class.level == "超大流量"
	if big && f.boost != nil && (!uploading || f.expandUpload() || diff >= 32<<10) {
		select {
		case f.boost <- struct{}{}:
		default:
		}
	}
	if big || diff > 0 || uploading {
		f.route.stats.noteTraffic(now.Unix(), f.class.threshold, big, uploading, f.route.Policy)
	}
	if f.downloadStream != nil && big && diff >= 32<<10 && down >= 128<<10 {
		f.downloadStream.promote()
	}
}

func (m *manager) sampleLoop(ctx context.Context, wake <-chan struct{}) {
	// Only wake once a minute when idle. The first connection resumes sampling.
	changes := networkEvents(ctx)
	var lastNetwork time.Time
	minute := time.NewTicker(time.Minute)
	defer minute.Stop()
	tick := time.NewTicker(500 * time.Millisecond)
	half := false
	defer tick.Stop()
	idle := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-changes:
			m.refreshNetwork(ctx, true)
			lastNetwork = time.Now()
		case <-wake:
			if idle >= 3 {
				tick.Reset(500 * time.Millisecond)
			}
			idle = 0
		case now := <-minute.C:
			id := networkID()
			m.Lock()
			if ctx.Err() == nil && m.network != "" {
				m.switchNetwork(id)
				if ctx.Err() == nil && m.cfg.TopologyMinutes >= 0 && now.After(m.nextQuality) && !m.probing && len(m.testing) == 0 {
					m.checkLocked()
					m.nextQuality = now.Add(max(5*time.Minute, topologyInterval(m.cfg.TopologyMinutes)))
				}
			}
			if ctx.Err() == nil {
				m.autoMeasure(now.Unix())
				m.autoTopology(ctx, now)
				m.autoDatagram(ctx, now)
			}
			m.Unlock()
		case now := <-tick.C:
			if changes == nil && now.Sub(lastNetwork) >= 5*time.Second {
				m.refreshNetwork(ctx, false)
				lastNetwork = now
			}
			half = !half
			if half {
				m.Lock()
				flows := make([]*flow, 0, len(m.flows))
				for _, f := range m.flows {
					flows = append(flows, f)
				}
				m.Unlock()
				for _, f := range flows {
					f.preview(now)
				}
				continue
			}
			m.Lock()
			if ctx.Err() != nil {
				m.Unlock()
				return
			}
			if len(m.flows) == 0 {
				idle++
				// Drain both full seconds of the load window before sleeping.
				if idle >= 3 {
					tick.Stop()
				}
			} else {
				idle = 0
			}
			flows := make([]*flow, 0, len(m.flows))
			for _, f := range m.flows {
				flows = append(flows, f)
			}
			for _, p := range m.pools {
				p.learn(now.Unix())
				p.usage(now.Unix())
			}
			for _, e := range m.entries {
				for _, p := range e.state.pools {
					p.usage(now.Unix())
				}
			}
			m.Unlock()
			for _, f := range flows {
				f.preview(now)
				f.sampleTraffic(now)
			}
		}
	}
}

// A sustained peak is a lower bound on capacity. Idle periods never pull it down.
func (p *pool) learn(sec int64) {
	b := p.meter
	b.Lock()
	defer b.Unlock()
	var up, down int64
	for _, v := range b.window {
		if v.sec >= sec-5 && v.sec < sec {
			up += v.up
			down += v.bytes - v.up
			if v.bytes == 0 {
				return
			}
		}
	}
	for i := int64(1); i <= 5; i++ {
		if b.window[(sec-i)%6].sec != sec-i {
			return
		}
	}
	peak := float64(max(up, down)) * 8e-6 / 5
	// Background keepalives cannot establish a useful capacity estimate.
	if peak < 0.064 {
		return
	}
	b.observeSpeed(sec, peak)
	if peak > b.peak || sec-b.peakAt >= 21600 {
		b.peak, b.peakAt = peak, sec
	}
}

// A quiet connection alone is not evidence of a slowdown. Require sustained
// traffic after a recent fast transfer and only schedule a test, never demote.
func (b *capacity) observeSpeed(sec int64, rate float64) {
	if b.sample.weight(sec) == 0 || b.retest {
		return
	}
	if sec != b.lastWindow+1 {
		b.lowSince = 0
	}
	b.lastWindow = sec
	ratio := rate / b.sample.Mbps
	if ratio >= .7 {
		b.fastAt = sec
	}
	if b.fastAt == 0 || sec-b.fastAt > 60 || ratio < .1 || ratio > .4 {
		b.lowSince = 0
		return
	}
	if b.lowSince == 0 {
		b.lowSince = sec
	}
	if sec-b.lowSince >= 14 {
		b.retest = true
	}
}

func (b *capacity) quality(o observation) {
	b.Lock()
	defer b.Unlock()
	now := time.Now().Unix()
	if now-b.qualityAt >= 600 || now < b.qualityAt {
		b.checkFailures, b.latency, b.failRate, b.slow = 0, 0, 0, false
	}
	b.latencyValid = o.Error == ""
	b.failRate *= 0.75
	if o.Error != "" {
		b.failRate += 0.25
		b.checkFailures = min(2, b.checkFailures+1)
	} else {
		b.checkFailures = 0
		if b.latency == 0 {
			b.latency = float64(o.MS)
		}
		b.slow = float64(o.MS) > 2*b.latency && o.MS > 100
		b.latency = b.latency*0.8 + float64(o.MS)*0.2
	}
	b.qualityAt = now
}

func (u utilization) available() float64 {
	r := runningRules.Load()
	return u.Egress.factor(false) * max(0, u.Limit-r.load(u.Up, u.Down)) * max(0, 1-u.Penalty*r.FailureWeight)
}

func (m *manager) autoMeasure(now int64) {
	if p := m.measureCandidate(now); p != nil {
		m.startMeasurements([]*pool{p}, "")
	}
}

// Called under the manager lock. Idle keepalive sockets may remain open.
func (m *manager) measureCandidate(now int64) *pool {
	if m.paused || m.diagnosing || m.probing || len(m.testing) > 0 || m.cfg.SpeedHours <= 0 {
		return nil
	}
	var bytes int64
	for _, e := range m.entries {
		if e.state == nil || e.state.stats == nil {
			continue
		}
		_, n := e.state.stats.snapshot(now)
		bytes += n
		if bytes >= 16<<10 {
			return nil
		}
	}
	for _, p := range m.pools {
		if p.Type == "tcp" || p.Mode == "off" || p.Mbps > 0 {
			continue
		}
		b := p.meter
		b.Lock()
		age := now - b.sample.At
		due := (age >= int64(m.cfg.SpeedHours)*3600 || b.retest && age >= 1800) && now-b.lastTry >= 1800
		b.Unlock()
		if due {
			return p
		}
	}
	return nil
}

// Smooth weighted round-robin. Only actual dials advance the credits,
// never dashboard reads. Stable mode gives the first healthy relay a bonus.
func (r *routeState) distribute(list []*pool, large bool) {
	p := r.Policy
	if len(list) < 2 || p.Weighted != "weighted" || large || p.Traffic != "auto" || p.Mode == "off" || p.SmallNode != "" && p.SmallNode != "auto" {
		return
	}
	now := time.Now()
	weights := make([]float64, len(list))
	for i, node := range list {
		u := node.usage(now.Unix())
		if (r.Policy.Mode == "learn" && u.degraded) || u.Busy || u.Forced || u.Penalty >= .25 || u.available() <= 0 {
			continue
		}
		delay := u.latencyMS
		if delay > 10000 {
			delay = 500
		}
		weights[i] = math.Sqrt(u.available()) / (1 + delay/600)
		if i == 0 && p.Small == "stable" {
			weights[i] *= 2
		}
	}
	m := r.stats
	m.Lock()
	defer m.Unlock()
	if m.credits == nil {
		m.credits = map[string]float64{}
	}
	best := -1
	total := 0.
	for i, node := range list {
		h := node.Host
		if weights[i] <= 0 || now.Sub(m.failed[h]) < r.penalty {
			delete(m.credits, h)
			continue
		}
		total += weights[i]
		m.credits[h] += weights[i]
		if best < 0 || m.credits[h] > m.credits[list[best].Host] {
			best = i
		}
	}
	if best >= 0 {
		winner := list[best]
		m.credits[winner.Host] -= total
		copy(list[1:best+1], list[:best])
		list[0] = winner
	}
}

// One healthy upload path needs no extra handshakes. Open alternatives
// when the first path is not the selected one, or delivery stops progressing.
func (f *flow) expandUpload() bool {
	p := f.route.Policy
	if p.Upload == "adaptive" {
		return false
	}
	return p.UploadPaths != 1 || p.UploadNode != "" && p.UploadNode != "auto" && f.node != nil && f.node.Host != p.UploadNode
}
func (f *flow) preview(now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.node == nil || f.connected == 0 || f.route == nil || f.route.Policy.Mode == "off" {
		return
	}
	down := f.download.Load()
	dt := now.Sub(f.previewAt).Seconds()
	if f.previewAt.IsZero() {
		dt = now.Sub(f.class.last).Seconds()
	}
	if dt < .45 {
		return
	}
	up := f.upload.Load()
	delta, upDelta := down-f.previewDown, up-f.previewUp
	f.previewUp = up
	f.previewAt = now
	f.previewDown = down
	u := f.node.usage(now.Unix())
	upThreshold := u.Threshold
	if u.UploadLimit > 0 {
		upThreshold = u.UploadLimit * 125 * float64(defaults.overlay(f.node.tuning).LargePct) / 100 * runningRules.Load().TrafficScale
	}
	download := delta >= 8192 && float64(delta)/dt >= u.Threshold*1000
	upload := f.route.Policy.Download == "bond" && upDelta >= 8192 && float64(upDelta)/dt >= upThreshold*1000
	if dt > 2 || !download && !upload {
		return
	}
	if f.boost != nil && (download || f.expandUpload()) {
		select {
		case f.boost <- struct{}{}:
		default:
		}
	}
	if f.route.Policy.Traffic == "auto" {
		m := f.route.stats
		m.lastBulk.Store(now.Unix())
		until := now.Unix() + 5
		if upload {
			m.uploadUntil.Store(until)
		}
		if download {
			for old := m.hotUntil.Load(); old < until; old = m.hotUntil.Load() {
				if m.hotUntil.CompareAndSwap(old, until) {
					break
				}
			}
		}
	}
}

// When both directions are hot, compare recent payload instead of letting
// an older download prediction suppress every subsequent upload.
func (m *metrics) predictUpload(now int64) bool {
	if m.uploadUntil.Load() <= now {
		return false
	}
	if m.holdUntil() <= now {
		return true
	}
	m.Lock()
	defer m.Unlock()
	var up, down int64
	for _, b := range m.window {
		if b.sec >= now-2 && b.sec <= now {
			up += b.up
			down += b.bytes - b.up
		}
	}
	return up >= 64<<10 && up > down
}

// The configured hold is an upper bound. One quiet period ends the
// prediction even when the sampler has stopped after the last disconnect.
func (m *metrics) holdUntil() int64 {
	until := m.hotUntil.Load()
	if last := m.lastBulk.Load(); last > 0 {
		return min(until, last+int64(quietPeriod/time.Second))
	}
	return until
}
func (m *metrics) recentPressure(now, n int64) int64 {
	last := m.lastBulk.Load()
	if last == 0 || now-last < int64(quietPeriod/time.Second) || now-last >= 10 {
		return n
	}
	m.Lock()
	defer m.Unlock()
	var recent int64
	for _, v := range m.window {
		if v.sec > last && v.sec <= now {
			recent += v.bytes
		}
	}
	return recent
}
