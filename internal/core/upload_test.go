package core

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUploadMeasurement(t *testing.T) {
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys")
	if err := os.Mkdir(keys, 0700); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"server", "client"} {
		if err := createIdentity(keys, role); err != nil {
			t.Fatal(err)
		}
	}
	sc, _ := identity(dir, "server")
	cc, _ := identity(dir, "client")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for range 2 {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serveEndpoint(c, sc, nil, nil, nil)
		}
	}()
	p := &pool{client: &client{cfg: cc, endpoints: []string{l.Addr().String()}, dialer: net.Dialer{Timeout: time.Second}}}
	sample, err := p.measure(t.Context())
	if err != nil || sample.Mbps <= 0 || sample.UploadMbps <= 0 || sample.UploadAt == 0 {
		t.Fatal(sample, err)
	}
	a, b := net.Pipe()
	go func() { defer b.Close(); b.Write([]byte{16}) }()
	if uploadSample(t.Context(), a) != 0 {
		t.Fatal("invalid acknowledgement counted")
	}
}
func TestUploadPolicy(t *testing.T) {
	p := policy{UploadPaths: 2, UploadNode: "a"}
	if p.merge(policy{UploadNode: "auto"}).UploadPaths != 2 || p.merge(policy{UploadPaths: 1}).UploadNode != "a" || (policy{UploadPaths: 9}).validate() == nil {
		t.Fatal("policy")
	}
	d := registry{History: []revision{{Profile: profile{Config: config{Routes: []route{{Policy: p}}}}}}}
	if d.checkWriterSchema(syncReq{Op: "push", ProfileSchema: compressionSchema}) == nil || d.checkWriterSchema(syncReq{Op: "push", ProfileSchema: uploadSchema}) != nil {
		t.Fatal("writer schema")
	}
}
func TestUploadReplica(t *testing.T) {
	c := config{Policy: policy{UploadPaths: 1}}
	a := syncAgent{m: &manager{cfg: c}, local: localSync{Version: 2, Digest: configDigest(c)}}
	if err := a.record(syncResp{Current: &revision{Version: 2}}, "", true); err == nil || err.Error() != "副本同版本配置内容不一致" {
		t.Fatal(err)
	}
}
func TestUploadSchedule(t *testing.T) {
	now := time.Now()
	a := newLane(nil, bondHello{Host: "a", Mbps: 1}, nil)
	b := newLane(nil, bondHello{Host: "b", Mbps: 8}, nil)
	lanes := map[string]*bondLane{"a": a, "b": b}
	p := policy{UploadPaths: 1}
	pick := func() *bondLane { return uploadLane(lanes, bondBlock, p, now, nil, nil) }
	if pick() != b {
		t.Fatal("auto")
	}
	a.role, b.role = roleAssist, roleMain
	a.preferred = true
	if pick() != a {
		t.Fatal("preference")
	}
	a.progress = now
	a.inFlight = 1 << 20
	if pick() != nil {
		t.Fatal("spilled through a full window")
	}
	now = now.Add(1500 * time.Millisecond)
	if pick() != nil {
		t.Fatal("brief ACK gap switched a full upload window")
	}
	a.inFlight = bondBlock
	if pick() != a {
		t.Fatal("short ACK gap moved upload to a helper")
	}
	now = now.Add(1500 * time.Millisecond)
	if pick() != b {
		t.Fatal("stalled")
	}
	a.inFlight = 0
	a.retryAfter = now.Add(15 * time.Second)
	if pick() != b {
		t.Fatal("cooldown")
	}
	now = a.retryAfter
	if pick() != a {
		t.Fatal("recovery")
	}
	a.timing.Slow, a.timing.LastAck = true, now.Unix()
	if pick() != b {
		t.Fatal("slow")
	}
	a.timing.Slow = false
	p.UploadPaths = 2
	a.role, b.role = "", ""
	a.preferred = false
	a.finish, b.finish = 0, 0
	count := 0
	for range 90 {
		if pick() == a {
			count++
		}
	}
	if count != 10 {
		t.Fatal(count)
	}
}
func TestUploadPrediction(t *testing.T) {
	now := time.Now()
	p := policy{Download: "bond", Traffic: "auto", UploadPaths: 1, Threshold: 8, tuning: defaults}
	a := &pool{relay: relay{Host: "a", tuning: defaults}, meter: &capacity{sample: measurement{Mbps: 100, UploadMbps: 1, At: now.Unix(), UploadAt: now.Unix()}}}
	b := &pool{relay: relay{Host: "b", tuning: defaults}, meter: &capacity{sample: measurement{Mbps: 1, UploadMbps: 20, At: now.Unix(), UploadAt: now.Unix()}}}
	r := &routeState{route: route{Policy: p}, stats: &metrics{}, pools: []*pool{a, b}}
	f := flow{route: r, node: a, connected: 1, boost: make(chan struct{}, 1), class: classifier{last: now.Add(-500 * time.Millisecond)}}
	f.upload.Store(55000)
	f.preview(now)
	if r.stats.uploadUntil.Load() != now.Unix()+5 || r.stats.hotUntil.Load() != 0 || len(f.boost) != 0 {
		t.Fatal("upload preview")
	}
	if plan := r.plan(0, false, false); plan.nodes[0] != b || plan.large {
		t.Fatal(plan.reason)
	}
	r.Policy.UploadNode = "a"
	if r.plan(0, false, false).nodes[0] != a {
		t.Fatal("preference")
	}
	r.stats.health("a", false)
	if r.plan(0, false, false).nodes[0] != b {
		t.Fatal("unhealthy preference")
	}
}
func TestDirectBackoff(t *testing.T) {
	r := new(routeState)
	now := time.Now()
	r.failDirect(nil, now, 3*time.Second)
	for _, s := range []int{3, 6, 12, 24, 48, 60, 60} {
		now = now.Add(2 * time.Second)
		r.failDirect(r.directState.Load(), now, 3*time.Second)
		next := r.directState.Load()
		if next.retryAt.Sub(now) != time.Duration(s)*time.Second {
			t.Fatal(s, next.retryAt.Sub(now))
		}
		now = next.retryAt
	}
}

func TestUploadFirstDuringDownload(t *testing.T) {
	now := time.Now().Unix()
	makeNode := func(name string, role bulkRole, down, up float64) *pool {
		return &pool{relay: relay{Host: name, BulkRole: role, tuning: defaults}, meter: &capacity{sample: measurement{Mbps: down, UploadMbps: up, At: now, UploadAt: now}}}
	}
	main, assist := makeNode("download", roleMain, 100, 1), makeNode("upload", roleAssist, 2, 40)
	p := policy{Download: "bond", Large: "bandwidth", LargeNode: "auto", UploadNode: assist.Host, UploadPaths: 1, Traffic: "auto", Threshold: 8, tuning: defaults}
	r := &routeState{route: route{Policy: p}, pools: []*pool{main, assist}, stats: &metrics{}}
	r.stats.hotUntil.Store(now + 5)
	check := func(want *pool) {
		t.Helper()
		for _, dial := range []bool{false, true} {
			plan := r.plan(0, false, dial)
			if plan.nodes[0] != want || !plan.large {
				t.Fatalf("first=%s want=%s large=%t %s", plan.nodes[0].Host, want.Host, plan.large, plan.reason)
			}
		}
	}
	check(assist)
	r.Policy.LargeNode = main.Host
	check(main)
	r.Policy.LargeNode = "auto"
	r.stats.health(assist.Host, false)
	check(main)
	r.stats.health(assist.Host, true)
	r.Policy.UploadNode = "auto"
	r.stats.uploadUntil.Store(now + 5)
	check(main)
	r.stats.add(now, 256<<10, true)
	check(assist)
	r.stats.add(now, 512<<10, false)
	check(main)
	if r.stats.predictUpload(now + 6) {
		t.Fatal("stale upload")
	}
}

func TestUploadStickyFallback(t *testing.T) {
	now := time.Now()
	a := newLane(nil, bondHello{Host: "a", Mbps: 10}, nil)
	b := newLane(nil, bondHello{Host: "b", Mbps: 11}, nil)
	lanes := map[string]*bondLane{"a": a, "b": b}
	pick := func() *bondLane { return uploadLane(lanes, bondBlock, policy{UploadPaths: 1}, now, a, nil) }
	if pick() != a {
		t.Fatal("small score change switched path")
	}
	b.share = 15
	if pick() != b {
		t.Fatal("missed a faster path between bursts")
	}
	a.progress = now
	a.inFlight = bondBlock
	if pick() != a {
		t.Fatal("split a healthy burst")
	}
	b.preferred = true
	if pick() != b {
		t.Fatal("ignored returning preferred path")
	}
	b.preferred = false
	now = now.Add(3 * time.Second)
	if pick() != b {
		t.Fatal("stalled path remained sticky")
	}
	delete(lanes, "a")
	if pick() != b {
		t.Fatal("detached path")
	}
}
func TestUploadAsymmetricPressure(t *testing.T) {
	p := pool{relay: relay{tuning: defaults}}
	u := utilization{Limit: 2, UploadLimit: 40, Up: 4, Forced: true}
	if !p.uploadReady(u) {
		t.Fatal("light upload compared with downlink")
	}
	u.Down = 2
	if p.uploadReady(u) {
		t.Fatal("downlink saturated")
	}
	u.Up, u.Down = 30, 0
	if p.uploadReady(u) {
		t.Fatal("uplink saturated")
	}
	u.Up, u.UploadLimit = 4, 0
	if p.uploadReady(u) {
		t.Fatal("forced without uplink sample")
	}
}
