package core

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func linkFixture() (config, linkReport) {
	c := config{Web: "127.0.0.1:16380", Relays: []relay{{Host: "192.0.2.1", Interface: "en0"}, {Host: "192.0.2.2", Interface: "en0"}}, Routes: []route{{Direct: "192.0.2.10:80", Protocol: "udp", Transport: "auto", Policy: policy{Traffic: "small", SmallNode: "auto"}}}}
	l := linkReport{At: time.Now().Unix(), Network: networkID(), Interface: "en0", Links: []linkSample{
		{"local", "192.0.2.1", 24, 20, 12, 30}, {"local", "192.0.2.2", 24, 24, 24, 10},
		{"192.0.2.1", "192.0.2.2", 24, 0, 0, 0},
	}}
	return c, l
}
func TestLinkAPI(t *testing.T) {
	c, l := linkFixture()
	m := &manager{cfg: c, network: l.Network, path: filepath.Join(t.TempDir(), "client.json")}
	post := func(auth bool) int {
		b, _ := json.Marshal(l)
		req := httptest.NewRequest("POST", "http://"+c.Web+"/api/links", bytes.NewReader(b))
		if auth {
			req.Header.Set("Origin", "http://"+c.Web)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-PortRelay", "save")
		}
		w := httptest.NewRecorder()
		m.ServeHTTP(w, req)
		return w.Code
	}
	for _, v := range []int{403, 204, 409} {
		if status := post(v != 403); status != v {
			t.Fatalf("got %d want %d", status, v)
		}
	}
	m.links = nil
	m.loadLinks()
	if m.links.tier("local", "192.0.2.1", l.At) != 2 {
		t.Fatal("missing persisted result")
	}
	m.network = "other"
	m.loadLinks()
	if m.links != nil {
		t.Fatal("wrong network")
	}
}
func TestLinkValidation(t *testing.T) {
	for i, edit := range []func(*linkReport){
		func(l *linkReport) { l.Network = "other" },
		func(l *linkReport) { l.At -= 600 },
		func(l *linkReport) { l.Links[0].Returned = 21 },
		func(l *linkReport) { l.Links[0].To = "other" },
		func(l *linkReport) { l.Links = append(l.Links, l.Links[0]) },
	} {
		c, l := linkFixture()
		now, id := l.At, l.Network
		edit(&l)
		if l.validate(c, id, now) == nil {
			t.Fatalf("accepted invalid case %d", i)
		}
	}
}
func TestLinkOrder(t *testing.T) {
	c, l := linkFixture()
	r := &routeState{route: c.Routes[0], stats: &metrics{}}
	a, b := &pool{relay: c.Relays[0]}, &pool{relay: c.Relays[1]}
	publish := func() {
		if e := l.validate(c, l.Network, l.At); e != nil {
			t.Fatal(e)
		}
		r.links.Store(&l)
	}
	check := func(want *pool) {
		t.Helper()
		nodes := []*pool{a, b}
		r.rankUDP(nodes, 0, false)
		if nodes[0] != want {
			t.Fatalf("first %s want %s", nodes[0].Host, want.Host)
		}
	}
	publish()
	check(b)
	r.Policy.SmallNode = a.Host
	check(a)
	r.Policy.SmallNode = "auto"
	r.stats.failed = map[string]time.Time{b.Host: time.Now()}
	check(a)
	r.stats.failed = nil
	r.Transport = "tls"
	check(a)
	r.Transport = "auto"
	l.Interface = "en1"
	publish()
	check(a)
	l.Interface = "en0"
	l.Links[0] = linkSample{"local", a.Host, 15, 0, 0, 0}
	publish()
	check(a)
	l.Links = append(l.Links, linkSample{a.Host, "192.0.2.10", 24, 0, 0, 0})
	publish()
	check(b)
	exits := []candidate{{Host: b.Host}}
	if r.udpOptions(a.Host, exits)[0].Host != b.Host {
		t.Fatal("lossy final leg")
	}
	r.recordUDP(a.Host, b.Host, false)
	if r.udpOptions(a.Host, exits)[0].Host != "" {
		t.Fatal("ignored failed exit")
	}
	l.At -= 600
	check(a)
}
