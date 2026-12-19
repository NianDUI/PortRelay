package core

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Use the normal authenticated probe and only existing registry members.
// The test never writes a profile or grants a new replica access.
func TestMeshLive(t *testing.T) {
	path, listen, selection := os.Getenv("PORTRELAY_LIVE_CONFIG"), os.Getenv("PORTRELAY_LIVE_LISTEN"), os.Getenv("PORTRELAY_LIVE_RELAYS")
	if path == "" || listen == "" || selection == "" {
		t.Skip("requires client config, mapping and registered relay list")
	}
	hosts := strings.Split(selection, ",")
	if len(hosts) < 3 || len(hosts) > 4 {
		t.Fatal("select three or four distinct registered relays")
	}
	cfg, err := load(path)
	if err != nil {
		t.Fatal(err)
	}
	var q meshRequest
	for _, r := range cfg.Routes {
		if r.Listen == listen && r.tcp() && !r.Disabled {
			q.Route = r.key()
		}
	}
	if cfg.Mode != "client" || q.Route == "" {
		t.Fatal("enabled TCP mapping required")
	}
	q.Probe = true
	q.maxHops = len(hosts)
	dir := filepath.Dir(path)
	raw, err := os.ReadFile(filepath.Join(dir, "sync-local.json"))
	if err != nil {
		t.Fatal(err)
	}
	var local localSync
	if json.Unmarshal(raw, &local) != nil || local.Pending || local.Version == 0 {
		t.Fatal("active sync registry required")
	}
	tc, err := identity(dir, "client")
	if err != nil {
		t.Fatal(err)
	}
	c := client{cfg: tc, dialer: net.Dialer{Timeout: timeout}}
	seen := map[string]bool{}
	for i, h := range hosts {
		pin := readNodeCert(dir, h, tc.RootCAs)
		if len(pin) == 0 || seen[fingerprint(pin)] {
			t.Fatalf("missing or duplicate identity at hop %d", i+1)
		}
		seen[fingerprint(pin)] = true
		found := false
		for _, r := range cfg.Relays {
			if r.Host != h || r.Disabled || r.Control == 0 || r.Type == "tcp" {
				continue
			}
			for _, n := range local.Nodes {
				if n.Host == h && n.Control == r.Control && n.ControlBackup == r.ControlBackup && bytes.Equal(n.Cert, pin) {
					found = true
					break
				}
			}
			if !found {
				break
			}
			if i == 0 {
				q.entryPin = pin
				c.endpoints = []string{net.JoinHostPort(h, strconv.Itoa(r.Control))}
				c.probeBackup = r.ControlBackup
				if err = configureDialer(&c.dialer, r.Interface); err != nil {
					t.Fatal(err)
				}
			} else {
				q.Exits = append(q.Exits, candidate{Host: h, Port: r.Control, ControlBackup: r.ControlBackup, Ports: r.Ports, Cert: pin})
			}
			break
		}
		if !found {
			t.Fatalf("hop %d not enabled or registry differs from configured identity or ports", i+1)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	conn, reply, err := c.connectMesh(ctx, 0, q)
	if conn != nil {
		conn.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	ok := false
	for _, p := range reply.Paths {
		hops := 1
		if p.Via != "" {
			hops += len(strings.Split(p.Via, chainSep))
		}
		speed := 0.0
		if p.Error == "" && p.At > 0 && !p.SpeedIncomplete && p.SpeedAt == p.At {
			speed = p.Mbps
		}
		t.Logf("%d hops via %q: %.1f ms, %.2f Mbps, %s", hops, p.Via, p.MS, speed, p.Error)
		if f := p.SpeedFailure; p.Error == "" && p.SpeedIncomplete && f != nil {
			t.Logf("incomplete: %s (%d/%d bytes in %d ms)", f.Reason, f.Bytes, f.Expected, f.MS)
		}
		if hops == len(hosts) && p.Error == "" && p.PeerPort > 0 && speed > 0 {
			ok = true
		}
	}
	if !ok {
		t.Fatalf("no successful %d-hop data probe", len(hosts))
	}
}
