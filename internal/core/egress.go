package core

import (
	"log"
	"sync"
	"time"
)

// A relay transmits the upload towards the exit and the download towards
// the client. Track delivered payload, not writes accepted by a socket.
const egressTick = 250 * time.Millisecond

type egressWindow struct {
	bins   [13]bucket
	sample int64
	peak   float64
	peakAt time.Time
	lastUp time.Time
}
type pressure struct {
	Total    float64 `json:"totalMbps,omitempty"`
	Forecast float64 `json:"forecastMbps,omitempty"`
	Reserve  float64 `json:"reservedMbps,omitempty"`
	up, down float64
}

func (w *egressWindow) add(now time.Time, n int, up bool) {
	if n <= 0 {
		return
	}
	tick := now.UnixNano() / int64(egressTick)
	if tick > w.sample {
		w.sample = tick
		var sum int64
		active := 0
		for _, v := range w.bins {
			if v.sec >= tick-12 && v.sec < tick && v.bytes > 0 {
				sum += v.bytes
				active++
			}
		}
		if active >= 9 && sum >= 3*(64<<10) {
			rate := float64(sum) / 375000
			if rate > w.peak || now.Sub(w.peakAt) > 10*time.Minute {
				w.peak = rate
				w.peakAt = now
			}
		}
	}
	b := &w.bins[tick%13]
	if b.sec != tick {
		*b = bucket{sec: tick}
	}
	b.bytes += int64(n)
	if up {
		b.up += int64(n)
		w.lastUp = now
	}
}

func (w *egressWindow) view(now time.Time, hint float64) pressure {
	v := pressure{Total: hint}
	if now.Sub(w.peakAt) < 10*time.Minute {
		v.Total = max(v.Total, w.peak)
	}
	tick := now.UnixNano() / int64(egressTick)
	var previous float64
	for _, b := range w.bins {
		age := tick - b.sec
		if age >= 0 && age < 4 {
			v.up += float64(b.up) / 125000
			v.down += float64(b.bytes-b.up) / 125000
		} else if age >= 4 && age < 8 {
			previous += float64(b.bytes) / 125000
		}
	}
	sum := v.up + v.down
	// Project half of a rising one-second slope. Bound startup overshoot.
	v.Forecast = sum + min(.25*sum, .5*max(0, sum-previous))
	if v.Total > 0 && v.up >= .13 && now.Sub(w.lastUp) < time.Second {
		v.Reserve = min(.55*v.Total, max(.2*v.Total, 1.2*v.up))
	}
	return v
}

func (v pressure) factor(upload bool) float64 {
	opposite := v.up
	if upload {
		opposite = v.down
	}
	if opposite < .13 {
		return 1
	}
	if v.Total <= 0 {
		return .75
	}
	load := v.Forecast / v.Total
	if !upload && v.Reserve > 0 {
		load += max(0, v.Reserve-v.up) / v.Total
	}
	return max(.15, 1-min(1, opposite/v.Total)*.6-max(0, load-.6)*.9)
}

// One exit shares each authenticated client's relay history across streams
// and mappings. Hold only active entries plus a bounded idle history.
type exitEgress struct {
	sync.Mutex
	window           egressWindow
	epoch            int64
	active, previous int
	scheduled        int
	refs             int
	idle, reported   time.Time
}
type nodeKey struct{ owner, host string }

var egressNodes = struct {
	sync.Mutex
	nodes map[nodeKey]*exitEgress
}{nodes: make(map[nodeKey]*exitEgress)}

func bindEgress(l *bondLane, owner string, h bondHello) func() {
	k := nodeKey{owner, l.host}
	egressNodes.Lock()
	defer egressNodes.Unlock()
	n := egressNodes.nodes[k]
	if n == nil {
		if len(egressNodes.nodes) >= 1024 {
			for key, old := range egressNodes.nodes {
				if old.refs == 0 && time.Since(old.idle) > time.Minute {
					delete(egressNodes.nodes, key)
				}
			}
			if len(egressNodes.nodes) >= 1024 {
				return func() {}
			}
		}
		n = &exitEgress{}
		egressNodes.nodes[k] = n
	}
	n.refs++
	l.node = n
	l.hint = min(100000, max(0, h.Egress))
	return func() {
		egressNodes.Lock()
		n.refs--
		if n.refs == 0 {
			n.idle = time.Now()
		}
		egressNodes.Unlock()
	}
}

func (n *exitEgress) record(now time.Time, size int, up bool) {
	n.Lock()
	n.window.add(now, size, up)
	n.Unlock()
}
func (n *exitEgress) snapshot(now time.Time, hint float64) pressure {
	n.Lock()
	defer n.Unlock()
	return n.window.view(now, hint)
}

// Split the remaining download budget among recently active senders.
// The session timer gates data only. ACKs and the control loop keep running.
func (l *bondLane) pace(now time.Time, size int) {
	n := l.node
	n.Lock()
	epoch := now.UnixMilli() / 500
	if epoch > n.epoch {
		n.previous = 0
		if epoch == n.epoch+1 {
			n.previous = n.active
		}
		n.active, n.scheduled, n.epoch = 0, 0, epoch
	}
	if l.epoch != n.epoch {
		l.epoch = n.epoch
		n.active++
	}
	n.scheduled += size
	v := n.window.view(now, l.hint)
	// Account for the burst queued before the first download ACK returns.
	demand := max(v.Forecast, v.up+float64(n.scheduled)/62500)
	if v.Reserve == 0 || demand < .70*v.Total || l.sent <= 2 {
		n.Unlock()
		return
	}
	rate := max(64*1024, (v.Total-v.Reserve)*125000)
	delay := time.Duration(float64(size) * float64(max(n.active, n.previous)) * float64(time.Second) / rate)
	l.ready = now.Add(min(delay, 250*time.Millisecond))
	report := now.Sub(n.reported) >= 30*time.Second
	if report {
		n.reported = now
	}
	n.Unlock()
	if report {
		log.Printf("节点 %q 上传预留 %.2f Mbps，估计总出站 %.2f Mbps", l.host, v.Reserve, v.Total)
	}
}
func (l *bondLane) direction(now time.Time, upload bool) float64 {
	if upload && l.meter != nil {
		l.meter.Lock()
		v := l.meter.outbound.view(now, l.hint)
		l.meter.Unlock()
		return v.factor(true)
	}
	if !upload && l.node != nil && !l.preferred {
		return l.node.snapshot(now, l.hint).factor(false)
	}
	return 1
}
