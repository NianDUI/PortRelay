package core

import (
	"net"

	"portrelay/internal/netchoice"
)

func autoInterface(ip net.IP) (string, error) {
	return netchoice.AutoInterface(ip)
}

func configureDialer(d *net.Dialer, name string) error {
	return netchoice.ConfigureDialer(d, name)
}
