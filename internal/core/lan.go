package core

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"portrelay/internal/lan"
	"strconv"
)

type localLAN struct {
	cfg       lan.Config
	active    *lan.Network
	lastError string
}

func (m *manager) stopLAN() {
	if m.lan.active != nil {
		m.lan.active.Close()
		m.lan.active = nil
	}
}
func (m *manager) startLAN() error {
	if !m.lan.cfg.Enabled || m.paused || m.lan.active != nil {
		return nil
	}
	_, port, _ := net.SplitHostPort(m.cfg.Web)
	webPort, _ := strconv.Atoi(port)
	for _, rule := range m.lan.cfg.Ports {
		if rule.Share && !rule.UDP && int(rule.Local) == webPort {
			m.lan.lastError = "不能共享 PortRelay 管理端口"
			return errors.New(m.lan.lastError)
		}
	}
	key, e := lan.Key(filepath.Join(filepath.Dir(m.path), "lan.key"))
	if e == nil {
		m.lan.active, e = lan.Start(m.ctx, m.lan.cfg, key)
	}
	if e != nil {
		m.lan.lastError = e.Error()
	} else {
		m.lan.lastError = ""
	}
	return e
}
func (m *manager) lanAPI(w http.ResponseWriter, r *http.Request) {
	m.Lock()
	defer m.Unlock()
	dir := filepath.Dir(m.path)
	k, e := lan.Key(filepath.Join(dir, "lan.key"))
	if e != nil {
		http.Error(w, e.Error(), 500)
		return
	}
	if r.URL.Query().Get("save") == "1" {
		var c lan.Config
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536))
		dec.DisallowUnknownFields()
		if dec.Decode(&c) != nil {
			http.Error(w, "虚拟网络配置格式有误", 400)
			return
		}
		if m.paused && c.Enabled {
			http.Error(w, "请先开启转发", 409)
			return
		}
		old := m.lan.cfg
		m.stopLAN()
		m.lan.cfg = c
		m.lan.lastError = ""
		if e = m.startLAN(); e == nil {
			e = save(filepath.Join(dir, "lan.json"), c)
		}
		if e != nil {
			m.stopLAN()
			m.lan.cfg = old
			m.startLAN()
			http.Error(w, e.Error(), 400)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"config": m.lan.cfg, "active": m.lan.active != nil, "publicKey": lan.Public(k), "error": m.lan.lastError})
}
func (m *manager) loadLAN() {
	b, e := os.ReadFile(filepath.Join(filepath.Dir(m.path), "lan.json"))
	if e == nil {
		if json.Unmarshal(b, &m.lan.cfg) != nil {
			m.lan.cfg = lan.Config{}
			m.lan.lastError = "虚拟网络配置损坏"
		}
	}
}
