package core

import "time"

// Keep deadlines on the Go clock. Windows may need a finer counter for
// sub-millisecond dial and throughput measurements.
var startMeasurement = func() func() time.Duration {
	start := time.Now()
	return func() time.Duration { return time.Since(start) }
}

func measuredMbps(n int64, elapsed time.Duration) float64 {
	if n <= 0 || elapsed <= 0 {
		return 0
	}
	return float64(n) * 8e-6 / elapsed.Seconds()
}
