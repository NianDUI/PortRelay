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
		r.loss = float64(v.PacketsLost) / float64(max(1, v.PacketsSent))
		r.delay = v.SmoothedRTT
	} else {
		r.loss, r.delay = tcpSample(c, delay)
	}
	return r, nil
}

func (h *hopLink) refresh() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.testing || time.Since(h.last) < 10*time.Minute || h.ctx.Err() != nil {
		return
	}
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
		h.last = time.Now()
		h.testing = false
		h.mode = chooseHop(h.mode, results)
		if results[h.mode].rate == 0 {
			h.backoff = h.last.Add(time.Minute)
		} else {
			h.backoff = time.Time{}
		}
		log.Printf("新聚合连接选择 %s", hopNames[h.mode])
	}()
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
