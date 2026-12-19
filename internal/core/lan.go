package core

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"portrelay/internal/lan"
	"strconv"
	"time"
)

type localLAN struct {
	platform    string
	helperReady bool
	links       map[string]*lanLink
	cancel      context.CancelFunc
	policy      *lanPolicy
	expiry      *time.Timer
	until       time.Time
	publicKey   string
	effective   lan.Config
	cfg         lan.Config
	active      *lan.Network
	lastError   string
}

func (m *manager) stopLAN() {
	m.lan.stopLinks()
	if m.lan.active != nil {
		m.lan.active.Close()
		m.lan.active = nil
		m.lan.effective = lan.Config{}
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
		cfg := m.lan.cfg
		m.lan.publicKey = lan.Public(key)
		if cfg.Managed {
			if !time.Now().Before(m.lan.until) {
				m.lan.policy = nil
			}
			cfg, m.lan.lastError = m.lan.policy.filter(cfg, m.lan.publicKey)
			if m.lan.lastError != "" {
				return nil
			}
		}
		effective := cfg
		if cfg.Assist {
			if !cfg.Managed {
				return errors.New("自动互联需要受管模式")
			}
			cfg, e = m.linkConfig(cfg)
		}
		if e == nil {
			m.lan.active, e = lan.Start(m.ctx, cfg, key)
		}
		if e == nil {
			m.lan.effective = effective
			if len(m.lan.links) > 0 {
				ctx, cancel := context.WithCancel(m.ctx)
				m.lan.cancel = cancel
				for _, l := range m.lan.links {
					go l.run(ctx)
				}
			}
		}
	}
	if e != nil {
		m.lan.stopLinks()
		m.lan.lastError = e.Error()
	} else {
		m.lan.lastError = ""
	}
	return e
}
func (m *manager) lanAPI(w http.ResponseWriter, r *http.Request) {
	m.Lock()
	defer m.Unlock()
	if r.URL.Query().Get("detach") == "1" {
		if (m.lan.platform != "darwin" && m.lan.platform != "windows") || r.URL.Query().Get("save") != "" {
			http.Error(w, "此平台不支持此操作", 400)
			return
		}
		if m.lan.active != nil {
			m.lan.active.DetachInterface()
		}
	}
	dir := filepath.Dir(m.path)
	k, e := lan.Key(filepath.Join(dir, "lan.key"))
	if e != nil {
		http.Error(w, e.Error(), 500)
		return
	}
	if r.URL.Query().Get("save") == "1" {
		var input struct {
			lan.Config
			Managed *bool
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536))
		dec.DisallowUnknownFields()
		if dec.Decode(&input) != nil {
			http.Error(w, "虚拟网络配置格式有误", 400)
			return
		}
		if m.lan.cfg.Managed && input.Managed == nil {
			http.Error(w, "请更新管理页面后再修改受管网络", 409)
			return
		}
		c := input.Config
		c.Managed = input.Managed != nil && *input.Managed
		if c.Assist && !c.Managed {
			http.Error(w, "自动互联需要受管模式", 400)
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
			// Older clients ignore unknown fields. Never expose managed
			// listeners as an unguarded legacy configuration on downgrade.
			if c.Managed {
				e = save(filepath.Join(dir, "lan.json"), managedFile{ManagedConfig: &c})
			} else {
				e = save(filepath.Join(dir, "lan.json"), c)
			}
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
	json.NewEncoder(w).Encode(map[string]any{"config": m.lan.cfg, "active": m.lan.active != nil, "systemPID": os.Getpid(), "systemPlatform": m.lan.platform, "systemHelper": m.lan.helperReady, "systemActive": m.lan.active != nil && m.lan.active.InterfaceDone() != nil, "systemReady": m.lan.systemReady(), "allowed": len(m.lan.effective.Ports), "links": m.lan.linkStatus(), "publicKey": lan.Public(k), "error": m.lan.lastError})
}

type managedFile struct{ ManagedConfig *lan.Config }

func (m *manager) loadLAN() {
	b, e := os.ReadFile(filepath.Join(filepath.Dir(m.path), "lan.json"))
	if e == nil {
		var f managedFile
		if json.Unmarshal(b, &f) == nil && f.ManagedConfig != nil {
			m.lan.cfg = *f.ManagedConfig
			m.lan.cfg.Managed = true
		} else if json.Unmarshal(b, &m.lan.cfg) != nil {
			m.lan.cfg = lan.Config{}
			m.lan.lastError = "虚拟网络配置损坏"
		}
	}
}

func (l *localLAN) systemReady() bool {
	if l.active == nil || !l.effective.Managed || !time.Now().Before(l.until) {
		return false
	}
	for _, r := range l.effective.Ports {
		if !r.Share {
			return true
		}
	}
	return false
}
