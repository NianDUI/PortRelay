package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

type flowKey struct{}
type laneChange struct {
	At     int64  `json:"at"`
	Reason string `json:"reason"`
}

func (f *flow) laneChanged(reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.change = &laneChange{At: time.Now().UnixMilli(), Reason: reason}
}

type flow struct {
	change                             *laneChange
	plannedLarge                       bool
	plannedHost                        string
	packed                             bool
	saved                              atomic.Int64
	protocol, transport                string
	sent, received, drops              atomic.Int64
	bulk                               atomic.Bool
	boost                              chan struct{}
	previewAt                          time.Time
	previewDown                        int64
	paths                              map[string]*pathView
	downloadStream                     *downloadReader
	sideBytes                          atomic.Int64
	prevSide, sideRate                 int64
	sideHost                           string
	sideActive                         bool
	route                              *routeState
	node                               *pool
	class                              classifier
	mu                                 sync.Mutex
	target, rule, decision, peer       string
	connected                          int64
	attempts                           []attempt
	prevTime                           time.Time
	prevUp, prevDown, upRate, downRate int64
	id, source, listen, name           string
	started                            time.Time
	cancel                             context.CancelFunc
	label                              atomic.Value
	upload, download                   atomic.Int64
}

// 调用方持有 manager 锁。每条连接有独立的取消域，配置更新不改变其身份。
func (m *manager) track(parent context.Context, conn net.Conn, r *routeState) (context.Context, func()) {
	return m.trackSource(parent, conn.RemoteAddr().String(), "tcp", r)
}
func (m *manager) trackSource(parent context.Context, source, protocol string, r *routeState) (context.Context, func()) {
	if m.flows == nil {
		m.flows = make(map[string]*flow)
	}
	m.sequence++
	ctx, cancel := context.WithCancel(parent)
	f := &flow{route: r, target: r.Direct, rule: r.Policy.Direct, prevTime: time.Now(), id: fmt.Sprintf("%x-%d", m.started.UnixNano(), m.sequence), source: source, protocol: protocol, listen: r.Listen, name: r.Name, started: time.Now(), cancel: cancel}
	if f.target == "" {
		f.target = r.Alternate
	}
	f.label.Store("正在连接")
	if len(m.flows) == 0 {
		select {
		case m.sampleWake <- struct{}{}:
		default:
		}
	}
	m.flows[f.id] = f
	return context.WithValue(ctx, flowKey{}, f), func() {
		stopped := ctx.Err() != nil
		cancel()
		row := f.view(true, stopped)
		m.Lock()
		if len(m.history) >= 2000 {
			m.history[0] = flowView{}
			m.history = m.history[1:]
		}
		m.history = append(m.history, row)
		delete(m.flows, f.id)
		m.Unlock()
	}
}

type attempt struct {
	Address string `json:"address"`
	MS      int64  `json:"ms"`
	Error   string `json:"error,omitempty"`
}

func currentFlow(ctx context.Context) *flow { f, _ := ctx.Value(flowKey{}).(*flow); return f }
func (f *flow) setDecision(plan entryPlan) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.plannedLarge = plan.large
	f.plannedHost = ""
	if len(plan.nodes) > 0 {
		f.plannedHost = plan.nodes[0].Host
	}
	f.decision = "小流量"
	if plan.large {
		f.decision = "大流量"
	}
	if plan.spill {
		f.decision = "节点负载分流"
	}
	if plan.reason != "" {
		f.decision += " · " + plan.reason
	}
}

// Called with f.mu held, once the connection is established.
func (f *flow) confirmEntry() {
	if f.node == nil || f.route == nil {
		return
	}
	if f.plannedHost != "" && f.plannedHost != f.node.Host {
		f.decision = "首选入口未采用，改走备用入口"
	}
	if f.protocol != "udp" {
		f.route.recentEntry(false, f.plannedLarge).Store(&entryChoice{f.node, time.Now()})
	}
}
func trace(ctx context.Context, addr string, start time.Time, err error) {
	if f := currentFlow(ctx); f != nil {
		a := attempt{Address: addr, MS: time.Since(start).Milliseconds()}
		if err != nil {
			a.Error = err.Error()
		}
		f.mu.Lock()
		if len(f.attempts) >= 64 {
			f.attempts = f.attempts[1:]
		}
		f.attempts = append(f.attempts, a)
		f.mu.Unlock()
	}
}

type flowView struct {
	Change       *laneChange `json:"change,omitempty"`
	Packed       bool        `json:"compressed,omitempty"`
	Saved        int64       `json:"savedBytes,omitempty"`
	Protocol     string      `json:"protocol"`
	Transport    string      `json:"transport,omitempty"`
	Sent         int64       `json:"sent,omitempty"`
	Received     int64       `json:"received,omitempty"`
	Drops        int64       `json:"drops,omitempty"`
	Bulk         bool        `json:"bulk,omitempty"`
	MainDownload string      `json:"mainDownload,omitempty"`
	Paths        []pathView  `json:"paths,omitempty"`
	SideHost     string      `json:"sideHost,omitempty"`
	SideRate     int64       `json:"sideRate,omitempty"`
	SideBytes    int64       `json:"sideBytes,omitempty"`
	SideActive   bool        `json:"sideActive,omitempty"`
	Class        string      `json:"class,omitempty"`
	Threshold    float64     `json:"thresholdKBps,omitempty"`
	Target       string      `json:"target"`
	Peer         string      `json:"peer"`
	Rule         string      `json:"rule"`
	Decision     string      `json:"decision"`
	Status       string      `json:"status"`
	Start        int64       `json:"start"`
	End          int64       `json:"end"`
	Connected    int64       `json:"connected"`
	Attempts     []attempt   `json:"attempts,omitempty"`
	UpRate       int64       `json:"upRate"`
	DownRate     int64       `json:"downRate"`
	ID           string      `json:"id"`
	Source       string      `json:"source"`
	Listen       string      `json:"listen"`
	Name         string      `json:"name"`
	Line         string      `json:"line"`
	Seconds      int64       `json:"seconds"`
	Upload       int64       `json:"upload"`
	Download     int64       `json:"download"`
}

func (f *flow) view(done, stopped bool) flowView {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	up, down, side := f.upload.Load(), f.download.Load(), f.sideBytes.Load()
	if dt := now.Sub(f.prevTime).Seconds(); dt >= 0.5 {
		f.upRate = int64(float64(up-f.prevUp) / dt)
		f.downRate = int64(float64(down-f.prevDown) / dt)
		// Side frames are counted just before delivery to the local socket.
		// A sample may straddle the write, so never charge more than delivered.
		delivered := min(side-f.prevSide, down-f.prevDown)
		f.sideRate = int64(float64(delivered) / dt)
		f.prevSide += delivered
		f.prevUp, f.prevDown, f.prevTime = up, down, now
	}
	v := flowView{Change: f.change, Packed: f.packed, Saved: f.saved.Load(), Protocol: f.protocol, Transport: f.transport, Sent: f.sent.Load(), Received: f.received.Load(), Drops: f.drops.Load(), Paths: f.pathViews(now), SideHost: f.sideHost, SideBytes: side, SideActive: f.sideActive && !done, Class: f.class.level, Threshold: f.class.threshold, ID: f.id, Name: f.name, Listen: f.listen, Source: f.source, Target: f.target, Peer: f.peer, Line: f.label.Load().(string), Rule: f.rule, Decision: f.decision, Start: f.started.UnixMilli(), Connected: f.connected, Seconds: int64(now.Sub(f.started).Seconds()), Upload: up, Download: down, UpRate: f.upRate, DownRate: f.downRate, Status: "active", Attempts: append([]attempt(nil), f.attempts...)}
	if !done {
		v.SideRate = f.sideRate
		v.Bulk = f.bulk.Load()
		v.MainDownload = f.mainDownload(v.Paths)
	}
	if done {
		v.End = now.UnixMilli()
		v.Status = "closed"
		v.UpRate, v.DownRate = 0, 0
		if f.connected == 0 {
			v.Line = "未建立"
			if !stopped {
				v.Status = "failed"
			}
		}
	}
	return v
}
func (m *manager) listFlows(w http.ResponseWriter, history bool) {
	m.Lock()
	rows := make([]flowView, 0, len(m.flows))
	if history {
		rows = append(rows, m.history...)
	}
	for _, f := range m.flows {
		rows = append(rows, f.view(false, false))
	}
	m.Unlock()
	sort.Slice(rows, func(i, j int) bool {
		return rows[i].Start < rows[j].Start || rows[i].Start == rows[j].Start && rows[i].ID < rows[j].ID
	})
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rows)
}
func (m *manager) closeFlow(w http.ResponseWriter, id string) {
	m.Lock()
	f := m.flows[id]
	m.Unlock()
	if f == nil {
		http.Error(w, "连接已结束", 404)
		return
	}
	f.cancel()
	w.WriteHeader(http.StatusNoContent)
}
