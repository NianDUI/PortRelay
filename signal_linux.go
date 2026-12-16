package main

import (
	"os"
	"os/signal"
	"syscall"
)

func coreSignals() <-chan string {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGUSR1, syscall.SIGUSR2)
	out := make(chan string, 1)
	go func() {
		for s := range ch {
			if s == syscall.SIGUSR1 {
				out <- "upgrade"
			} else {
				out <- "rollback"
			}
		}
	}()
	return out
}
