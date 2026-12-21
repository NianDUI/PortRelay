package core

import (
	"fmt"
	"net"
	"path/filepath"
	"portrelay/internal/lan"
	"testing"
	"time"
)

func TestQualityProfiles(t *testing.T) {
	dir := t.TempDir()
	m := &manager{path: filepath.Join(dir, "client.json"), network: "A", qualityLog: networkLog{}}
	p := &pool{relay: relay{Host: "edge"}, meter: &capacity{sample: measurement{At: time.Now().Unix(), Mbps: 15}}}
	m.noteQuality(p, &observation{MS: 20})
	m.noteQuality(p, &observation{Error: "timeout"})
	fresh := &manager{path: m.path}
	fresh.loadQuality()
	fresh.network = "B"
	fresh.loadMeters()
	if len(fresh.meters) != 0 {
		t.Fatal("cross-network profile")
	}
	fresh.network = "A"
	fresh.restoreQuality()
	b := fresh.meters["edge"]
	if b == nil || b.sample.Mbps != 15 || b.failRate != .5 || b.latency != 20 {
		t.Fatal("profile not restored")
	}
}
func TestUDPExitCooldown(t *testing.T) {
	r := &routeState{}
	exits := []candidate{{Host: "one"}, {Host: "two"}}
	r.recordUDP("a", "", false)
	r.recordUDP("a", "two", true)
	if r.udpOptions("a", exits)[0].Host != "two" || r.udpOptions("b", exits)[0].Host != "" {
		t.Fatal("unexpected path selection")
	}
	r.udpHistory.Store([2]string{"a", ""}, transportSample{At: time.Now().Unix() - 31})
	if r.udpOptions("a", exits)[0].Host != "" {
		t.Fatal("single hop recovery")
	}
}
func TestDiagnosticPackets(t *testing.T) {
	dir := testKeys(t)
	n := testRelay(t, dir, dualEcho(t), true)
	cfg, err := identity(dir, "client")
	if err != nil {
		t.Fatal(err)
	}
	p := pool{relay: n, client: &client{cfg: cfg, endpoints: []string{net.JoinHostPort(n.Host, fmt.Sprint(n.Ports[0]))}}}
	d := p.diagnose(t.Context())
	if d.Sent != 8 || d.Received != 8 || d.RTT <= 0 {
		t.Fatal(d)
	}
}
func TestUDPDistribution(t *testing.T) {
	r := &routeState{stats: &metrics{}, penalty: time.Minute}
	a := &pool{relay: relay{Host: "a"}, meter: &capacity{}}
	b := &pool{relay: relay{Host: "b"}, meter: &capacity{}}
	nodes := []*pool{a, b}
	r.balanceUDP(nodes)
	r.balanceUDP(nodes)
	if nodes[0] != b {
		t.Fatal("second association did not move")
	}
	r.stats.health("b", false)
	nodes = []*pool{a, b}
	r.balanceUDP(nodes)
	if nodes[0] != a {
		t.Fatal("failed node selected")
	}
}

func TestNeverShareConsole(t *testing.T) {
	m := &manager{path: filepath.Join(t.TempDir(), "client.json"), ctx: t.Context(), cfg: config{Web: "127.0.0.1:16380"}}
	m.lan.cfg = lan.Config{Enabled: true, Ports: []lan.Port{{Share: true, Local: 16380, Remote: 8080}}}
	if err := m.startLAN(); err == nil || err.Error() != "不能共享 PortRelay 管理端口" || m.lan.active != nil {
		t.Fatal(err)
	}
}

func TestQualityExpiryAndRecovery(t *testing.T) {
	now := time.Now().Unix()
	p := &pool{relay: relay{Host: "main", Mbps: 60, BulkRole: roleMain, tuning: defaults}, meter: &capacity{}}
	other := &pool{relay: relay{Host: "other", Mbps: 10, tuning: defaults}, meter: &capacity{}}
	r := &routeState{route: route{Policy: policy{tuning: defaults, Traffic: "auto", Threshold: 8, Small: "stable", Large: "bandwidth", LargeNode: "auto"}}, pools: []*pool{p, other}, stats: &metrics{}}
	m := &manager{path: filepath.Join(t.TempDir(), "client.json"), network: "A", qualityLog: networkLog{}}
	check := func(want *pool) {
		t.Helper()
		got, _ := r.choose(9 << 20)
		if got[0] != want || len(got) != 2 {
			t.Fatal(got[0].Host, "want", want.Host)
		}
	}
	failure := observation{Error: "lease timeout"}
	p.meter.quality(failure)
	m.noteQuality(p, &failure)
	check(p)
	p.meter.quality(failure)
	m.noteQuality(p, &failure)
	check(other)
	r.Policy.LargeNode = p.Host
	check(p)
	r.Policy.LargeNode = "auto"
	fresh := &manager{path: m.path, meters: map[string]*capacity{}}
	fresh.loadQuality()
	fresh.network = "A"
	fresh.restoreQuality()
	p.meter = fresh.meters[p.Host]
	check(other)
	p.meter.add(now, 1024, false)
	check(p)
	if !p.usage(now+91).degraded || p.usage(now+610).degraded {
		t.Fatal("business grace or check expiry")
	}
	p.meter.quality(observation{MS: 240})
	other.meter.quality(observation{MS: 35})
	if p.usage(now+91).degraded || r.stablePeer(r.pools) != other {
		t.Fatal("recovery or stable lane selection")
	}
	r.Policy.SmallNode = p.Host
	if r.stablePeer(r.pools) != p {
		t.Fatal("explicit stable choice")
	}
	for _, at := range []int64{0, now - 601, now + 600} {
		x := fresh.qualityLog["A"][p.Host]
		x.CheckedAt = at
		fresh.qualityLog["A"][p.Host] = x
		fresh.restoreQuality()
		if b := fresh.meters[p.Host]; b.qualityAt != 0 || b.failRate != 0 || b.checkFailures != 0 {
			t.Fatal("restored stale check", at)
		}
	}
}
