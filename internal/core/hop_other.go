//go:build !linux && hoptest

package core

import (
	"net"
	"time"
)

func tcpSample(_ net.Conn, delay time.Duration) (float64, time.Duration) { return 0, delay }
