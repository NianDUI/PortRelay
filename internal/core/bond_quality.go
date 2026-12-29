package core

import (
	"context"
	"crypto/x509"
	"errors"
	"math"
	"math/bits"
	"time"
)

// A client-to-exit observation is not interchangeable with the entry's
// measurement of its own last hop. Keep the two sets of samples separate.
type bondQuality struct {
	At         int64   `json:"at"`
	LastDial   int64   `json:"lastDial"`
	LastAck    int64   `json:"lastAck"`
	DialMS     float64 `json:"dialMS"`
	RTT        float64 `json:"rtt"`
	Jitter     float64 `json:"jitter"`
	Samples    int     `json:"samples"`
	OK         int     `json:"ok"`
	Slow       bool    `json:"slow"`
	Error      string  `json:"error,omitempty"`
	uploadAt   int64
	uploadMbps float64
	retryAfter time.Time
	outcomes   uint32
	baseline   float64
	since      int64
}

func (m *metrics) bondQualityLocked(host string, now int64) *bondQuality {
	if m.bondStats == nil {
		m.bondStats = make(map[string]*bondQuality)
	}
	v := m.bondStats[host]
	if v == nil || now-v.At >= 300 {
		v = &bondQuality{}
		m.bondStats[host] = v
	}
	v.At = now
	return v
}
func (m *metrics) bondAttempt(host string, start time.Time, err error) {
	if m == nil || errors.Is(err, errSessionEnded) || errors.Is(err, context.Canceled) {
		return
	}
	m.Lock()
	defer m.Unlock()
	now := time.Now().Unix()
	v := m.bondQualityLocked(host, now)
	v.LastDial = now
	v.Samples = min(32, v.Samples+1)
	v.outcomes <<= 1
	if err == nil {
		v.outcomes |= 1
		v.DialMS = time.Since(start).Seconds() * 1000
		v.Error = ""
	} else {
		v.DialMS = 0
		v.Error = err.Error()
	}
	v.OK = bits.OnesCount32(v.outcomes)
}
func (v *bondQuality) observeRTT(now int64, ms float64) {
	if v.LastAck == 0 || now-v.LastAck > 15 {
		v.baseline = ms
		v.RTT = ms
		v.Jitter = 0
		v.Slow = false
		v.since = 0
	} else {
		v.Jitter += (math.Abs(ms-v.RTT) - v.Jitter) / 8
		v.RTT += (ms - v.RTT) / 4
		v.baseline = min(v.baseline*1.003, v.RTT)
		threshold := max(v.baseline*1.6, v.baseline+40)
		change := !v.Slow && v.RTT > threshold || v.Slow && v.RTT < max(v.baseline*1.3, v.baseline+20)
		if !change {
			v.since = 0
		} else if v.since == 0 {
			v.since = now
		} else if !v.Slow && now-v.since >= 4 || v.Slow && now-v.since >= 12 {
			v.Slow = !v.Slow
			v.since = 0
		}
	}
	v.LastAck = now
}

// Only sample sustained payload delivery. Exclude idle gaps and ambiguous retries.
func (l *bondLane) observeUpload(m *metrics, now time.Time, n int) {
	if m == nil || l.sampleStart.IsZero() {
		return
	}
	l.sampleBytes += n
	dt := now.Sub(l.sampleStart)
	if dt < 500*time.Millisecond || l.sampleBytes < 2*bondBlock {
		return
	}
	mbps := float64(l.sampleBytes) / dt.Seconds() / 125000
	l.sampleStart, l.sampleBytes = now, 0
	l.timing.uploadMbps = mbps
	m.Lock()
	defer m.Unlock()
	v := m.bondQualityLocked(l.host, now.Unix())
	if v.uploadMbps > 0 && now.Unix()-v.uploadAt < 60 {
		mbps = .7*v.uploadMbps + .3*mbps
	}
	v.uploadAt, v.uploadMbps = now.Unix(), mbps
}

func (m *metrics) bondFactor(host string, now int64) float64 {
	if m == nil {
		return 1
	}
	m.Lock()
	defer m.Unlock()
	v := m.bondStats[host]
	if v == nil {
		return 1
	}
	factor := 1.
	if now-v.LastDial < 60 && v.Samples >= 2 {
		factor -= .5 * float64(v.Samples-v.OK) / float64(v.Samples)
	}
	if now-v.LastAck < 15 && v.Slow {
		factor *= .65
	}
	return factor
}
func (r *routeState) openMeasuredLane(ctx context.Context, p *pool, roots *x509.CertPool, h bondHello) (*bondLane, error) {
	start := time.Now()
	lane, err := p.dialBond(ctx, roots, h)
	if err == nil {
		u := p.usage(time.Now().Unix())
		lane.share = 4
		if u.UploadLimit > 0 {
			lane.share = max(.05, u.UploadLimit-u.Up)
			lane.measuredUpload = true
		}
		lane.share *= max(.1, 1-u.Penalty*runningRules.Load().FailureWeight)
		if r.Policy.Mode != "off" && r.stats != nil {
			lane.share *= r.stats.bondFactor(p.Host, start.Unix())
			r.stats.Lock()
			if v := r.stats.bondStats[p.Host]; v != nil {
				lane.retryAfter = v.retryAfter
				if r.Policy.Upload == "adaptive" && start.Unix()-v.uploadAt < 60 {
					lane.timing.uploadMbps = v.uploadMbps
				}
			}
			r.stats.Unlock()
		}
		if u.Exit != nil {
			lane.share *= u.Exit.score()
		}
		lane.rate = lane.share * 125000
		if r.Policy.Mode != "off" {
			lane.credit = min(24*bondBlock, max(6*bondBlock, lane.rate*.35))
			// Leave room for the helper before the first path queues the entire burst.
			if lo, hi := r.Policy.uploadRange(); hi > lo {
				if !lane.measuredUpload {
					lane.credit = 6 * bondBlock
				}
				if lane.timing.uploadMbps > 0 {
					lane.credit = min(lane.credit, max(6*bondBlock, lane.timing.uploadMbps*125000*.35))
				}
			}
		}
		lane.reserve = 0
		lane.preferred = p.Host == r.Policy.UploadNode && p.uploadReady(u)
	}
	if ctx.Err() == nil {
		r.stats.bondAttempt(p.Host, start, err)
	}
	return lane, err
}
