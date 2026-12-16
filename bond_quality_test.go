package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestBondSampleWindow(t *testing.T) {
	m := new(metrics)
	start := time.Now()
	m.bondAttempt("a", start, context.Canceled)
	if len(m.bondStats) != 0 {
		t.Fatal("cancel counted")
	}
	for i := 0; i < 32; i++ {
		m.bondAttempt("a", start, errors.New("offline"))
	}
	v := m.bondStats["a"]
	if m.bondFactor("a", v.At) != .5 {
		t.Fatal("failure floor")
	}
	m.bondAttempt("a", start, nil)
	if v.Samples != 32 || v.OK != 1 || v.Error != "" || m.bondFactor("a", v.At+60) != 1 {
		t.Fatal(v)
	}
	if m.bondQualityLocked("a", v.At+300).Samples != 0 {
		t.Fatal("expired samples")
	}
}

func TestBondDelayRecovery(t *testing.T) {
	var v bondQuality
	v.observeRTT(100, 20)
	for i := int64(101); i < 105; i++ {
		v.observeRTT(i, 300)
	}
	if v.Slow {
		t.Fatal("short spike")
	}
	v.observeRTT(105, 300)
	if !v.Slow || v.Jitter == 0 {
		t.Fatal("missing congestion")
	}
	for i := int64(106); i < 140; i++ {
		v.observeRTT(i, 20)
	}
	if v.Slow {
		t.Fatal("no recovery")
	}
	v.observeRTT(160, 90)
	if v.Jitter != 0 || v.RTT != 90 {
		t.Fatal("stale baseline")
	}
}
func TestTopologyLocalInterval(t *testing.T) {
	local := config{TopologyMinutes: -1}
	if topologyInterval(-1) != 0 || topologyInterval(0) != 5*time.Minute || topologyInterval(7) != 7*time.Minute {
		t.Fatal("interval")
	}
	if sharedConfig(local).TopologyMinutes != 0 || mergeLocal(config{TopologyMinutes: 7}, local).TopologyMinutes != -1 {
		t.Fatal("local interval overwritten")
	}
}
