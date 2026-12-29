package core

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type policy struct {
	Upload      string `json:"upload,omitempty"`
	UploadMin   int    `json:"uploadMinPaths,omitempty"`
	UploadMax   int    `json:"uploadMaxPaths,omitempty"`
	UploadNode  string `json:"uploadNode,omitempty"`
	UploadPaths int    `json:"uploadPaths,omitempty"`
	MaxHops     int    `json:"maxHops,omitempty"`
	ExitCert    string `json:"exitCert,omitempty"`
	Paths       int    `json:"maxPaths,omitempty"`
	Weighted    string `json:"firstRoute,omitempty"`
	Hold        int    `json:"downloadHoldSec,omitempty"`
	Download    string `json:"download,omitempty"`
	Mesh        string `json:"mesh,omitempty"`
	tuning
	Traffic   string `json:"traffic,omitempty"`
	SmallNode string `json:"smallNode,omitempty"`
	LargeNode string `json:"largeNode,omitempty"`

	Direct    string `json:"direct,omitempty"`
	Small     string `json:"small,omitempty"`
	Large     string `json:"large,omitempty"`
	Threshold int    `json:"thresholdMiB,omitempty"`
}

func (p policy) merge(o policy) policy {
	p.tuning = p.tuning.overlay(o.tuning)
	if o.ExitCert != "" {
		p.ExitCert = o.ExitCert
	}
	if o.MaxHops != 0 {
		p.MaxHops = o.MaxHops
	}
	if o.Upload != "" {
		p.Upload = o.Upload
	}
	if o.UploadMin != 0 {
		p.UploadMin = o.UploadMin
	}
	if o.UploadMax != 0 {
		p.UploadMax = o.UploadMax
	}
	if o.UploadNode != "" {
		p.UploadNode = o.UploadNode
	}
	if o.UploadPaths != 0 {
		p.UploadPaths = o.UploadPaths
	}
	if o.Paths != 0 {
		p.Paths = o.Paths
	}
	if o.Weighted != "" {
		p.Weighted = o.Weighted
	}
	if o.Hold != 0 {
		p.Hold = o.Hold
	}
	if o.Download != "" {
		p.Download = o.Download
	}
	if o.Mesh != "" {
		p.Mesh = o.Mesh
	}
	if o.Traffic != "" {
		p.Traffic = o.Traffic
	}
	if o.SmallNode != "" {
		p.SmallNode = o.SmallNode
	}
	if o.LargeNode != "" {
		p.LargeNode = o.LargeNode
	}
	if o.Direct != "" {
		p.Direct = o.Direct
	}
	if o.Small != "" {
		p.Small = o.Small
	}
	if o.Large != "" {
		p.Large = o.Large
	}
	if o.Threshold != 0 {
		p.Threshold = o.Threshold
	}
	return p
}
func (p policy) validate() error {
	if err := defaults.overlay(p.tuning).validateTuning(); err != nil {
		return err
	}
	if p.Weighted != "" && p.Weighted != "weighted" && p.Weighted != "ordered" {
		return fmt.Errorf("首连接策略无效")
	}
	if p.MaxHops != 0 && (p.MaxHops < 2 || p.MaxHops > 4) {
		return fmt.Errorf("TCP 中转跳数上限应为 2–4")
	}
	if p.Upload != "" && p.Upload != "adaptive" && p.Upload != "fixed" {
		return fmt.Errorf("无效的上传调度模式")
	}
	if p.UploadMin < 0 || p.UploadMin > 8 || p.UploadMax < 0 || p.UploadMax > 8 || p.UploadMax > 0 && p.UploadMin > p.UploadMax {
		return fmt.Errorf("自动上传路径数应为 1–8，最小值不能超过最大值")
	}
	if p.Upload == "adaptive" {
		paths := p.Paths
		if paths == 0 {
			paths = 3
		}
		if p.UploadMin > paths || p.UploadMax > paths {
			return fmt.Errorf("自动上传路径数不能超过聚合上限")
		}
	}
	if p.UploadPaths < 0 || p.UploadPaths > 8 {
		return fmt.Errorf("上传路径上限应为 1–8，留空跟随聚合上限")
	}
	if p.Paths != 0 && (p.Paths < 2 || p.Paths > 8) {
		return fmt.Errorf("聚合路径上限应为 2–8")
	}
	if p.Download == "bond" {
		if _, err := exitRoots(p.ExitCert); err != nil {
			return fmt.Errorf("请提供聚合出口的 DER Base64 证书")
		}
	}
	if p.Hold < 0 || p.Hold > 600 {
		return fmt.Errorf("下载保持时间应为 1–600 秒")
	}
	if p.Download != "" && p.Download != "auto" && p.Download != "bond" && p.Download != "parallel" && p.Download != "off" {
		return fmt.Errorf("下载调度无效")
	}
	if p.Mesh != "" && p.Mesh != "adaptive" && p.Mesh != "single" {
		return fmt.Errorf("无效的网状策略")
	}
	if p.Traffic != "auto" && p.Traffic != "small" && p.Traffic != "large" {
		return fmt.Errorf("流量模式无效")
	}
	if p.Direct != "prefer" && p.Direct != "only" && p.Direct != "relay" {
		return fmt.Errorf("直连策略无效")
	}
	for _, v := range []string{p.Small, p.Large} {
		if v != "stable" && v != "bandwidth" {
			return fmt.Errorf("线路偏好无效")
		}
	}
	if p.Threshold < 1 || p.Threshold > 1000000 {
		return fmt.Errorf("阈值应为 1 到 1000000 MiB")
	}
	return nil
}

type relay struct {
	BulkRole bulkRole `json:"bulkRole,omitempty"`
	tuning
	Type      string `json:"type,omitempty"`
	Route     string `json:"route,omitempty"`
	Interface string `json:"interface,omitempty"`

	ControlBackup int     `json:"controlBackup,omitempty"`
	Control       int     `json:"control,omitempty"`
	Disabled      bool    `json:"disabled,omitempty"`
	Host          string  `json:"host"`
	Ports         []int   `json:"ports"`
	Mbps          float64 `json:"mbps"`
}
type pool struct {
	quicRetry atomic.Int64
	warm      warmLane
	bulkWarm  warmLane
	exitKey   string
	pin       []byte
	busy      bool // protected by meter mutex
	relay
	client *client
	meter  *capacity
}

func validRange(p []int, control int) bool {
	limit := 64
	if control != 0 {
		if control < 1 || control > 65535 || len(p) != 2 || control >= p[0] && control <= p[1] {
			return false
		}
		limit = 1000
	}
	return len(p) == 2 && p[0] > 0 && p[1] <= 65535 && p[0] <= p[1] && p[1]-p[0] < limit
}
func (c *config) validateClient() error {
	if c.TopologyMinutes < -1 || c.TopologyMinutes > 1440 {
		return fmt.Errorf("自动拓扑间隔应为 1 至 1440 分钟，0 默认，-1 关闭")
	}
	if c.SpeedHours == 0 {
		c.SpeedHours = 6
	}
	if c.SpeedHours < -1 || c.SpeedHours > 720 {
		return fmt.Errorf("测速间隔应为 1–720 小时或 -1（关闭）")
	}
	c.Policy = (policy{Mesh: "adaptive", tuning: defaults, Direct: "prefer", Small: "stable", Large: "bandwidth", Threshold: 8, Traffic: "auto", SmallNode: "auto", LargeNode: "auto"}).merge(c.Policy)
	if err := c.Policy.validate(); err != nil {
		return err
	}
	if c.Host != "" || len(c.Ports) > 0 {
		if len(c.Relays) > 0 {
			return fmt.Errorf("旧版 host/ports 和 relays 只能指定一种")
		}
		c.Relays = []relay{{Host: c.Host, Ports: c.Ports}}
		c.Host = ""
		c.Ports = nil
	}
	seen := map[string]bool{}
	for _, n := range c.Relays {
		if !n.BulkRole.valid() {
			return fmt.Errorf("%s 的大流量参与策略无效", n.Host)
		}
		base := c.Policy.tuning.overlay(n.tuning)
		if err := base.validateTuning(); err != nil {
			return fmt.Errorf("%s: %w", n.Host, err)
		}
		for _, r := range c.Routes {
			if n.Type != "tcp" || r.Name == n.Route {
				if err := base.overlay(r.Policy.tuning).validateTuning(); err != nil {
					return fmt.Errorf("%s / %s: %w", r.Name, n.Host, err)
				}
			}
		}
		if n.Type == "tcp" {
			found := false
			for _, r := range c.Routes {
				if r.Name == n.Route {
					found = true
				}
			}
			if !found || n.Route == "" || n.Control != 0 || len(n.Ports) != 2 || n.Ports[0] != n.Ports[1] || net.ParseIP(n.Host).IsLoopback() || strings.EqualFold(n.Host, "localhost") {
				return fmt.Errorf("外部 TCP 节点需指定已存在的映射和单个固定端口")
			}
		} else if n.Type != "" && n.Type != "portrelay" {
			return fmt.Errorf("中转类型无效")
		}
		if !validBackup(n.Control, n.ControlBackup, n.Ports) {
			return fmt.Errorf("%s 备用控制端口需配置主端口且不能与主端口或数据端口重复", n.Host)
		}
		if strings.TrimSpace(n.Host) == "" || seen[n.Host] || !validRange(n.Ports, n.Control) || n.Mbps < 0 {
			return fmt.Errorf("请检查中转地址、端口范围（动态最多 1000，静态最多 64，控制端口需在范围外）、带宽和重复节点")
		}
		seen[n.Host] = true
	}
	check := func(p policy) error {
		for _, n := range c.Relays {
			if n.Type == "tcp" && n.Host == p.UploadNode {
				return fmt.Errorf("上传首选仅支持托管节点")
			}
		}
		for _, host := range []string{p.SmallNode, p.LargeNode, p.UploadNode} {
			if host != "" && host != "auto" && !seen[host] {
				return fmt.Errorf("首选节点 %s 不存在，请先将对应策略改为自动", host)
			}
		}
		return nil
	}
	if err := check(c.Policy); err != nil {
		return err
	}
	for _, r := range c.Routes {
		if err := check(r.Policy); err != nil {
			return err
		}
	}
	if c.Web != "" {
		h, p, e := net.SplitHostPort(c.Web)
		if e != nil || h != "127.0.0.1" || p == "" || p == "0" {
			return fmt.Errorf("管理页仅支持 127.0.0.1:端口")
		}
	}
	return nil
}

// 以映射为单位汇总最近十个自然秒的双向字节数。
type bucket struct{ sec, bytes, up int64 }
type metrics struct {
	bondStats                  map[string]*bondQuality
	probes                     map[string]probeResult
	credits                    map[string]float64
	paths                      map[string]map[string]pathStat
	lastBulk                   atomic.Int64
	hotUntil                   atomic.Int64
	uploadUntil, uploadLearned atomic.Int64
	learnedUntil               atomic.Int64
	sync.Mutex
	window           [10]bucket
	upload, download int64
	active           map[string]int
	attempts         map[string]observation
	last             string
	failed           map[string]time.Time
}

func (m *metrics) add(sec int64, n int, upload bool) {
	m.Lock()
	defer m.Unlock()
	b := &m.window[sec%10]
	if b.sec != sec {
		*b = bucket{sec: sec}
	}
	b.bytes += int64(n)
	if upload {
		b.up += int64(n)
		m.upload += int64(n)
	} else {
		m.download += int64(n)
	}
}
func (m *metrics) snapshot(sec int64) (string, int64) {
	m.Lock()
	defer m.Unlock()
	var total int64
	for _, b := range m.window {
		if b.sec > sec-10 && b.sec <= sec {
			total += b.bytes
		}
	}
	return m.last, total
}
func (m *metrics) status(s string) {
	if m == nil {
		return
	}
	m.Lock()
	m.last = s
	m.Unlock()
}
func (m *metrics) health(host string, ok bool) {
	m.Lock()
	defer m.Unlock()
	if ok {
		delete(m.failed, host)
		return
	}
	if m.failed == nil {
		m.failed = map[string]time.Time{}
	}
	m.failed[host] = time.Now()
}
func (p policy) large(n int64) bool {
	return p.Traffic == "large" || p.Traffic != "small" && n >= int64(p.Threshold)<<20
}
func (p policy) preferredHost(n int64) string {
	if p.large(n) {
		return p.LargeNode
	}
	return p.SmallNode
}
func (p policy) preference(n int64) string {
	if p.large(n) {
		return p.Large
	}
	return p.Small
}
func (r *routeState) ordered() []*pool {
	_, n := r.stats.snapshot(time.Now().Unix())
	list, _ := r.choose(r.stats.recentPressure(time.Now().Unix(), n))
	return list
}
func (r *routeState) prediction(n int64) int64 {
	if r.Policy.Mode != "off" && r.Policy.Traffic == "auto" && r.stats.holdUntil() > time.Now().Unix() {
		return max(n, int64(r.Policy.Threshold)<<20)
	}
	return n
}
func (r *routeState) choose(n int64) ([]*pool, bool) {
	nodes, spill, _ := r.chooseFor(r.prediction(n), false)
	return nodes, spill
}
func (r *routeState) chooseFor(n int64, udp bool) ([]*pool, bool, bool) {
	now := time.Now()
	list := make([]*pool, 0, len(r.pools))
	reset := func() {
		list = list[:0]
		for _, node := range r.pools {
			if !udp || node.Type != "tcp" {
				list = append(list, node)
			}
		}
	}
	reset()
	if len(list) < 2 {
		return list, false, false
	}
	loads := map[string]utilization{}
	for _, p := range list {
		u := p.usage(now.Unix())
		// Use recent delivery feedback on this mapping only. Avoid stacking
		// the same outage twice when the background probe also failed.
		if !udp && r.Policy.Mode == "learn" && r.Policy.large(n) && r.Policy.Large == "bandwidth" && p.Mode != "off" && p.Type != "tcp" {
			u.Penalty = max(u.Penalty, 1-r.stats.bondFactor(p.Host, now.Unix()))
		}
		loads[p.Host] = u
	}
	penalty := r.penalty
	if penalty == 0 {
		penalty = time.Minute
	}
	r.stats.Lock()
	defer r.stats.Unlock()
	auto := r.Policy.Traffic == "auto" || r.Policy.Traffic == ""
	order := func(pin, preference string, avoidBusy, large bool) {
		sort.SliceStable(list, func(i, j int) bool {
			a, b := list[i], list[j]
			badA, badB := now.Sub(r.stats.failed[a.Host]) < penalty, now.Sub(r.stats.failed[b.Host]) < penalty
			if badA != badB {
				return !badA
			}
			x, y := loads[a.Host], loads[b.Host]
			if auto && avoidBusy && x.Forced != y.Forced {
				return !x.Forced
			}
			if avoidBusy && x.Busy != y.Busy {
				return !x.Busy
			}
			if auto && avoidBusy && x.Forced && y.Forced {
				return x.available() > y.available()
			}
			if pin != "auto" && (a.Host == pin || b.Host == pin) {
				return a.Host == pin && b.Host != pin
			}
			if r.Policy.Mode == "learn" && x.degraded != y.degraded {
				return !x.degraded
			}
			if large && a.BulkRole.tier() != b.BulkRole.tier() {
				return a.BulkRole.tier() < b.BulkRole.tier()
			}
			if preference == "bandwidth" {
				return x.available() > y.available()
			}
			if preference == "stable" && r.Policy.Mode != "off" {
				return stability(x) < stability(y)
			}
			return false
		})
		if !large || preference != "bandwidth" || (pin != "" && pin != "auto") {
			return
		}
		// Anchor each band to its fastest member. Pairwise 10% comparisons
		// are non-transitive and can promote a much slower fallback.
		for start := 0; start < len(list); {
			first := list[start]
			top := loads[first.Host]
			if top.available() <= 0 {
				start++
				continue
			}
			floor := top.available() * 0.9
			failed := now.Sub(r.stats.failed[first.Host]) < penalty
			end := start + 1
			for end < len(list) {
				p := list[end]
				u := loads[p.Host]
				if r.Policy.Mode == "learn" && u.degraded != top.degraded || p.BulkRole.tier() != first.BulkRole.tier() || (now.Sub(r.stats.failed[p.Host]) < penalty) != failed ||
					(avoidBusy && (u.Busy != top.Busy || u.Forced != top.Forced)) ||
					u.available() < floor {
					break
				}
				end++
			}
			band := list[start:end]
			if len(band) > 1 {
				sort.SliceStable(band, func(i, j int) bool {
					return loads[band[i].Host].latencyMS < loads[band[j].Host].latencyMS
				})
			}
			start = end
		}
	}
	// Leave spare capacity on the stable path for interactive connections.
	if auto && r.Policy.large(n) {
		order(r.Policy.SmallNode, r.Policy.Small, false, false)
		p := list[0]
		x := loads[p.Host]
		if p.Mode != "off" && x.Limit > 0 && max(x.Up, x.Down)*100 >= float64(100-defaults.overlay(p.tuning).Reserve)*x.Limit {
			x.Busy = true
			loads[p.Host] = x
		}
		reset()
	}
	order(r.Policy.preferredHost(n), r.Policy.preference(n), false, r.Policy.large(n))
	saturated := auto && loads[list[0].Host].Busy
	if saturated {
		reset()
		order(r.Policy.LargeNode, r.Policy.Large, true, true)
	} else if auto {
		// Keep the chosen primary. Apply pressure ordering to the retry list too.
		order(r.Policy.preferredHost(n), r.Policy.preference(n), true, r.Policy.large(n))
	}
	kept := !saturated && r.keepEntry(list, loads, n, udp, now, penalty)
	return list, saturated, kept
}

type counted struct {
	framed bool
	meter  *capacity
	f      *flow
	net.Conn
	m *metrics
}

func (c counted) CloseWrite() error { return c.Conn.(*net.TCPConn).CloseWrite() }
func (c counted) Read(b []byte) (int, error) {
	n, e := c.Conn.Read(b)
	if n > 0 {
		if c.f != nil {
			c.f.upload.Add(int64(n))
		}
		c.meter.add(time.Now().Unix(), n, true)
		c.m.add(time.Now().Unix(), n, true)
	}
	return n, e
}
func (c counted) Write(b []byte) (int, error) {
	n, e := c.Conn.Write(b)
	if n > 0 {
		if c.f != nil {
			c.f.download.Add(int64(n))
		}
		if !c.framed {
			c.meter.add(time.Now().Unix(), n, false)
		}
		c.m.add(time.Now().Unix(), n, false)
	}
	return n, e
}
func (r *routeState) pipe(ctx context.Context, local, remote net.Conn, label string, meter *capacity) {
	stop := context.AfterFunc(ctx, func() { remote.Close() })
	defer stop()
	if r.stats != nil {
		finish := r.stats.begin(label)
		defer finish()
		f, _ := ctx.Value(flowKey{}).(*flow)
		inner := remote
		packed, compressed := remote.(*packedConn)
		if compressed {
			inner = packed.Conn
		}
		reader, framed := inner.(*downloadReader)
		if compressed {
			packed.meter, packed.framed = meter, framed
			if f != nil {
				packed.saved = &f.saved
			}
		}
		if f != nil {
			f.mu.Lock()
			f.label.Store(label)
			f.class.last = time.Now()
			f.downloadStream = reader
			f.packed = compressed
			if meter != nil {
				for _, p := range r.pools {
					if p.meter == meter {
						f.node = p
						break
					}
				}
			}
			f.peer = remote.RemoteAddr().String()
			if _, ok := inner.(*quicStream); ok {
				f.transport = "QUIC"
			} else if meter != nil && f.node != nil && f.node.Type != "tcp" {
				f.transport = "TCP/TLS"
			} else {
				f.transport = "TCP"
			}
			if label == "备用直连" {
				f.target = r.Alternate
			}
			f.confirmEntry()
			f.connected = time.Now().UnixMilli()
			f.mu.Unlock()
		}
		if compressed {
			meter = nil
		}
		local = counted{framed, meter, f, local, r.stats}
	}
	bridge(local, remote)
}
