package core

import (
	"net"
	"testing"
)

func TestAutoInterface(t *testing.T) {
	const table = `default 192.168.0.1 UGScg en1
32/3 28.0.0.1 UGSc utun4
128.0/1 28.0.0.1 UGSc utun4
10.55/16 10.21.0.9 UGSc utun5
10.144/16 link#19 UC feth3292
10.55.30/24 10.21.0.9 UGSc utun8`
	for ip, name := range map[string]string{"192.0.2.1": "en1", "192.0.2.2": "en1", "10.144.0.2": "feth3292", "10.55.0.1": "utun5", "10.55.30.2": "utun8"} {
		if got := matchInterface(net.ParseIP(ip), table); got != name {
			t.Errorf("%s: %s", ip, got)
		}
	}
}
