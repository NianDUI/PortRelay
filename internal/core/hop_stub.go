//go:build (!linux || android) && !hoptest

package core

import (
	"context"
	"crypto/tls"
	"net"
)

func setupHop(context.Context, string, config, *tls.Config, map[string]string, []string) {}
func acceptHop(net.Conn, tls.ConnectionState) bool                                       { return false }
func forwardHop(net.Conn, string) bool                                                   { return false }
