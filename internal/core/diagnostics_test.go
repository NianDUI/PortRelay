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
