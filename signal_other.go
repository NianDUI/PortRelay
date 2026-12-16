//go:build !linux

package main

func coreSignals() <-chan string { return nil }
