package core

import (
	"context"
	"crypto/tls"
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

type speedSettings struct {
	Executable string            `json:"executable"`
	Config     string            `json:"config"`
	HTTPS      map[string]string `json:"https"`
}

func (m *manager) speedSettings() (speedSettings, error) {
	dir := filepath.Dir(m.path)
	var cfg speedSettings
	data, err := os.ReadFile(filepath.Join(dir, "speed-helper.json"))
	if err != nil && !os.IsNotExist(err) || err == nil && json.Unmarshal(data, &cfg) != nil {
		return speedSettings{}, fmt.Errorf("无法读取 speed-helper.json，请检查文件和格式")
	}
	if !filepath.IsAbs(cfg.Executable) {
		cfg.Executable = filepath.Join(dir, "mihomo")
	}
	if !filepath.IsAbs(cfg.Config) {
		home, _ := os.UserConfigDir()
		cfg.Config = filepath.Join(home, "com.follow.clash", "config.yaml")
	}
	return cfg, nil
}

func (m *manager) externalModes() map[string]string {
	modes := map[string]string{}
	cfg, err := m.speedSettings()
	for _, p := range m.pools {
		if p.Type != "tcp" {
			continue
		}
		_, native := cfg.HTTPS[p.client.endpoints[0]]
		switch {
		case err != nil:
			modes[p.Host] = "invalid"
		case native:
			modes[p.Host] = "https"
		default:
			modes[p.Host] = "vless"
		}
	}
	return modes
}

func (m *manager) measureExternal(parent context.Context, p *pool, mode string) (measurement, error) {
	ctx, cancel := context.WithTimeout(parent, 40*time.Second)
	defer cancel()
	cfg, err := m.speedSettings()
	if err != nil {
		return measurement{}, err
	}
	target, native := cfg.HTTPS[p.client.endpoints[0]]
	if mode == "" {
		mode = "vless"
	} // Older clients only confirmed VLESS tests.
	if (native && mode != "https") || (!native && mode != "vless") {
		return measurement{}, fmt.Errorf("测速方式已变化，请刷新后重新确认")
	}
	if native {
		return p.measureHTTPS(ctx, target, nil)
	}
	return m.measureVLESS(ctx, p, cfg)
}

// The URL provides TLS identity and HTTP Host only. Always use the selected
// relay's fixed endpoint and interface, with no proxy or redirect fallback.
func (p *pool) measureHTTPS(ctx context.Context, target string, tlsConfig *tls.Config) (measurement, error) {
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return measurement{}, fmt.Errorf("请在 speed-helper.json 中指定有效的 HTTPS 下载地址")
	}
	tr := &http.Transport{TLSClientConfig: tlsConfig, DisableCompression: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return p.client.dialer.DialContext(ctx, "tcp", p.client.endpoints[0])
	}}
	return downloadSample(ctx, tr, target, "https")
}

// 临时入口复用真实转发函数，并且只允许这一台中转。
func (m *manager) measureVLESS(parent context.Context, p *pool, helper speedSettings) (measurement, error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	executable := helper.Executable
	if _, err := os.Stat(executable); err != nil {
		return measurement{}, fmt.Errorf("配置目录缺少 mihomo 测速程序")
	}
	data, err := os.ReadFile(helper.Config)
	if err != nil {
		return measurement{}, fmt.Errorf("无法读取本机 FlClash 配置")
	}
	var config struct {
		Nodes []map[string]any `yaml:"proxies"`
	}
	if yaml.Unmarshal(data, &config) != nil {
		return measurement{}, fmt.Errorf("FlClash 配置格式不支持")
	}
	var node map[string]any
	for _, n := range config.Nodes {
		if n["server"] == p.Host && fmt.Sprint(n["port"]) == fmt.Sprint(p.Ports[0]) && n["type"] == "vless" {
			node = n
			break
		}
	}
	if node == nil {
		return measurement{}, fmt.Errorf("本机 FlClash 没有匹配该地址的 VLESS 节点")
	}
	entry, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return measurement{}, err
	}
	defer entry.Close()
	// Keep synthetic downloads out of the passive traffic window.
	probe := &pool{relay: p.relay, client: p.client, meter: &capacity{}}
	r := &routeState{route: route{Name: p.Route + " · 测速", Listen: entry.Addr().String(), Policy: policy{Direct: "relay", Traffic: "small"}}, stats: &metrics{}, pools: []*pool{probe}}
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
		return measurement{}, err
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
		return measurement{}, err
	}
	defer os.RemoveAll(dir)
	cfg, err := json.Marshal(map[string]any{"socks-port": port, "allow-lan": false, "tun": map[string]bool{"enable": false}, "proxies": []any{node}, "rules": []string{"MATCH,sample"}})
	if err != nil {
		return measurement{}, err
	}
	if err = os.WriteFile(filepath.Join(dir, "config.yaml"), cfg, 0600); err != nil {
		return measurement{}, err
	}
	cmd := exec.CommandContext(ctx, executable, "-d", dir)
	if err = cmd.Start(); err != nil {
		return measurement{}, err
	}
	defer func() { cancel(); cmd.Wait() }()
	for i := 0; i < 50; i++ {
		c, e := net.DialTimeout("tcp4", addr, 100*time.Millisecond)
		if e == nil {
			c.Close()
			break
		}
		if i == 49 {
			return measurement{}, fmt.Errorf("测速辅助进程启动失败")
		}
		time.Sleep(80 * time.Millisecond)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "socks5", Host: addr}), DisableCompression: true}
	sample, err := downloadSample(ctx, transport, "https://speed.cloudflare.com/__down?bytes=262144", "vless")
	if err != nil {
		return measurement{}, err
	}
	_, bytes := r.stats.snapshot(time.Now().Unix())
	if bytes == 0 {
		return measurement{}, fmt.Errorf("未观察到该节点的转发流量")
	}
	return sample, nil
}

func downloadSample(ctx context.Context, transport *http.Transport, target, method string) (measurement, error) {
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return measurement{}, fmt.Errorf("测速地址无效")
	}
	elapsed := startMeasurement()
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return measurement{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return measurement{}, fmt.Errorf("测速站返回 %d", resp.StatusCode)
	}
	first := elapsed()
	if resp.Header.Get("Content-Encoding") != "" && resp.Header.Get("Content-Encoding") != "identity" {
		return measurement{}, fmt.Errorf("测速需要未压缩的响应")
	}

	n, err := io.CopyN(io.Discard, resp.Body, 262144)
	if err != nil {
		return measurement{}, fmt.Errorf("未能完整下载 256 KiB: %w", err)
	}
	rate := measuredMbps(n, elapsed())
	if rate == 0 {
		return measurement{}, fmt.Errorf("测速时间或数据量不足")
	}

	return measurement{Mbps: rate, FirstMS: first.Milliseconds(), Method: method}, nil
}
