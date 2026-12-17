package core

import (
	"golang.org/x/sys/windows"
	"time"
	"unsafe"
)

func init() {
	kernel := windows.NewLazySystemDLL("kernel32.dll")
	freq := kernel.NewProc("QueryPerformanceFrequency")
	counter := kernel.NewProc("QueryPerformanceCounter")
	read := func(proc *windows.LazyProc) int64 {
		var v int64
		if ok, _, _ := proc.Call(uintptr(unsafe.Pointer(&v))); ok == 0 {
			return 0
		}
		return v
	}
	hz := read(freq)
	if hz <= 0 {
		return
	}
	fallback := startMeasurement
	startMeasurement = func() func() time.Duration {
		start := read(counter)
		if start == 0 {
			return fallback()
		}
		return func() time.Duration {
			delta := read(counter) - start
			if delta <= 0 {
				return 0
			}
			return time.Duration(float64(delta) * float64(time.Second) / float64(hz))
		}
	}
}
