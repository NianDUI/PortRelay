package main

import (
	"context"
	"crypto/x509"
	"time"
)

const quietPeriod = 5 * time.Second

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
	window := max(4*bondBlock, l.rate*min(1.5, l.rtt.Seconds()+.30))
	if l.bulk && l.reserve == 0 && l.share > 0 {
		// Avoid shrinking a high-RTT path's window on its first delayed ACKs.
		window = max(window, min(32*bondBlock, l.share*125000*min(.45, l.rtt.Seconds())))
	}
	return len(l.out) >= 96 || float64(l.inFlight) >= window
}
func (r *routeState) bondCandidates(primary *pool, peers []*pool, n int) []*pool {
	rank, _ := r.choose(int64(r.Policy.Threshold) << 20)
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
		if u.Forced || u.Penalty >= .25 || (p.BulkRole.tier() == 1 && u.Limit == 0 && len(list) > 1 && hasMain(rank)) {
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
	if r.Policy.Small == "stable" {
		for _, p := range r.pools {
			for _, q := range peers {
				if p == q {
					return p
				}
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

func (s *bondSession) managePaths(ctx context.Context, roots *x509.CertPool, h bondHello, first *bondLane, candidates []*pool, boost <-chan struct{}, large bool) {
	r := s.f.route
	fixed := r.Policy.Traffic == "large"
	stable := r.stablePeer(candidates)
	primary := candidates[0]
	active := map[*pool]*bondLane{primary: first}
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
		bulk := fixed || now.Before(until)
		wasBulk = wasBulk || bulk
		s.f.bulk.Store(bulk)
		// Make before break. If the stable route is absent, keep a survivor.
		keep := stable
		if active[keep] == nil {
			for _, p := range candidates {
				if active[p] != nil {
					keep = p
					break
				}
			}
		}
		if !bulk && len(active) > 1 {
			for p, l := range active {
				if p != keep {
					delete(active, p)
					go l.Close()
				}
			}
		}
		next := time.Time{}
		if bulk && !fixed {
			next = until
		}
		limit := r.Policy.Paths
		if limit == 0 {
			limit = 3
		}
		for _, p := range candidates {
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
			if len(active)+len(dialing) >= limit {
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
		case <-boost:
			until = time.Now().Add(quietPeriod)
		case res := <-ended:
			if active[res.p] == res.l {
				retry[res.p] = time.Now().Add(time.Second)
				delete(active, res.p)
				if len(active) == 0 {
					until = time.Now().Add(quietPeriod)
				}
			}
		case res := <-results:
			p, l := res.p, res.l
			delete(dialing, p)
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
			active[p] = l
			monitor(p, l)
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
