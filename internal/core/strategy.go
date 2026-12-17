package core

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"portrelay/internal/release"
	"sync/atomic"
)

type strategy struct {
	Version                                                                     int
	TrafficScale, FailureCost, HopCost, ActiveCost, CapacityCost, FailureWeight float64
	LoadMode                                                                    string
	CooldownSeconds                                                             int64
}

//go:embed strategy.json
var strategyJSON []byte
var runningRules atomic.Pointer[strategy]
var builtinRules *strategy

func init() {
	var e error
	builtinRules, e = parseRules(strategyJSON)
	if e != nil {
		panic(e)
	}
	runningRules.Store(builtinRules)
}
func parseRules(b []byte) (*strategy, error) {
	var s strategy
	if json.Unmarshal(b, &s) != nil || s.Version < 1 || s.TrafficScale < 0.1 || s.TrafficScale > 5 || s.FailureWeight < 0 || s.FailureWeight > 5 || s.CooldownSeconds < 1 || s.CooldownSeconds > 600 || s.LoadMode != "peak" && s.LoadMode != "sum" {
		return nil, fmt.Errorf("策略参数无效")
	}
	for _, n := range []float64{s.FailureCost, s.HopCost, s.ActiveCost, s.CapacityCost} {
		if n < 0 || n > 100000 {
			return nil, fmt.Errorf("策略权重无效")
		}
	}
	return &s, nil
}
func (s *strategy) load(up, down float64) float64 {
	if s.LoadMode == "sum" {
		return up + down
	}
	return max(up, down)
}

type ruleCache struct {
	Active, Previous []byte
	Highest          int
}

func ruleFrom(raw []byte) (*strategy, error) {
	if len(raw) == 0 {
		return builtinRules, nil
	}
	m, e := release.Verify(raw)
	if e != nil {
		return nil, e
	}
	return parseRules(m.Rules)
}
func readRules(dir string) (c ruleCache) {
	b, _ := os.ReadFile(filepath.Join(dir, "strategies.json"))
	if json.Unmarshal(b, &c) != nil {
		return ruleCache{}
	}
	return
}
func loadRules(dir string) {
	s, e := ruleFrom(readRules(dir).Active)
	if e == nil && s.Version >= builtinRules.Version {
		runningRules.Store(s)
	}
}
func useRules(dir string, raw []byte, rollback bool) error {
	c := readRules(dir)
	if rollback {
		raw = c.Previous
	}
	s, e := ruleFrom(raw)
	if e != nil {
		return e
	}
	if s.Version < builtinRules.Version || !rollback && s.Version <= max(c.Highest, runningRules.Load().Version) {
		return nil
	}
	c.Previous, c.Active = c.Active, raw
	c.Highest = max(c.Highest, s.Version)
	if e = save(filepath.Join(dir, "strategies.json"), c); e != nil {
		return e
	}
	runningRules.Store(s)
	return nil
}
