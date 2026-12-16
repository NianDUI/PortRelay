package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

// 对外部 TCP 节点，用匹配其地址的本机 VLESS 配置发起应用层下载。
// 辅助进程只能拨临时入口，入口复用真实转发函数，并且只允许这一台中转。
func (m *manager) measureExternal(parent context.Context, p *pool) (float64, error) {
	ctx, cancel := context.WithTimeout(parent, 40*time.Second)
	defer cancel()
	helper := m.helperInfo()
	executable := helper["executable"]
	if _, err := os.Stat(executable); err != nil {
		return 0, fmt.Errorf("配置目录缺少 mihomo 测速程序")
	}
	data, err := os.ReadFile(helper["config"])
	if err != nil {
		return 0, fmt.Errorf("无法读取本机 FlClash 配置")
	}
	var config struct {
		Nodes []map[string]any `yaml:"proxies"`
	}
	if yaml.Unmarshal(data, &config) != nil {
		return 0, fmt.Errorf("FlClash 配置格式不支持")
	}
	var node map[string]any
	for _, n := range config.Nodes {
		if n["server"] == p.Host && fmt.Sprint(n["port"]) == fmt.Sprint(p.Ports[0]) && n["type"] == "vless" {
			node = n
			break
		}
	}
	if node == nil {
		return 0, fmt.Errorf("本机 FlClash 没有匹配该地址的 VLESS 节点")
	}
	entry, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer entry.Close()
	r := &routeState{route: route{Name: p.Route + " · 测速", Listen: entry.Addr().String(), Policy: policy{Direct: "relay", Traffic: "small"}}, stats: &metrics{}, pools: []*pool{p}}
	go func() {
		for {
			conn, e := entry.Accept()
			if e != nil {
				return
			}
			m.Lock()
			session, finish := m.track(ctx, conn, r)
			m.Unlock()
			go func() {
				defer finish()
				defer conn.Close()
				stop := context.AfterFunc(session, func() { conn.Close() })
				defer stop()
				p.client.forward(session, conn, r)
			}()
		}
	}()
	sock, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	addr := sock.Addr().String()
	port := sock.Addr().(*net.TCPAddr).Port
	sock.Close()
	delete(node, "interface-name")
	delete(node, "dialer-proxy")
	node["name"] = "sample"
	node["server"] = "127.0.0.1"
	node["port"] = entry.Addr().(*net.TCPAddr).Port
	dir, err := os.MkdirTemp("", "portrelay-check-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	cfg, err := json.Marshal(map[string]any{"socks-port": port, "allow-lan": false, "tun": map[string]bool{"enable": false}, "proxies": []any{node}, "rules": []string{"MATCH,sample"}})
	if err != nil {
		return 0, err
	}
	if err = os.WriteFile(filepath.Join(dir, "config.yaml"), cfg, 0600); err != nil {
		return 0, err
	}
	cmd := exec.CommandContext(ctx, executable, "-d", dir)
	if err = cmd.Start(); err != nil {
		return 0, err
	}
	defer func() { cancel(); cmd.Wait() }()
	for i := 0; i < 50; i++ {
		c, e := net.DialTimeout("tcp4", addr, 100*time.Millisecond)
		if e == nil {
			c.Close()
			break
		}
		if i == 49 {
			return 0, fmt.Errorf("测速辅助进程启动失败")
		}
		time.Sleep(80 * time.Millisecond)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "socks5", Host: addr}), DisableCompression: true}
	defer transport.CloseIdleConnections()
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://speed.cloudflare.com/__down?bytes=262144", nil)
	elapsed := startMeasurement()
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return 0, fmt.Errorf("测速站返回 %d", resp.StatusCode)
	}
	first := elapsed()
	n, err := io.CopyN(io.Discard, resp.Body, 262144)
	if err != nil {
		return 0, err
	}
	_, bytes := r.stats.snapshot(time.Now().Unix())
	if bytes == 0 {
		return 0, fmt.Errorf("未观察到该节点的转发流量")
	}
	rate := measuredMbps(n, elapsed())
	if rate == 0 {
		return 0, fmt.Errorf("测速时间或数据量不足")
	}

	p.meter.Lock()
	p.meter.firstMS = first.Milliseconds()
	p.meter.Unlock()
	return rate, nil
}

// 仅接受本机文件设置，Web 接口不能指定可执行文件。
func (m *manager) helperInfo() map[string]string {
	dir := filepath.Dir(m.path)
	home, _ := os.UserConfigDir()
	paths := map[string]string{"executable": filepath.Join(dir, "mihomo"), "config": filepath.Join(home, "com.follow.clash", "config.yaml")}
	if data, err := os.ReadFile(filepath.Join(dir, "speed-helper.json")); err == nil {
		var cfg struct {
			Executable string `json:"executable"`
			Config     string `json:"config"`
		}
		if json.Unmarshal(data, &cfg) == nil {
			if filepath.IsAbs(cfg.Executable) {
				paths["executable"] = cfg.Executable
			}
			if filepath.IsAbs(cfg.Config) {
				paths["config"] = cfg.Config
			}
		}
	}
	return paths
}
