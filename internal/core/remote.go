package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Snapshots and outstanding requests are volatile, primary-only and separate
// from replicated configuration. The transport authenticates both endpoints.
type remoteFlow struct {
	Name, Protocol, Line, Status string
	Upload, Download, Seconds    int64
}
type remoteNode struct {
	Host           string
	MS             int64
	State          string
	Mbps           float64
	SpeedAt        int64
	Sent, Received int
	Tested         int64
}
type remotePower struct {
	Level     int
	Charging  bool
	Transport string
	At        int64
}
type remoteSnapshot struct {
	At, Uptime, Upload, Download, UpRate, DownRate int64
	Forwarding, Checking, Testing                  bool
	Count                                          int
	Level                                          string
	Connections, Log                               []remoteFlow
	Nodes                                          []remoteNode
	Power                                          *remotePower
	Result                                         string
}
type remoteRequest struct {
	Nonce, Kind string
	Until       int64
}
type remoteSlot struct {
	snapshot              *remoteSnapshot
	wake                  chan struct{}
	liveUntil, lastAction int64
	request               *remoteRequest
}
type remoteControl struct {
	lastAction int64
	seen       map[string]int64
	level      string
	pending    *remoteRequest
	result     string
}

func (r *remoteControl) expire(now int64) {
	if r.pending != nil && r.pending.Until <= now {
		r.pending = nil
		r.result = "请求已过期"
	}
	for id, until := range r.seen {
		if until <= now {
			delete(r.seen, id)
		}
	}
}

// Called with hub lock. Revocation and expiry discard both data and requests.
const remoteTTL = 100

func (h *syncHub) expireRemote(now int64) {
	for id, s := range h.remote {
		if !h.trusted(id) || now-s.snapshot.At >= remoteTTL {
			delete(h.remote, id)
			continue
		}
		if s.request != nil && s.request.Until <= now {
			s.request = nil
		}
	}
}
func (h *syncHub) receiveStatus(id string, x *remoteSnapshot, now int64) *remoteSlot {
	if !h.primary() || !h.trusted(id) {
		return nil
	}
	h.expireRemote(now)
	if x == nil || x.Level != "status" && x.Level != "diagnostics" {
		delete(h.remote, id)
		return nil
	}
	b, e := json.Marshal(x)
	if e != nil || len(b) > 64<<10 || len(x.Connections) > 40 || len(x.Log) > 20 || len(x.Nodes) > 64 {
		return nil
	}
	if h.remote == nil {
		h.remote = map[string]*remoteSlot{}
	}
	s := h.remote[id]
	if s == nil {
		s = &remoteSlot{}
		h.remote[id] = s
	}
	if s.wake != nil {
		close(s.wake)
	}
	s.wake = make(chan struct{})
	x.At = now
	s.snapshot = x
	if x.Level != "diagnostics" {
		s.request = nil
	}
	return s
}
func remoteKind(kind string) bool {
	switch kind {
	case "diagnose", "speed", "restart", "update":
		return true
	}
	return false
}
func (h *syncHub) remoteOwner(q syncReq, now int64) (syncResp, error) {
	h.expireRemote(now)
	s := h.remote[q.ID]
	if s == nil {
		if last := h.seen[q.ID]; last > 0 && now-last >= remoteTTL {
			return syncResp{}, fmt.Errorf("运行摘要已过期，设备已 %d 秒未联系主节点。请检查网络和后台运行状态", now-last)
		}
		return syncResp{}, errors.New("暂无有效运行摘要。已开启共享的设备将在下次同步时上报")
	}
	if q.Op == "remoteAsk" {
		if !remoteKind(q.Kind) || s.snapshot.Level != "diagnostics" {
			return syncResp{}, errors.New("设备未授权该操作")
		}
		if s.request != nil || now-s.lastAction < 30 {
			return syncResp{}, errors.New("已有请求或距上次操作不足 30 秒")
		}
		var id [16]byte
		if _, e := rand.Read(id[:]); e != nil {
			return syncResp{}, e
		}
		s.request = &remoteRequest{hex.EncodeToString(id[:]), q.Kind, now + 90}
		s.lastAction = now
	}
	if s.liveUntil <= now || q.Op == "remoteAsk" {
		if s.wake != nil {
			close(s.wake)
			s.wake = nil
		}
	}
	s.liveUntil = now + 15
	return syncResp{Snapshot: s.snapshot}, nil
}

func summarizeRemote(f flowView) remoteFlow {
	return remoteFlow{Name: f.Name, Protocol: f.Protocol, Line: f.Line, Status: f.Status, Upload: f.Upload, Download: f.Download, Seconds: f.Seconds}
}
func (m *manager) remoteSnapshot(level, result string) *remoteSnapshot {
	x := &remoteSnapshot{Level: level, Result: result}
	m.Lock()
	defer m.Unlock()
	x.Uptime = int64(time.Since(m.started).Seconds())
	x.Forwarding = !m.paused
	x.Checking = m.diagnosing
	x.Testing = len(m.testing) > 0
	x.Count = len(m.flows)
	now := time.Now().Unix()
	for _, entry := range m.entries {
		b := entry.state.stats
		b.Lock()
		x.Upload += b.upload
		x.Download += b.download
		for _, sample := range b.window {
			if sample.sec == now-1 || sample.sec == now-2 {
				x.UpRate += sample.up / 2
				x.DownRate += (sample.bytes - sample.up) / 2
			}
		}
		b.Unlock()
	}
	active := make([]*flow, 0, len(m.flows))
	for _, f := range m.flows {
		active = append(active, f)
	}
	slices.SortFunc(active, func(a, b *flow) int { return b.started.Compare(a.started) })
	for _, f := range active {
		r := summarizeRemote(f.view(false, false))
		x.Connections = append(x.Connections, r)
		if len(x.Connections) == 40 {
			break
		}
	}
	for i := len(m.history) - 1; i >= 0 && len(x.Log) < 20; i-- {
		x.Log = append(x.Log, summarizeRemote(m.history[i]))
	}
	for _, p := range m.pools {
		ob := m.checks[p.Host]
		v := remoteNode{Host: p.Host, MS: ob.MS, State: "未测"}
		if ob.Error != "" {
			v.State = "失败"
		} else if ob.At != "" {
			v.State = "可达"
		}
		if p.meter != nil {
			p.meter.Lock()
			d := p.meter.probe
			v.Sent, v.Received, v.Tested = d.Sent, d.Received, d.At
			v.Mbps, v.SpeedAt = p.meter.sample.Mbps, p.meter.sample.At
			p.meter.Unlock()
		}
		if m.speedError[p.Host] != "" {
			v.State = "测速失败"
		}
		x.Nodes = append(x.Nodes, v)
		if len(x.Nodes) == 64 {
			break
		}
	}
	if path := os.Getenv("PORTRELAY_POWER"); path != "" {
		var power remotePower
		if raw, e := os.ReadFile(path); e == nil && json.Unmarshal(raw, &power) == nil && power.Level >= 0 && power.Level <= 100 && power.At <= now && now-power.At < 3600 {
			x.Power = &power
		}
	}
	return x
}

func (a *syncAgent) setRemote(level string) error {
	if !slices.Contains([]string{"", "status", "diagnostics"}, level) {
		return errors.New("无效的共享权限")
	}
	if level != "" && (a.local.Pending || len(a.local.Nodes) == 0 || a.status().Owner) {
		return errors.New("仅已批准的成员设备可开启共享")
	}
	next := a.local
	next.RemoteLevel = level
	if e := save(a.file, next); e != nil {
		return e
	}
	a.local = next
	a.mu.Lock()
	a.remote.level = level
	a.remote.pending = nil
	a.remote.result = ""
	a.mu.Unlock()
	return nil
}

func (a *syncAgent) remoteResponse(req *remoteRequest) {
	if req == nil || !remoteKind(req.Kind) || len(req.Nonce) != 32 {
		return
	}
	now := time.Now().Unix()
	if req.Until <= now || req.Until > now+100 {
		return
	}
	m := a.m
	m.Lock()
	defer m.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.remote.expire(now)
	if a.remote.level != "diagnostics" || a.pause || a.background || a.remote.pending != nil || now-a.remote.lastAction < 30 || a.remote.seen[req.Nonce] > now {
		return
	}
	if _, err := hex.DecodeString(req.Nonce); err != nil {
		return
	}
	if a.remote.seen == nil {
		a.remote.seen = make(map[string]int64)
	}
	a.remote.seen[req.Nonce] = req.Until
	a.remote.lastAction = now
	switch req.Kind {
	case "restart", "update":
		a.remote.pending = req
		a.remote.result = "等待本机确认"
	case "diagnose", "speed":
		if m.paused || m.diagnosing || m.probing || len(m.testing) > 0 {
			a.remote.result = "转发暂停或检测繁忙"
			return
		}
		nodes := make([]*pool, 0, len(m.pools))
		for _, p := range m.pools {
			if p.Type != "tcp" {
				nodes = append(nodes, p)
			}
		}
		if len(nodes) == 0 {
			a.remote.result = "无托管节点"
			return
		}
		if req.Kind == "speed" {
			m.startMeasurements(nodes, "")
			a.remote.result = "已启动托管节点测速"
			return
		}
		m.checkLocked()
		m.diagnosing = true
		a.remote.result = "已启动网络诊断"
		go m.runDiagnostics(m.checkContext, nodes)
	}
}
func (a *syncAgent) remoteConfirm(ctx context.Context, x syncAction) (map[string]string, error) {
	a.mu.Lock()
	p := a.remote.pending
	if a.pause || a.background || p == nil || p.Nonce != x.Code || p.Until <= time.Now().Unix() || a.remote.level != "diagnostics" {
		a.mu.Unlock()
		return nil, errors.New("请求已过期或权限已撤回")
	}
	a.remote.pending = nil
	a.remote.result = "本机已拒绝"
	a.mu.Unlock()
	defer a.signal()
	if !x.Allow {
		return nil, nil
	}
	var err error
	var response map[string]string
	msg := "已请求重启"
	switch p.Kind {
	case "restart":
		c, e := load(a.m.path)
		if e != nil || c.Mode != "client" || c.Web != a.current().Web {
			err = errors.New("本机配置无法重启")
			break
		}
		select {
		case a.m.restart <- struct{}{}:
		default:
		}
	case "update":
		response, err = a.update(ctx, "getUpdate")
		msg = "更新包已下载，请在本机完成安装"
		if response != nil && response["status"] != "" {
			msg = response["status"]
		}
	default:
		err = fmt.Errorf("不支持该操作")
	}
	if err != nil {
		msg = "本机执行失败"
	}
	a.mu.Lock()
	a.remote.result = msg
	a.mu.Unlock()
	return response, err
}

func (a *syncAgent) remoteOwnerCall(ctx context.Context, x syncAction) (map[string]string, error) {
	v := a.status()
	if !v.Owner || !v.Enabled || v.Pending {
		return nil, errors.New("仅管理设备可访问")
	}
	raw, e := os.ReadFile(filepath.Join(a.dir, "sync-local.json"))
	var current localSync
	if e != nil || json.Unmarshal(raw, &current) != nil || len(current.Nodes) == 0 {
		return nil, errors.New("配置中心未就绪")
	}
	cfg, e := identity(a.dir, "client")
	if e != nil {
		return nil, e
	}
	reply, e := exchange(ctx, current.Nodes[0], cfg.Certificates[0], syncReq{Op: x.Action, Kind: x.Direction, ID: x.ID})
	if e != nil {
		return nil, e
	}
	if reply.Snapshot == nil {
		return nil, errors.New("请先升级配置中心")
	}
	data, e := json.Marshal(reply.Snapshot)
	return map[string]string{"snapshot": string(data)}, e
}
