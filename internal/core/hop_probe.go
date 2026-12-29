//go:build (linux && !android) || hoptest

package core

import (
	"context"
	"io"
	"log"
	"time"
)

type hopResult struct {
	rate, loss float64
	delay      time.Duration
}

func (r hopResult) score() float64 {
	return r.rate / (1 + 4*r.loss + r.delay.Seconds())
}

func (h *hopLink) sample(ctx context.Context, mode int) (hopResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	start := time.Now()
	c, err := h.dial(ctx, mode)
	if err != nil {
		return hopResult{}, err
	}
	defer c.Close()
	end, _ := ctx.Deadline()
	c.SetDeadline(end)
	delay := time.Since(start)
	buf := make([]byte, hopProbeBytes+1)
	start = time.Now()
	if _, err = c.Write(buf); err != nil {
		return hopResult{}, err
	}
	if _, err = io.ReadFull(c, buf[:1]); err != nil {
		return hopResult{}, err
	}
	if buf[0] != 1 {
		return hopResult{}, io.ErrUnexpectedEOF
	}
	r := hopResult{rate: hopProbeBytes / time.Since(start).Seconds(), delay: delay}
	if s, ok := c.(*hopStream); ok {
		v := s.q.ConnectionStats()
		lost := v.PacketsLost
		if s.bbrStats != nil {
			lost += s.bbrStats.lost.Load()
		}
		r.loss = min(1, float64(lost)/float64(max(1, v.PacketsSent)))
		r.delay = v.SmoothedRTT
	} else {
		r.loss, r.delay = tcpSample(c, delay)
	}
	return r, nil
}

func (h *hopLink) refresh() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.testing || time.Now().Before(h.next) || h.ctx.Err() != nil {
		return
	}
	revision := h.revision
	h.testing = true
	go func() {
		var results [3]hopResult
		for mode, name := range hopNames {
			if h.ctx.Err() != nil {
				return
			}
			r, err := h.sample(h.ctx, mode)
			if err != nil {
				log.Printf("节点探测 %s 失败: %v", name, err)
				continue
			}
			results[mode] = r
			log.Printf("节点探测 %s %.1f KB/s RTT=%v 重传或丢失=%.2f%%", name, r.rate/1000, r.delay, 100*r.loss)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		h.testing = false
		if revision != h.revision {
			return
		}
		now := time.Now()
		h.results = results
		h.next = now.Add(10 * time.Minute)
		h.selectLocked(now)
		if results[h.mode].rate == 0 {
			h.backoff = now.Add(30 * time.Second)
			h.retryLocked(time.Minute)
		} else {
			h.backoff = time.Time{}
			if h.failures > 0 && h.mode == hopTCP && h.failures < 4 {
				h.retryLocked(2 * time.Minute)
			}
		}
		log.Printf("新聚合连接选择 %s", hopNames[h.mode])
	}()
}

func (h *hopLink) retryLocked(delay time.Duration) {
	h.next = time.Now().Add(delay)
	time.AfterFunc(delay, h.refresh)
}

func (h *hopLink) failed(mode int, revision uint64, err error, handshake bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.mode != mode || revision != h.revision || h.ctx.Err() != nil {
		return
	}
	now := time.Now()
	// Each primary can report at most one closure. A single stream reset
	// does not establish that the transport has failed for other sessions.
	if !handshake && (mode == hopTCP || now.Sub(h.strike) > time.Minute) {
		log.Printf("节点 %s 单连接异常，保留协议: %v", hopNames[mode], err)
		if mode != hopTCP {
			h.strike = now
			if h.next.After(now.Add(time.Minute)) {
				h.retryLocked(time.Minute)
			}
		}
		return
	}
	// Repeated TCP failures must not invalidate a concurrent QUIC probe
	// or move an earlier recovery deadline further into the future.
	if mode == hopTCP {
		h.backoff = now.Add(30 * time.Second)
		if !h.testing {
			delay := 30 * time.Second
			if h.next.After(now) {
				delay = min(delay, h.next.Sub(now))
			}
			h.retryLocked(delay)
		}
		log.Printf("节点 tcp 不可用，回退原 TCP: %v", err)
		return
	}
	h.failedAt[mode] = now
	h.revision++
	h.strike = time.Time{}
	h.mode = hopTCP
	h.failures = min(h.failures+1, 4)
	delay := 30 * time.Second << (h.failures - 1)
	h.retryLocked(delay)
	log.Printf("节点 %s 不可用，回退原 TCP: %v，%v 后复探", hopNames[mode], err, delay)
}

func (h *hopLink) observe(mode int, rate float64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if now.Sub(h.updated[mode]) < 5*time.Minute {
		rate = .7*h.rates[mode] + .3*rate
	}
	if now.Sub(h.updated[mode]) >= 10*time.Second {
		log.Printf("节点 %s 业务确认速率 %.1f KB/s", hopNames[mode], rate/1000)
	}
	h.rates[mode], h.updated[mode] = rate, now
	if h.mode != mode || now.Before(h.backoff) {
		return
	}
	if mode != hopTCP {
		h.failures = 0
		h.failedAt[mode] = time.Time{}
	}
	if !h.testing && h.failures == 0 && h.results[mode].rate > 0 && now.Before(h.next) {
		h.selectLocked(now)
	}
}

func (h *hopLink) selectLocked(now time.Time) {
	results := h.results
	for i, r := range results {
		if now.Sub(h.updated[i]) < 5*time.Minute {
			// A stale high business rate cannot resurrect a failed probe.
			results[i].rate = .35*r.rate + .65*min(h.rates[i], 1.5*r.rate)
		}
		// A short successful probe alone is weak evidence after a hard failure.
		// Fade the penalty and clear it early on confirmed payload delivery.
		if age := now.Sub(h.failedAt[i]); age >= 0 && age < 5*time.Minute {
			results[i].rate *= .5 + .5*float64(age)/float64(5*time.Minute)
		}
	}
	best := chooseHop(h.mode, results)
	if h.mode != best {
		log.Printf("节点选路 %s → %s，参考业务确认速率 %.1f KB/s", hopNames[h.mode], hopNames[best], h.rates[h.mode]/1000)
		h.mode = best
		h.revision++
		h.strike = time.Time{}
	}
}

func chooseHop(current int, r [3]hopResult) int {
	best := current
	for i, v := range r {
		if v.score() > r[best].score() {
			best = i
		}
	}
	if r[best].score() == 0 {
		return hopTCP
	}
	if r[best].score() < 1.15*r[current].score() {
		return current
	}
	return best
}
