//go:build !darwin && !windows && (!android || !cgo)

package main

import (
	"fmt"
	"net"
)

func bindInterface(d *net.Dialer, name string) error {
	return fmt.Errorf("指定 interface 目前仅支持 macOS 和 Windows，请移除 interface 配置")
}

func configureDialer(d *net.Dialer, name string) error {
	if name == "" || name == "auto" || name == "system" {
		return nil
	}
	return bindInterface(d, name)
}
func autoInterface(ip net.IP) (string, error) { return "", nil }
