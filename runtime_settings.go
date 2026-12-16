package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Device preferences never enter the shared mapping configuration.
func (m *manager) readPause() error {
	_, err := os.Stat(m.path + ".paused")
	if os.IsNotExist(err) {
		return nil
	}
	m.paused = err == nil
	return err
}

func (m *manager) setForwarding(enabled bool) error {
	m.Lock()
	defer m.Unlock()
	if m.paused != enabled {
		return nil
	}
	if err := m.applyRuntime(m.cfg, false, !enabled); err != nil {
		return err
	}
	if !enabled {
		m.disconnect()
		m.sessions, m.disconnect = context.WithCancel(m.ctx)
		notifySupervisor("disconnect")
	} else {
		m.checkLocked()
	}
	return nil
}

type loginItem struct {
	native              string
	path, source, label string
	content             []byte
}

func startupItem(configPath string) loginItem {
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		if native := os.Getenv("PORTRELAY_LOGIN_APP"); filepath.IsAbs(native) && strings.HasSuffix(native, "/PortRelay.app/Contents/MacOS/PortRelay") {
			return loginItem{label: "登录时打开 PortRelay", native: native}
		}
		if home == "" {
			return loginItem{}
		}
		app := filepath.Join(home, "Applications", "PortRelay.app")
		if _, err := os.Stat(app); os.IsNotExist(err) {
			app = "/Applications/PortRelay.app"
		}
		return loginItem{label: "登录时启动 PortRelay", source: filepath.Join(app, "Contents/MacOS/PortRelay"),
			path: filepath.Join(home, "Library/LaunchAgents/local.portrelay.login.plist"),
			content: []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>Label</key><string>local.portrelay.login</string>
<key>ProgramArguments</key><array><string>/usr/bin/open</string><string>-gj</string><string>` + html.EscapeString(app) + `</string><string>--args</string><string>--login</string></array>
<key>RunAtLoad</key><true/>
</dict></plist>`)}
	case "windows":
		appData := os.Getenv("APPDATA")
		if appData == "" {
			return loginItem{}
		}
		programs := filepath.Join(appData, "Microsoft", "Windows", "Start Menu", "Programs")
		source := filepath.Join(filepath.Dir(configPath), "PortRelay-login.lnk")
		if _, err := os.Stat(source); os.IsNotExist(err) {
			source = filepath.Join(programs, "PortRelay.lnk")
		}
		return loginItem{label: "登录时启动 PortRelay", path: filepath.Join(programs, "Startup", "PortRelay.lnk"), source: source}
	case "android":
		return loginItem{label: "开机解锁后启动 PortRelay", path: configPath + ".autostart", content: []byte("1")}
	}
	return loginItem{}
}

func (l loginItem) macStatus(action string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, l.native, "--login-item", action).Output()
	label := strings.TrimSpace(string(out))
	if err != nil || (label != "enabled" && label != "disabled") {
		return false, fmt.Errorf("无法修改系统登录项 %s", label)
	}
	return label == "enabled", nil
}
func (l loginItem) installed() bool {
	if l.native != "" {
		on, _ := l.macStatus("status")
		return on
	}
	_, err := os.Stat(l.path)
	return err == nil
}
func (l loginItem) set(on bool) error {
	if l.native != "" {
		action := "disable"
		if on {
			action = "enable"
		}
		actual, err := l.macStatus(action)
		if err != nil {
			return err
		}
		if actual != on {
			return fmt.Errorf("请检查系统登录项权限")
		}
		return nil
	}
	if l.path == "" {
		return fmt.Errorf("当前平台不支持自启")
	}
	if !on {
		err := os.Remove(l.path)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	data := l.content
	if l.source != "" {
		if _, err := os.Stat(l.source); err != nil {
			return fmt.Errorf("请先安装 PortRelay 应用")
		}
		if len(data) == 0 {
			var err error
			data, err = os.ReadFile(l.source)
			if err != nil {
				return err
			}
		}
	}
	dir := filepath.Dir(l.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".portrelay-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), l.path)
}

func (m *manager) changeRuntime(w http.ResponseWriter, r *http.Request) {
	var req struct{ Forwarding, AutoStart *bool }
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || (req.Forwarding == nil) == (req.AutoStart == nil) {
		http.Error(w, "请选择一项本机设置", 400)
		return
	}
	var err error
	if req.Forwarding != nil {
		err = m.setForwarding(*req.Forwarding)
	} else {
		m.Lock()
		err = m.login.set(*req.AutoStart)
		if err == nil {
			m.autoStart = *req.AutoStart
		}
		m.Unlock()
	}
	if err != nil {
		http.Error(w, err.Error(), 409)
		return
	}
	w.WriteHeader(204)
}
