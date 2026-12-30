package core

import (
	"context"
	"crypto/x509"
	"math"
	"slices"
	"time"
)

const quietPeriod = 5 * time.Second
const uploadStall = 2 * time.Second

// Keep measured capacity as the long-term share. Live ACKs bound the
// outstanding window, so a congested fast path cannot hold up every writer.
func bulkLane(lanes map[string]*bondLane, n int) *bondLane {
	var best *bondLane
	var score float64
	now := time.Now()
	tier := servingTier(lanes, now)
	for _, l := range lanes {
		if l.tier(now) != tier {
			continue
		}
		if laneFull(l) || tier == 1 && stableAhead(l, lanes, now) {
			continue
		}
		w := l.share
		if w <= 0 {
			w = .5
		}
		// A persistent backlog or a bad RTT sample reduces a path's share.
		if l.rtt > time.Second {
			w /= min(4, l.rtt.Seconds())
		}
		if l.timing.Slow && now.Unix()-l.timing.LastAck < 15 {
			w *= .65
		}
		if l.preferred {
			w *= 3
		}
		w *= l.direction(now, false)
		v := l.finish + float64(n)/w
		if best == nil || v < score || v == score && l.rtt < best.rtt {
			best, score = l, v
		}
	}
	if best != nil {
		best.finish = score
	}
	return best
}

// Once a higher-capacity lane is delivering, limit the stable lane's
// lead. Re-evaluate on every ACK and release the guard on lost progress.
// The initial burst lets the first route carry traffic during handshakes.
func stableAhead(l *bondLane, lanes map[string]*bondLane, now time.Time) bool {
	if l.reserve == 0 || l.preferred {
		return false
	}
	var lead int64
	for _, other := range lanes {
		if other.role.tier() != 1 || other == l || (!other.preferred && other.share <= l.share) || now.Sub(other.lastAck) > 600*time.Millisecond {
			continue
		}
		lead = max(lead, other.ackBytes)
	}
	return lead >= 4*bondBlock && float64(l.ackBytes+int64(l.inFlight)) > float64(lead)*(1-l.reserve)+4*bondBlock
}
func laneFull(l *bondLane) bool {
	if !l.ready.IsZero() {
		if time.Now().Before(l.ready) {
			return true
		}
		l.ready = time.Time{}
	}
	window := max(4*bondBlock, l.rate*min(1.5, l.rtt.Seconds()+.30))
	if l.bulk && l.reserve == 0 && l.share > 0 {
		// Avoid shrinking a high-RTT path's window on its first delayed ACKs.
		window = max(window, min(32*bondBlock, l.share*125000*min(.45, l.rtt.Seconds())))
	}
	if l.credit > 0 {
		window = l.credit
	}
	return len(l.out) >= bondWindow || float64(l.inFlight) >= window
}

// Rank before checking the window. A full window alone must not spill an
// upload onto an extra path. Control frames and exit downloads are independent.
func uploadLane(lanes map[string]*bondLane, n int, p policy, now time.Time, current *bondLane, probe *uploadTrial) *bondLane {
	if len(lanes) == 1 {
		return bestLane(lanes, n)
	}
	type candidate struct {
		lane   *bondLane
		weight float64
	}
	var top [8]candidate
	count, tier := 0, 6
	limit := p.UploadPaths
	if limit == 0 {
		limit = len(top)
	}
	var helper *bondLane
	if probe != nil && limit == 2 && current != nil && current.tier(now) < 4 && !now.Before(current.retryAfter) {
		helper = probe.helper
	}
	for _, l := range lanes {
		t := l.tier(now)
		// A separate download lane may join during a trial. Do not rotate it
		// into the trial while both trial participants are healthy.
		if helper != nil && helper != current && l != current && l != helper && !l.preferred {
			continue
		}
		// Match the single-lane recovery timer. A short ACK gap should not
		// move a block to a slow helper just because it joined for downloads.
		// Queueing can raise RTT even when the primary delivers continuously.
		// Reduce credit in adjustCredit, but wait for a genuine ACK gap before
		// committing the remaining burst to an untested standby.
		advancing := limit == 1 && p.Upload == "adaptive" && l == current && l.role != roleBackup && now.Sub(l.progress) < uploadStall
		if t == 4 && p.UploadPaths == 1 && (l.preferred || advancing) && now.Sub(l.progress) < uploadStall {
			t = 0
		}
		if t < 4 {
			// Explicit upload preferences outrank download roles. In automatic
			// single-path mode use fresh upload weights across ordinary roles.
			if (p.Upload == "adaptive" || p.UploadPaths == 1 && l.measuredUpload) && l.role != roleBackup && !l.preferred {
				t = 0
			}
			if now.Before(l.retryAfter) || !advancing && l.timing.Slow && now.Unix()-l.timing.LastAck < 15 {
				t = 4
			}
		} else {
			t = 5
		}
		if t > tier {
			continue
		}
		if t < tier {
			count, tier = 0, t
		}
		w := max(.05, l.share)
		if l.ackBytes >= 4*bondBlock {
			w = min(w, max(.05, l.rate/125000))
		}
		if p.Upload == "adaptive" && l.timing.uploadMbps > 0 {
			w = min(w, max(.05, l.timing.uploadMbps))
			w /= 1 + float64(l.inFlight)/max(4*bondBlock, l.credit)
		}
		if p.Upload == "adaptive" && p.Mode == "learn" && !l.preferred {
			w *= l.direction(now, true)
		}
		w /= max(1, l.rtt.Seconds()/.5)
		// In single-path mode, avoid moving a healthy burst between close
		// peers on every ACK. A preferred lane still wins the comparison.
		if limit == 1 && l == current && t < 4 {
			if l.inFlight > 0 || p.Upload == "adaptive" && now.Sub(l.uploadAck) < quietPeriod {
				w = math.Inf(1)
			} else {
				w *= 1.2
			}
		}
		if l.preferred && t < 4 {
			w *= 3
		}
		j := count
		for j > 0 {
			a := top[j-1]
			if a.lane.preferred != l.preferred && t < 4 {
				if a.lane.preferred {
					break
				}
			} else if p.Upload == "adaptive" && limit > 1 && t < 4 && (l == current || a.lane == current) {
				if a.lane == current {
					break
				}
			} else if a.weight > w || a.weight == w && a.lane.host < l.host {
				break
			}
			if j < limit {
				top[j] = a
			}
			j--
		}
		if j < limit {
			top[j] = candidate{l, w}
			count = min(count+1, limit)
		}
	}
	var best *bondLane
	var score float64
	for _, a := range top[:count] {
		l := a.lane
		if laneFull(l) {
			continue
		}
		// A new helper gets a single outstanding probe before it may
		// queue a burst. Let a surviving path run freely if the primary stalls.
		if p.Upload == "adaptive" && limit > 1 && current != nil && top[0].lane == current && tier < 4 && l != current {
			if probe != nil {
				// Bound speculative bytes to half a baseline window and two
				// outstanding blocks. The primary continues to carry the transfer.
				if l.inFlight >= 2*bondBlock || float64(l.windowBytes+l.inFlight) >= max(2*bondBlock, probe.baseline) {
					continue
				}
				a.weight = min(a.weight, top[0].weight*.5)
			}
			if l.ackBytes < 2*bondBlock && l.inFlight > 0 {
				continue
			}
			if l.ackBytes >= 2*bondBlock && l.inFlight >= 2*bondBlock && l.timing.uploadMbps > 0 && l.timing.uploadMbps*2 < current.timing.uploadMbps {
				continue
			}
		}
		v := l.finish + float64(n)/a.weight
		if best == nil || v < score {
			best, score = l, v
		}
	}
	if best != nil {
		best.finish = score
		if probe != nil && limit == 2 && current != nil && best != current {
			probe.helper = best
		}
	}
	return best
}

func (r *routeState) bondCandidates(primary *pool, peers []*pool, n int) []*pool {
	rank, _ := r.choose(int64(r.Policy.Threshold) << 20)
	if node := r.Policy.UploadNode; node != "" && node != "auto" {
		for i, p := range rank {
			if p.Host == node {
				copy(rank[1:i+1], rank[:i])
				rank[0] = p
				break
			}
		}
	}
	allowed := map[*pool]bool{}
	for _, p := range peers {
		allowed[p] = true
	}
	list := []*pool{primary}
	for _, p := range rank {
		if len(list) >= n && p.BulkRole != roleBackup {
			continue
		}
		if p == primary || !allowed[p] {
			continue
		}
		u := p.usage(time.Now().Unix())
		if (r.Policy.Mode == "learn" && u.degraded) || u.Forced || u.Penalty >= .25 || (p.BulkRole.tier() == 1 && u.Limit == 0 && len(list) > 1 && hasMain(rank)) {
			continue
		}
		list = append(list, p)
	}
	return list
}
func (r *routeState) stablePeer(peers []*pool) *pool {
	for _, p := range peers {
		if p.Host == r.Policy.SmallNode {
			return p
		}
	}
	if r.Policy.Small == "stable" && r.Policy.Mode == "learn" {
		// Prefer a measured, available lane after a download. Configuration
		// order alone says nothing about current latency or reliability.
		now := time.Now().Unix()
		best := peers[0]
		top := best.usage(now)
		for _, p := range peers[1:] {
			u := p.usage(now)
			if u.degraded != top.degraded {
				if u.degraded {
					continue
				}
			} else if u.Busy != top.Busy {
				if u.Busy {
					continue
				}
			} else if stability(u) >= stability(top) {
				continue
			}
			best, top = p, u
		}
		return best
	}
	if r.Policy.Small == "stable" {
		for _, p := range r.pools {
			if slices.Contains(peers, p) {
				return p
			}
		}
	}
	return peers[0]
}

type laneResult struct {
	gone bool
	p    *pool
	l    *bondLane
}

func (s *bondSession) managePaths(ctx context.Context, roots *x509.CertPool, h bondHello, first *bondLane, candidates []*pool, boost <-chan struct{}, large bool, extra ...*pool) {
	r := s.f.route
	fixed := r.Policy.Traffic == "large"
	stable := candidates[0]
	for _, p := range candidates {
		if p.Host == h.Stable {
			stable = p
			break
		}
	}
	primary := candidates[0]
	// Do not tear down a healthy upload primary after the download cools.
	if lo, _ := r.Policy.uploadRange(); lo == 1 && first.preferred && !time.Now().Before(first.retryAfter) && (r.Policy.SmallNode == "" || r.Policy.SmallNode == "auto") {
		stable = primary
	}
	active := map[*pool]*bondLane{primary: first}
	remaining := append([]*pool(nil), candidates...)
	for _, p := range extra {
		if !slices.Contains(remaining, p) {
			remaining = append(remaining, p)
		}
	}
	var retiring, joining *pool
	nextReview := time.Now().Add(10 * time.Second)
	dialing := map[*pool]bool{}
	retry := map[*pool]time.Time{}
	delay := map[*pool]time.Duration{}
	results := make(chan laneResult)
	ended := make(chan laneResult)
	monitor := func(p *pool, l *bondLane) {
		go func() {
			select {
			case <-s.ctx.Done():
				return
			case <-l.done:
			}
			select {
			case <-s.ctx.Done():
			case ended <- laneResult{p: p, l: l}:
			}
		}()
	}
	monitor(primary, first)
	until := time.Time{}
	var upUntil time.Time
	uploadCount := 0
	wasBulk := large
	if large {
		until = time.Now().Add(quietPeriod)
	}
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		if s.ctx.Err() != nil {
			return
		}
		now := time.Now()
		download := fixed || now.Before(until)
		bulk := download || now.Before(upUntil)
		wasBulk = wasBulk || bulk
		s.f.bulk.Store(bulk)
		// Make before break. If the stable route is absent, keep a survivor.
		keep := stable
		if active[keep] == nil {
			for _, p := range remaining {
				if active[p] != nil {
					keep = p
					break
				}
			}
		}
		if !bulk && len(active) > 1 {
			s.f.laneChanged("大流量结束，保留 " + keep.Host)
			for p, l := range active {
				if p != keep {
					delete(active, p)
					go l.Close()
					if r.Policy.Upload == "adaptive" && p.BulkRole != roleBackup && p.client.lease != nil {
						p.warmBond(roots, &p.bulkWarm)
					}
				}
			}
		}
		next := time.Time{}
		if bulk && !fixed {
			next = until
			if !download {
				next = upUntil
			}
		}
		limit := r.Policy.Paths
		if limit == 0 {
			limit = 3
		}
		if bulk && !download {
			limit = min(limit, uploadCount)
		}
		if download && limit < 8 && len(remaining) > limit && r.Policy.Large == "bandwidth" && r.Policy.Mode != "off" {
			if !now.Before(nextReview) {
				nextReview = now.Add(10 * time.Second)
				if len(active) == limit && len(dialing) == 0 && !now.Before(upUntil) {
					retiring, joining = r.betterLane(active, remaining, retry, now)
				}
			}
			if next.IsZero() || nextReview.Before(next) {
				next = nextReview
			}
		}
		for _, p := range remaining {
			if active[p] != nil || dialing[p] || p.client.lease.ctx.Err() != nil {
				continue
			}
			if !bulk && len(active) > 0 && (!wasBulk || p != stable) {
				continue
			}
			if now.Before(retry[p]) {
				if next.IsZero() || retry[p].Before(next) {
					next = retry[p]
				}
				continue
			}
			if len(active) > 0 && p.usage(now.Unix()).Forced {
				retry[p] = now.Add(3 * time.Second)
				if next.IsZero() || retry[p].Before(next) {
					next = retry[p]
				}
				continue
			}
			// A reserve is opened only when no ordinary path can be used.
			if p.BulkRole == roleBackup && (len(active) > 0 || len(dialing) > 0) {
				continue
			}
			if len(active)+len(dialing) >= limit && p != joining {
				var spare *pool
				for q := range active {
					if q.BulkRole == roleBackup {
						spare = q
						break
					}
				}
				if spare == nil || len(active) < 2 {
					continue
				}
				old := active[spare]
				delete(active, spare)
				go old.Close()
			}
			dialing[p] = true
			go func() {
				t := time.Now()
				l, err := r.openMeasuredLane(s.ctx, p, roots, h)
				if err != errSessionEnded && s.ctx.Err() == nil {
					trace(ctx, p.Host+" 加入聚合"+muxNote(l), t, err)
				}
				select {
				case results <- laneResult{p: p, l: l, gone: err == errSessionEnded}:
				case <-s.ctx.Done():
					if l != nil {
						l.Close()
					}
				}
			}()
		}
		var wake <-chan time.Time
		if !next.IsZero() {
			timer.Reset(time.Until(next))
			wake = timer.C
		} else {
			timer.Stop()
		}
		select {
		case <-s.ctx.Done():
			return
		case <-wake:
		case uploadCount = <-s.demand:
			upUntil = time.Now().Add(quietPeriod)
		case <-boost:
			until = time.Now().Add(quietPeriod)
		case res := <-ended:
			if active[res.p] == res.l {
				s.f.laneChanged(res.p.Host + " 链路断开，重新选路")
				retry[res.p] = time.Now().Add(time.Second)
				delete(active, res.p)
				if r.Policy.Upload == "adaptive" && time.Now().Before(upUntil) {
					// Keep the survivor and immediately fill the missing slot using a warm peer.
					upUntil = time.Now().Add(quietPeriod)
					if len(active) == 0 {
						retry[res.p] = time.Now().Add(200 * time.Millisecond)
					}
				}
				if len(active) == 0 {
					until = time.Now().Add(quietPeriod)
				}
			}
		case res := <-results:
			p, l := res.p, res.l
			delete(dialing, p)
			var replace *pool
			if p == joining {
				replace = retiring
				retiring, joining = nil, nil
			}
			// Only a verified, explicit negative reply is terminal. During an
			// exit upgrade the draining process can still have working paths.
			if res.gone {
				if len(active) == 0 {
					s.cancel()
					return
				}
				retry[p] = time.Now().Add(30 * time.Second)
				continue
			}
			if l == nil {
				delay[p] = min(30*time.Second, max(time.Second, 2*delay[p]))
				retry[p] = time.Now().Add(delay[p])
				continue
			}
			delay[p] = 0
			if !bulk && len(active) > 0 && (!wasBulk || p != stable) {
				go l.Close()
				continue
			}
			select {
			case <-s.ctx.Done():
				l.Close()
				return
			case s.joins <- l:
			}
			reason := "大流量扩容，加入 " + p.Host
			if !download && uploadCount == 2 && r.Policy.Upload == "adaptive" && r.Policy.UploadMin <= 1 {
				reason = "上传热备就绪 " + p.Host
			}
			if len(active) == 0 {
				reason = "恢复连接，使用 " + p.Host
			} else if !bulk {
				reason = "恢复稳定入口 " + p.Host
			}
			active[p] = l
			monitor(p, l)
			if replace != nil && bulk && active[replace] != nil && len(active) > limit {
				reason = "可用带宽评分更高，" + replace.Host + " → " + p.Host
				old := active[replace]
				delete(active, replace)
				retry[replace] = time.Now().Add(30 * time.Second)
				go old.Close()
			}
			s.f.laneChanged(reason)
			if p.BulkRole != roleBackup {
				for q, old := range active {
					if q.BulkRole == roleBackup {
						delete(active, q)
						go old.Close()
					}
				}
			}
		}
	}
}
func (f *flow) mainDownload(paths []pathView) string {
	var best pathView
	for _, v := range paths {
		if v.Active && (!best.Active || v.DownRate > best.DownRate || v.DownRate == best.DownRate && v.Down > best.Down) {
			best = v
		}
	}
	return best.Host
}

// Size a replacement from spare capacity, but compare it with the incumbent's
// total capacity so this session's own traffic cannot trigger a ping-pong.
func (r *routeState) betterLane(active map[*pool]*bondLane, peers []*pool, retry map[*pool]time.Time, now time.Time) (*pool, *pool) {
	if len(active) >= 8 || r.Policy.Mode == "off" || r.Policy.Large != "bandwidth" {
		return nil, nil
	}
	var old, newcomer *pool
	var low, high float64
	type option struct {
		p         *pool
		score, ms float64
	}
	var options []option
	for p := range active {
		if p.Host == r.Policy.LargeNode || p.Host == r.Policy.UploadNode {
			continue
		}
		u := p.usage(now.Unix())
		score := u.Limit * max(0, 1-u.Penalty) * r.stats.bondFactor(p.Host, now.Unix())
		if old == nil || p.BulkRole.tier() > old.BulkRole.tier() || p.BulkRole.tier() == old.BulkRole.tier() && score < low {
			old, low = p, score
		}
	}
	if old == nil {
		return nil, nil
	}
	for _, p := range peers {
		if active[p] != nil || p.BulkRole == roleBackup || p.BulkRole.tier() > old.BulkRole.tier() || now.Before(retry[p]) || p.client.lease.ctx.Err() != nil {
			continue
		}
		u := p.usage(now.Unix())
		if (r.Policy.Mode == "learn" && u.degraded) || u.Busy || u.Forced || u.Penalty >= .25 {
			continue
		}
		score := u.available() * r.stats.bondFactor(p.Host, now.Unix())
		if score > low*1.3 {
			high = max(high, score)
			options = append(options, option{p, score, u.latencyMS})
		}
	}
	// Keep bandwidth primary. Anchor the tie range to the best score so
	// multiple near-ties cannot gradually displace a much faster candidate.
	var best option
	for _, o := range options {
		if o.score < high*.95 {
			continue
		}
		if newcomer == nil || o.ms < best.ms || o.ms == best.ms && o.score > best.score {
			newcomer, best = o.p, o
		}
	}
	if newcomer == nil {
		return nil, nil
	}
	return old, newcomer
}
