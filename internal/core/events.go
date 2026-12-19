package core

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"time"
)

var availableInterfaces func() []string

type metadataCache struct {
	ctx                       context.Context
	updated                   time.Time
	interfaces, externalModes map[string]string
}

func (m *manager) snapshot(cache *metadataCache) map[string]any {
	m.Lock()
	rows := map[string]any{}
	for addr, entry := range m.entries {
		row := entry.state.report()
		row["listening"] = entry.listener != nil || entry.packets != nil
		row["supportsUDP"] = true
		row["supportsCompression"] = true
		if m.paused {
			row["summary"] = "转发已关闭"
			row["next"] = ""
			row["spill"] = false
		}
		rows[addr] = row
	}
	endpoints := map[string]string{}
	controls := map[string]int{}
	nodeErrors := map[string]string{}
	for _, p := range m.pools {
		if l := p.client.lease; l != nil {
			endpoints[p.Host], nodeErrors[p.Host], controls[p.Host] = l.status()
		} else {
			endpoints[p.Host] = p.client.endpoints[p.client.current.Load()]
		}
	}
	checks := map[string]observation{}
	for host, v := range m.checks {
		checks[host] = v
	}
	loads := map[string]utilization{}
	for _, p := range m.pools {
		loads[p.Host] = p.usage(time.Now().Unix())
	}
	tests := map[string]bool{}
	errs := map[string]string{}
	for h, v := range m.testing {
		tests[h] = v
	}
	for h, v := range m.speedError {
		errs[h] = v
	}
	if cache.ctx != m.checkContext || time.Since(cache.updated) >= 10*time.Second {
		cache.ctx = m.checkContext
		cache.updated = time.Now()
		interfaces := map[string]string{}
		for _, p := range m.pools {
			interfaces[p.Host] = displayInterface(p.Host, p.Interface)
		}
		for _, r := range m.cfg.Routes {
			for addr, mode := range map[string]string{r.Direct: m.cfg.Interface, r.Alternate: "auto"} {
				if addr != "" {
					h, _, _ := net.SplitHostPort(addr)
					interfaces[addr] = displayInterface(h, mode)
				}
			}
		}
		cache.interfaces = interfaces
		cache.externalModes = m.externalModes()
	}
	body := map[string]any{"forwarding": !m.paused, "autoStart": m.autoStart, "startLabel": m.login.label, "versionTag": configDigest(m.cfg), "interfaces": cache.interfaces, "externalModes": cache.externalModes, "helper": map[string]string{"config": "本机配置", "executable": "本机程序"}, "bandwidth": loads, "testing": tests, "speedError": errs, "checks": checks, "pid": os.Getpid(), "config": m.cfg, "warning": m.warning, "rows": rows, "nodeErrors": nodeErrors, "endpoints": endpoints, "controls": controls, "certificate": m.cert, "uptime": int(time.Since(m.started).Seconds())}

	if m.lan.cfg.Enabled {
		body["lanRuntime"] = map[string]any{"active": m.lan.active != nil, "links": m.lan.linkStatus(), "systemPID": os.Getpid(), "systemPlatform": m.lan.platform, "systemHelper": m.lan.helperReady, "systemActive": m.lan.active != nil && m.lan.active.InterfaceDone() != nil, "systemReady": m.lan.systemReady(), "allowed": len(m.lan.effective.Ports), "error": m.lan.lastError}
	}
	if availableInterfaces != nil {
		body["interfaceOptions"] = availableInterfaces()
	}
	m.Unlock()
	return body
}

// Send completed rows once per subscription, then only the new tail. Reset
// when the previous cursor was evicted, or history was cleared.
func (m *manager) flowFrame(cursor *string) map[string]any {
	m.Lock()
	defer m.Unlock()
	active := make([]flowView, 0, len(m.flows))
	for _, f := range m.flows {
		active = append(active, f.view(false, false))
	}
	start := len(m.history)
	for start > 0 && m.history[start-1].ID != *cursor {
		start--
	}
	reset := start == 0
	if len(m.history) > 0 {
		*cursor = m.history[len(m.history)-1].ID
	} else {
		*cursor = ""
	}
	return map[string]any{"active": active, "closed": append([]flowView{}, m.history[start:]...), "reset": reset}
}

func (m *manager) events(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	var cache metadataCache
	var cursor string
	flows := r.URL.Query().Get("flows") == "1"
	for {
		frame := m.snapshot(&cache)
		if m.agent != nil && r.URL.Query().Get("devices") == "1" {
			frame["devices"] = m.agent.status()
		}
		frame["sampleAt"] = time.Now().UnixMilli()
		if r.URL.Query().Get("mesh") == "1" {
			frame["mesh"] = m.meshStatus()
		}
		if flows {
			frame["connections"] = m.flowFrame(&cursor)
		}
		data, err := json.Marshal(frame)
		if err != nil {
			return
		}
		// Renew the normal HTTP write deadline per frame, including for slow readers.
		rc.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if _, err = w.Write(append(append([]byte("data: "), data...), '\n', '\n')); err != nil {
			return
		}
		if rc.Flush() != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
		}
	}
}

func (m *manager) menuSnapshot() map[string]any {
	m.Lock()
	defer m.Unlock()
	rows := make(map[string]any, len(m.entries))
	for addr, e := range m.entries {
		stats := e.state.stats
		stats.Lock()
		summary, active, _ := e.state.menuStatusLocked()
		if m.paused {
			summary = "转发已关闭"
		}
		rows[addr] = map[string]any{"last": stats.last, "active": active, "summary": summary}
		stats.Unlock()
	}
	return map[string]any{"forwarding": !m.paused, "autoStart": m.autoStart, "pid": os.Getpid(), "warning": m.warning, "rows": rows}
}
