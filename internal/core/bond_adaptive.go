package core

import "time"

func (p policy) uploadRange() (int, int) {
	if p.Upload != "adaptive" || p.Mode == "off" || p.Traffic == "small" {
		return p.UploadPaths, p.UploadPaths
	}
	hi := p.Paths
	if hi == 0 {
		hi = 3
	}
	if p.UploadMax > 0 {
		hi = min(hi, p.UploadMax)
	}
	return max(1, p.UploadMin), hi
}

// The session loop owns the controller. Test one extra path at a time;
// measure only bytes acknowledged by the exit, not queued application data.
type uploadTrial struct {
	delivered   int64
	helper      *bondLane
	idle        time.Time
	start, hold time.Time
	bytes       int
	backlog     int
	baseline    float64
	waiting     bool
	pending     int
}

// A connected standby consumes no upload payload until a sustained transfer
// earns a bounded trial. Only contiguous ACK progress counts toward the gain.
func (a *uploadTrial) primaryStep(now time.Time, paths, hi, proven int, pressure bool) int {
	if a.pending == 0 {
		if a.idle.IsZero() {
			a.idle = now
		}
		if now.Sub(a.idle) >= quietPeriod {
			*a = uploadTrial{hold: a.hold}
			return 1
		}
	} else {
		a.idle = time.Time{}
	}
	if a.start.IsZero() {
		a.start = now
		a.bytes = 0
		return paths
	}
	if pressure {
		a.backlog++
	}
	dt := now.Sub(a.start)
	if dt < 2*time.Second {
		return paths
	}
	rate := float64(a.bytes) / dt.Seconds()
	busy := a.backlog >= 4 && a.pending >= 2*bondBlock
	a.start, a.bytes, a.backlog = now, 0, 0
	if a.baseline > 0 {
		// The trial includes startup time. A late ACK or a successful dial alone
		// cannot keep an extra sender, even if the primary sped up on its own.
		gain := proven >= paths && rate >= a.baseline*1.1
		a.baseline = 0
		a.helper = nil
		if !gain {
			a.hold = now.Add(12 * time.Second)
			return max(1, paths-1)
		}
		a.hold = now.Add(quietPeriod)
	}
	if !busy || rate == 0 || proven < paths {
		return 1
	}
	if paths < hi && a.delivered >= 1<<20 && !now.Before(a.hold) {
		a.baseline = rate
		return paths + 1
	}
	return paths
}

// Reserve a joined lane independently of the number of payload senders.
func (a *uploadTrial) demand(paths, hi int) int {
	if a.baseline == 0 && (a.pending >= 2*bondBlock || a.delivered >= 2*bondBlock) {
		return min(hi, paths+1)
	}
	return paths
}

func (a *uploadTrial) step(now time.Time, paths, lo, hi, active int, pressure bool) int {
	if a.start.IsZero() {
		a.start = now
		return paths
	}
	if a.waiting {
		// Active counts lanes with a payload ACK since this trial started.
		// A completed dial alone is not evidence that the lane can deliver.
		if active >= paths {
			a.waiting = false
			a.start, a.bytes, a.backlog = now, 0, 0
			return paths
		}
		if a.pending > 0 && now.Sub(a.start) < 10*time.Second {
			return paths
		}
		a.waiting = false
		a.start, a.bytes, a.backlog, a.baseline = now, 0, 0, 0
		a.hold = now.Add(3 * time.Second)
		if a.pending == 0 {
			return lo
		}
		return max(lo, paths-1)
	}
	if pressure {
		a.backlog++
	}
	dt := now.Sub(a.start)
	early := paths == lo && (a.bytes >= bondBlock || dt >= uploadStall) && paths < hi && a.pending >= 4*bondBlock && dt >= 400*time.Millisecond && !now.Before(a.hold)
	if !early && dt < 2*time.Second {
		return paths
	}
	rate := float64(a.bytes) / dt.Seconds()
	busy := early || a.backlog >= 4
	a.start, a.bytes, a.backlog = now, 0, 0
	if !busy && rate < 32<<10 {
		a.baseline = 0
		return lo
	}
	if a.baseline > 0 {
		if active < paths || rate < a.baseline*1.1 {
			a.baseline = 0
			a.hold = now.Add(12 * time.Second)
			return max(lo, paths-1)
		}
		a.baseline = 0
	}
	if !busy {
		return max(lo, paths-1)
	}
	if (early || rate > 0) && paths < hi && active >= paths && !now.Before(a.hold) {
		a.waiting = true
		a.baseline = max(1, rate)
		return paths + 1
	}
	return paths
}

// Increase credit gradually up to the measured bandwidth-delay product.
// Back off once per RTT during sustained delay rather than once per block.
func (l *bondLane) adjustCredit(now time.Time, n int) {
	if l.credit == 0 || n < 1024 {
		return
	}
	if l.timing.Slow {
		if !now.Before(l.reduceAfter) {
			l.credit = max(4*bondBlock, l.credit*0.7)
			l.reduceAfter = now.Add(max(l.rtt, 500*time.Millisecond))
		}
		return
	}
	rate := l.rate
	if l.timing.uploadMbps > 0 {
		rate = min(rate, l.timing.uploadMbps*125000)
	}
	target := min(float64(bondWindow*bondBlock), max(6*bondBlock, 2*rate*l.rtt.Seconds()+2*bondBlock))
	if l.credit < target {
		l.credit = min(target, l.credit+float64(n)/4)
	} else {
		l.credit += .03 * (target - l.credit)
	}
}

// Only resend the oldest unconfirmed data block, once. The exit de-duplicates
// by session sequence. A stalled lane remains available for downloads.
func (p *pendingBlock) retryHead(lanes map[string]*bondLane, now time.Time) bool {
	l := p.lane
	if l == nil || p.original != nil || len(p.data) == 0 || now.Sub(p.at) < max(uploadStall, 3*l.rtt) || l.tier(now) != 4 {
		return false
	}
	for _, other := range lanes {
		if other == l || other.tier(now) == 4 || now.Before(other.retryAfter) || len(other.out) >= bondWindow {
			continue
		}
		l.retryAfter = now.Add(15 * time.Second)
		return p.migrate(l)
	}
	return false
}

// Keep one proven sender through helper trials. A helper can take over
// after sustained delivery, or immediately when the primary stops advancing.
func (l *bondLane) keepUpload(next *bondLane, now time.Time) bool {
	if l == nil || now.Before(l.retryAfter) || l.tier(now) == 4 || l.timing.Slow && now.Unix()-l.timing.LastAck < 15 {
		return false
	}
	if l.preferred != next.preferred {
		return l.preferred
	}
	if l.role == roleBackup && next.role != roleBackup {
		return false
	}
	if l.inFlight == 0 && now.Sub(l.uploadAck) > quietPeriod {
		return false
	}
	return next.ackBytes < 4*bondBlock || l.timing.uploadMbps <= 0 || next.timing.uploadMbps < 1.5*l.timing.uploadMbps
}

// Transfer a bounded prefix from the stalled sender. Each block keeps its
// original sequence and either copy can still resolve the outstanding ACK.
func (p *pendingBlock) migrate(l *bondLane) bool {
	if p == nil || p.lane != l || p.original != nil || len(p.data) == 0 {
		return false
	}
	l.inFlight -= len(p.data)
	p.lane = nil
	p.original = l
	return true
}

func (a *uploadTrial) isolate(pending map[uint64]*pendingBlock, base, next uint64, l *bondLane, now time.Time) int {
	count := 1
	for seq := base + 1; seq < next && count < 4; seq++ {
		if pending[seq].migrate(l) {
			count++
		}
	}
	*a = uploadTrial{pending: a.pending, start: now, hold: now.Add(quietPeriod)}
	return count
}
