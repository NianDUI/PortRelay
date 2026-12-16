package main

import (
	"math"
	"testing"
	"time"
)

func TestMeasuredMbps(t *testing.T) {
	for _, v := range []struct {
		bytes   int64
		elapsed time.Duration
		want    float64
	}{
		{1, 0, 0}, {100, -time.Millisecond, 0}, {0, time.Second, 0}, {125000, time.Second, 1}, {125, time.Microsecond, 1000},
	} {
		if got := measuredMbps(v.bytes, v.elapsed); math.IsNaN(got) || math.Abs(got-v.want) > 1e-12*v.want {
			t.Errorf("measuredMbps(%d,%s)=%g want %g", v.bytes, v.elapsed, got, v.want)
		}
	}
}
