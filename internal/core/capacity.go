package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type measurement struct {
	UploadMbps float64 `json:"uploadMbps,omitempty"`
	UploadAt   int64   `json:"uploadAt,omitempty"`
	Method     string  `json:"method,omitempty"`
	Estimate   float64 `json:"estimate,omitempty"`
	FirstMS    int64   `json:"firstMS,omitempty"`
	Mbps       float64 `json:"mbps"`
	At         int64   `json:"at"`
}

const speedDay = 24 * 60 * 60

// Keep the raw result for display. Decay only its scheduling contribution.
func (s measurement) weight(now int64) float64 {
	if s.At <= 0 || now < s.At || s.Mbps <= 0 {
		return 0
	}
	days := float64(now-s.At) / speedDay
	if days < 7 {
		return 1
	}
	if days >= 30 {
		return 0
	}
	return 1 - .5*(days-7)/23
}

type capacity struct {
	outbound                     egressWindow
	exits                        map[string]exitSpeed
	retest                       bool
	fastAt, lowSince, lastWindow int64
	probe                        diagnostic
	transports                   map[string]transportSample
	sync.Mutex
	totalUp, totalDown         int64
	window                     [6]bucket
	sample                     measurement
	peak, latency, failRate    float64
	peakAt, lastTry, qualityAt int64
	lastReceive                int64
	checkFailures              int
	slow                       bool
	latencyValid               bool
}
type utilization struct {
	Egress       pressure                   `json:"egress"`
	Exit         *exitSpeed                 `json:"exit,omitempty"`
	UploadLimit  float64                    `json:"uploadLimit,omitempty"`
	SampleWeight float64                    `json:"sampleWeight"`
	Transports   map[string]transportSample `json:"transports,omitempty"`
	Peak         float64                    `json:"peak,omitempty"`
	PeakAt       int64                      `json:"peakAt,omitempty"`
	latencyMS    float64
	degraded     bool
	measurement
	TotalUp   int64   `json:"totalUp"`
	TotalDown int64   `json:"totalDown"`
	Up        float64 `json:"up"`
	Down      float64 `json:"down"`
	Limit     float64 `json:"limit"`
	Forced    bool    `json:"forced"`
	Penalty   float64 `json:"penalty,omitempty"`
	Threshold float64 `json:"thresholdKBps"`
	Busy      bool    `json:"busy"`
}

func (b *capacity) add(sec int64, n int, up bool) {
	if b == nil {
		return
	}
	b.Lock()
	defer b.Unlock()
	now := time.Now()
	if now.Unix() != sec {
		now = time.Unix(sec, 0)
	}
	if sec >= 0 {
		b.outbound.add(now, n, up)
	}
	v := &b.window[sec%6]
	if v.sec != sec {
		*v = bucket{sec: sec}
	}
	v.bytes += int64(n)
	if up {
		v.up += int64(n)
		b.totalUp += int64(n)
	} else {
		b.totalDown += int64(n)
		if n > 0 {
			b.lastReceive = max(b.lastReceive, sec)
		}
	}
}

// 取前两个完整自然秒的双向平均值。上下行任一方向接近上限即触发。
func (p *pool) usage(now int64) utilization {
	u := utilization{Limit: float64(p.Mbps), latencyMS: math.Inf(1)}
	b := p.meter
	if b == nil {
		return u
	}
	b.Lock()
	defer b.Unlock()
	u.Transports = maps.Clone(b.transports)
	u.measurement = b.sample
	if p.Mbps > 0 {
		u.UploadLimit = float64(p.Mbps)
	} else if b.sample.UploadMbps > 0 {
		upload := measurement{At: b.sample.UploadAt, Mbps: b.sample.UploadMbps}
		u.UploadLimit = upload.Mbps * upload.weight(now)
	}
	u.SampleWeight = b.sample.weight(now)
	if b.peakAt > 0 && now-b.peakAt < 21600 {
		u.Peak, u.PeakAt = b.peak, b.peakAt
	}
	if b.latencyValid && now-b.qualityAt < 600 {
		u.latencyMS = b.latency
	}
	u.TotalUp, u.TotalDown = b.totalUp, b.totalDown
	t := defaults.overlay(p.tuning)
	if u.Limit == 0 {
		if u.SampleWeight > 0 {
			u.Limit = b.sample.Mbps
			if t.Mode == "learn" && b.sample.Estimate > 0 {
				u.Limit = b.sample.Estimate
			}
			u.Limit *= u.SampleWeight
		}
		if t.Mode == "learn" {
			if now-b.peakAt < 21600 {
				u.Limit = max(u.Limit, b.peak)
			}
			if now-b.qualityAt < 600 {
				u.Penalty = b.failRate
				if b.slow {
					u.Penalty = min(0.9, u.Penalty+0.2)
				}
			}
		}
	}
	// A fresh business reply outweighs failed background lease probes.
	// Deprioritize only; keep the node as a fallback.
	u.degraded = t.Mode == "learn" && b.checkFailures >= 2 && now >= b.qualityAt &&
		now-b.qualityAt < 600 && now-b.lastReceive >= 90
	if t.Mode != "off" {
		if now-b.qualityAt < 600 && (p.Mbps == 0 || b.failRate > .4) {
			u.Penalty = max(u.Penalty, b.failRate)
		}
		if b.probe.Sent > 0 && now-b.probe.At < 600 {
			loss := 1 - float64(b.probe.Received)/float64(b.probe.Sent)
			u.Penalty = max(u.Penalty, loss*.5)
		}
	}
	if p.exitKey != "" && t.Mode != "off" {
		v := b.exits[p.exitKey]
		if w := v.weight(now); w > 0 {
			u.Exit = &v
			if p.Mbps == 0 {
				u.Limit = v.Down * w
				u.UploadLimit = v.Up * w
			}
			u.latencyMS = v.RTT
		}
		if v.FailedAt > 0 && now-v.FailedAt < 600 {
			u.Penalty = max(u.Penalty, v.Failure)
		}
	}
	u.Threshold = float64(t.Fallback)
	if u.Limit > 0 {
		u.Threshold = u.Limit * 125 * float64(t.LargePct) / 100
	}
	u.Threshold *= runningRules.Load().TrafficScale
	for _, v := range b.window {
		if v.sec == now-1 || v.sec == now-2 {
			u.Up += float64(v.up) * 4e-6
			u.Down += float64(v.bytes-v.up) * 4e-6
		}
	}
	load := runningRules.Load().load(u.Up, u.Down)
	if t.Mode == "learn" {
		at := time.Now()
		if at.Unix() != now {
			at = time.Unix(now, 0)
		}
		u.Egress = b.outbound.view(at, max(float64(p.Mbps), u.SampleWeight*b.sample.Mbps))
		if p.exitKey != "" && u.Egress.Total > 0 && u.Limit > 0 {
			load = max(load, u.Limit*u.Egress.Forecast/u.Egress.Total)
		}
	}
	if t.Mode == "off" || u.Limit <= 0 || load*100 < u.Limit*float64(t.Resume) {
		p.busy = false
	} else if load*100 >= u.Limit*float64(t.Spill) {
		p.busy = true
	}
	u.Forced = t.Mode != "off" && u.Limit > 0 && load*100 >= u.Limit*float64(t.Force)
	u.Busy = p.busy
	return u
}

// Normalize upload pressure against the uplink before applying the
// configured combined-load rule. The generic Forced flag uses downlink Mbps.
func (p *pool) uploadReady(u utilization) bool {
	if u.degraded || u.Penalty >= .25 {
		return false
	}
	if u.UploadLimit <= 0 {
		return !u.Forced
	}
	t := defaults.overlay(p.tuning)
	if u.Up*100 >= u.UploadLimit*float64(t.Spill) {
		return false
	}
	return !u.Forced || u.Limit > 0 && runningRules.Load().load(u.Up/u.UploadLimit, u.Down/u.Limit)*100 < float64(t.Force)
}

// Only count bytes acknowledged by the relay. A successful Write can merely
// mean the data fit in the local kernel buffer.
func uploadSample(ctx context.Context, conn net.Conn) float64 {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(6 * time.Second))
	elapsed := startMeasurement()
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, uploadBlock)
		for range uploadBlocks {
			if _, err := conn.Write(buf); err != nil {
				return
			}
		}
	}()
	var rate float64
	var ack [1]byte
	for i := 1; i <= uploadBlocks; i++ {
		if _, err := io.ReadFull(conn, ack[:]); err != nil || int(ack[0]) != i {
			break
		}
		if i >= 2 {
			rate = measuredMbps(int64(i*uploadBlock), elapsed())
		}
	}
	conn.Close()
	<-done
	return rate
}

func (p *pool) measure(ctx context.Context) (measurement, error) {
	c := p.client
	if p.Control != 0 {
		temp := lease{ctx: ctx, node: p.relay}
		defer temp.release()
		var err error
		c, err = temp.acquire(c)
		if err != nil {
			return measurement{}, err
		}
	}
	conn, err := c.connect(ctx, int(c.current.Load()), speedRoute)
	if err != nil {
		return measurement{}, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	elapsed := startMeasurement()
	conn.SetReadDeadline(time.Now().Add(6 * time.Second))
	n, err := io.CopyN(io.Discard, conn, speedLimit)
	rate := measuredMbps(n, elapsed())
	if ctx.Err() != nil {
		return measurement{}, ctx.Err()
	}
	if err != nil && n < 65536 {
		return measurement{}, fmt.Errorf("测速未完成 (%d 字节): %w", n, err)
	}
	if rate == 0 {
		return measurement{}, fmt.Errorf("测速时间或数据量不足")
	}
	sample := measurement{Mbps: rate}
	conn.Close()
	// Old relays reject the optional upload route. Keep their download result.
	if up, e := c.connect(ctx, int(c.current.Load()), uploadRoute); e == nil {
		sample.UploadMbps = uploadSample(ctx, up)
		if sample.UploadMbps > 0 {
			sample.UploadAt = time.Now().Unix()
		}
	}
	return sample, ctx.Err()
}
func (m *manager) loadMeters() {
	if m.meters != nil {
		return
	}
	m.meters = map[string]*capacity{}
	if len(m.qualityLog) > 0 {
		m.restoreQuality()
		return
	}
	data, _ := os.ReadFile(filepath.Join(filepath.Dir(m.path), "bandwidth.json"))
	samples := map[string]measurement{}
	if json.Unmarshal(data, &samples) == nil {
		for host, v := range samples {
			m.meters[host] = &capacity{sample: v}
		}
	}
}
func (m *manager) saveMeters() {
	samples := map[string]measurement{}
	for host, b := range m.meters {
		b.Lock()
		if b.sample.At > 0 {
			samples[host] = b.sample
		}
		b.Unlock()
	}
	if err := save(filepath.Join(filepath.Dir(m.path), "bandwidth.json"), samples); err != nil {
		m.speedError["cache"] = err.Error()
	}
}
func (m *manager) speedTest(w http.ResponseWriter, host, mode string) {
	m.Lock()
	defer m.Unlock()
	if m.probing || len(m.testing) > 0 {
		http.Error(w, "正在测速或检测路径，请稍后再试", 409)
		return
	}
	var nodes []*pool
	for _, p := range m.pools {
		if host == p.Host || host == "" && p.Type != "tcp" {
			nodes = append(nodes, p)
		}
	}
	if len(nodes) == 0 {
		http.Error(w, "没有已启用且证书就绪的节点", 400)
		return
	}
	m.startMeasurements(nodes, mode)
	w.WriteHeader(http.StatusAccepted)
}
func (m *manager) startMeasurements(nodes []*pool, mode string) {
	ctx := m.checkContext
	exits := map[string]string{}
	for _, e := range m.entries {
		if e.listener != nil && e.state != nil && e.state.Policy.Download == "bond" && e.state.Policy.Direct != "only" {
			cert := e.state.Policy.ExitCert
			exits[exitID(cert)] = cert
		}
	}
	for _, p := range nodes {
		p.meter.Lock()
		p.meter.lastTry = time.Now().Unix()
		p.meter.Unlock()
		m.testing[p.Host] = true
		delete(m.speedError, p.Host)
	}
	go func() {
		for _, p := range nodes {
			if ctx.Err() != nil {
				return
			}
			var sample measurement
			var err error
			if p.Type == "tcp" {
				sample, err = m.measureExternal(ctx, p, mode)
			} else {
				sample, err = p.measure(ctx)
				if err == nil && p.Control != 0 {
					for key, cert := range exits {
						if ctx.Err() != nil {
							return
						}
						v := p.probeExit(ctx, cert)
						if ctx.Err() != nil {
							return
						}
						p.meter.Lock()
						p.meter.learnExit(key, v, time.Now().Unix())
						p.meter.Unlock()
					}
				}
			}
			m.Lock()
			if ctx.Err() != nil {
				m.Unlock()
				return
			}
			delete(m.testing, p.Host)
			if err != nil {
				m.speedError[p.Host] = err.Error()
			} else {
				p.meter.Lock()
				p.meter.updateMeasurement(sample.Mbps, time.Now().Unix())
				p.meter.sample.Method, p.meter.sample.FirstMS = sample.Method, sample.FirstMS
				if sample.UploadMbps > 0 {
					p.meter.sample.UploadMbps, p.meter.sample.UploadAt = sample.UploadMbps, sample.UploadAt
				}
				p.meter.Unlock()
				m.noteQuality(p, nil)
				m.saveMeters()
			}
			m.Unlock()
		}
	}()
}
func (b *capacity) updateMeasurement(rate float64, now int64) {
	estimate := rate
	if weight := b.sample.weight(now); weight > 0 {
		previous := b.sample.Estimate
		if previous <= 0 {
			previous = b.sample.Mbps
		}
		// A day-old measurement should not dominate a fresh test.
		history := .6
		if now-b.sample.At >= speedDay {
			history = .25 * weight
		}
		estimate = history*previous + (1-history)*rate
	}
	if b.retest && rate < b.sample.Mbps/2 {
		// A confirmed drop invalidates the pre-drop peak.
		b.peak, b.peakAt = 0, 0
		b.outbound = egressWindow{}
		estimate = rate
	}
	b.retest = false
	b.fastAt, b.lowSince, b.lastWindow = 0, 0, 0
	b.sample = measurement{Mbps: rate, Estimate: estimate, At: now, UploadMbps: b.sample.UploadMbps, UploadAt: b.sample.UploadAt}
}
