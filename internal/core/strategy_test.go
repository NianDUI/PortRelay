package core

import (
	"encoding/json"
	"testing"
	"time"
)

func TestRuleEngine(t *testing.T) {
	r := *builtinRules
	defer runningRules.Store(builtinRules)
	r.LoadMode = "sum"
	r.FailureWeight = 0.5
	r.TrafficScale = 0.5
	r.HopCost = 120
	raw, _ := json.Marshal(r)
	s, e := parseRules(raw)
	if e != nil {
		t.Fatal(e)
	}
	runningRules.Store(s)
	u := utilization{Limit: 10, Up: 3, Down: 2, Penalty: 0.4}
	if u.available() != 4 {
		t.Fatal(u.available())
	}
	p := pathStat{Via: "test", MS: 20, At: 10}
	if p.cost(11, false) != 140 {
		t.Fatal("path weight")
	}
	c := classifier{last: time.Now()}
	c.update(c.last.Add(time.Second), 0, 0, 8, defaults)
	if c.threshold != 100 {
		t.Fatal(c.threshold)
	}
	r.LoadMode = "bad"
	raw, _ = json.Marshal(r)
	if _, e = parseRules(raw); e == nil {
		t.Fatal("invalid mode")
	}
}
