package core

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestAdaptiveRetryAndCache(t *testing.T) {
	m := &mesh{paths: map[string]map[string]*pathStat{}}
	calls := 0
	m.directDial = func(context.Context, string, string) (net.Conn, error) {
		calls++
		a, b := net.Pipe()
		b.Close()
		return a, nil
	}
	p := m.observe("app", "", time.Second, errors.New("down"), 0, pathStat{})
	if _, ok := m.recent("app", "", p.At+16); ok {
		t.Fatal("cached error too long")
	}
	pending := map[string]int64{"": p.At}
	q := meshRequest{Probe: true, Light: true, Route: "app", Until: p.At - 1}
	m.recheck(q, []meshExit{{}}, pending)
	if calls != 0 {
		t.Fatal("expired grant")
	}
	q.Until = p.At + 60
	m.recheck(q, []meshExit{{}}, pending)
	m.recheck(q, []meshExit{{}}, pending)
	v, ok := m.recent("app", "", p.At+20)
	if !ok || v.Source != "cached" || v.Error != "" || calls != 1 {
		t.Fatal(v, calls)
	}
	if _, ok := m.recent("app", "", v.At+90); ok {
		t.Fatal("expired cache")
	}
}
func TestAdaptiveChoice(t *testing.T) {
	m := &mesh{paths: map[string]map[string]*pathStat{}}
	a := m.observe("r", "", 100*time.Millisecond, nil, 0, pathStat{})
	b := m.observe("r", "b", 70*time.Millisecond, nil, 0, pathStat{})
	m.active("r", "b", 1)
	list := []meshExit{{}, {host: "b"}}
	m.preferRecent("r", list, a.At, false)
	if list[0].host != "b" {
		t.Fatal("marginal change")
	}
	v := m.observe("r", "b", 200*time.Millisecond, nil, 0, pathStat{})
	if v.Jitter <= 0 || v.MS <= b.MS || v.MS >= 200 {
		t.Fatal(v)
	}
	list = []meshExit{{}, {host: "b"}}
	m.preferRecent("r", list, v.At, false)
	if list[0].host != "" {
		t.Fatal("held degraded path")
	}
	if scanDelay(nil, 5*time.Minute, true) != 10*time.Minute || scanDelay([]topologyRow{{meshReply: meshReply{Error: "down"}}}, 5*time.Minute, true) != time.Minute {
		t.Fatal("scan delay")
	}
}
