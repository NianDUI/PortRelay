//go:build !linux

package core

func coreSignals() <-chan string { return nil }
