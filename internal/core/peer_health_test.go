package core

import (
	"crypto/tls"
	"errors"
	"testing"
	"time"
)

func TestPeerHealthBoundaries(t *testing.T) {
	primary := syncNode{Host: "192.0.2.10", Cert: []byte("a"), Control: 12400}
	peer := syncNode{Host: "192.0.2.11", Cert: []byte("b"), Control: 12400}
	h := &syncHub{self: primary.Cert, data: registry{Nodes: []syncNode{primary, peer}}}
	now := time.Now().Unix()
	exits := []meshExit{{}, {host: peer.Host, cert: peer.Cert, cfg: &tls.Config{}}}
	penalized := func(at int64) bool { return h.unhealthyExits(exits, at)[peer.Host] }
	fail := func() { h.recordPeer(peer, syncResp{}, errors.New("timeout"), now, 0) }
	fail()
	if penalized(now) {
		t.Fatal("penalized a single failure")
	}
	fail()
	if !penalized(now) || penalized(now+300) {
		t.Fatal("failure TTL")
	}
	p := &pathStat{At: now, Via: peer.Host, MS: 12}
	if peerCost(p, now, false, true) <= p.cost(now, false) {
		t.Fatal("no penalty")
	}
	p.Success = now - 30
	if peerCost(p, now, false, true) != p.cost(now, false) {
		t.Fatal("penalized a working path")
	}
	exits[1].cert = []byte("new")
	if penalized(now) {
		t.Fatal("penalized a different identity")
	}
	exits[1].cert = peer.Cert
	h.recordPeer(peer, syncResp{HealthOK: true, Samples: []peerSample{{To: "outside", At: now, Attempts: 1}}}, nil, now, 12)
	if penalized(now) || len(h.healthView(now)) != 1 {
		t.Fatal("recovery or filtering failed")
	}
	h.self = peer.Cert
	h.lastReplica = time.Now().Add(-6 * time.Minute)
	if len(h.healthView(now)) != 0 || len(h.peerRegistry()) != 0 {
		t.Fatal("stale replica")
	}
	h.data.Nodes = h.data.Nodes[:1]
	h.lastReplica = time.Now()
	if len(h.peerRegistry()) != 0 {
		t.Fatal("removed node")
	}
}
func TestPeerHealthBackoff(t *testing.T) {
	var s peerSample
	for i := int64(1); i <= 130; i++ {
		s = s.observe(i, 10, true)
	}
	if s.next() != 280 || s.Success != s.Attempts || s.Attempts > 64 {
		t.Fatalf("stable: %+v", s)
	}
	s = s.observe(140, 0, false)
	if s.next() != 160 {
		t.Fatal("first retry")
	}
	for i := int64(1); i <= 12; i++ {
		s = s.observe(140+i, 0, false)
	}
	if s.next() != 332 {
		t.Fatal("retry cap")
	}
	s = s.observe(500, 9, true)
	if s.Attempts != 1 || s.Success != 1 || s.Failures != 0 {
		t.Fatal("stale statistics")
	}
}
