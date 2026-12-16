// Package desktop implements the local control protocol used by the Windows tray.
package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type Control struct {
	origin string
	client *http.Client
}

type State struct {
	Forwarding bool
	AutoStart  bool
}

func New(addr string) (*Control, error) {
	host, port, err := net.SplitHostPort(addr)
	n, e := strconv.Atoi(port)
	if err != nil || host != "127.0.0.1" || e != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return nil, fmt.Errorf("桌面管理地址必须为 127.0.0.1 和有效端口")
	}
	return &Control{origin: "http://" + addr, client: &http.Client{
		Timeout:       4 * time.Second,
		Transport:     &http.Transport{IdleConnTimeout: 10 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}
func (c *Control) URL() string { return c.origin + "/" }
func (c *Control) request(action string, data any) (State, error) {
	var state State
	method := http.MethodPost
	if action == "menu" {
		method = http.MethodGet
	}
	b, err := json.Marshal(data)
	if err != nil {
		return state, err
	}
	if method == http.MethodGet {
		b = nil
	}
	req, err := http.NewRequest(method, c.origin+"/api/"+action, bytes.NewReader(b))
	if err != nil {
		return state, err
	}
	if method == http.MethodGet {
		ctx, cancel := context.WithTimeout(req.Context(), 400*time.Millisecond)
		defer cancel()
		req = req.WithContext(ctx)
	}
	req.Header.Set("Origin", c.origin)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-PortRelay", "save")
	res, err := c.client.Do(req)
	if err != nil {
		return state, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return state, fmt.Errorf("%s %s", res.Status, strings.TrimSpace(string(msg)))
	}
	if method == http.MethodGet {
		var body struct{ Forwarding, AutoStart *bool }
		if err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body); err != nil {
			return state, err
		}
		if body.Forwarding == nil || body.AutoStart == nil {
			return state, fmt.Errorf("核心不支持桌面控制")
		}
		state = State{*body.Forwarding, *body.AutoStart}
	}
	return state, nil
}
func (c *Control) Status() (State, error) { return c.request("menu", nil) }
func (c *Control) Set(key string, on bool) error {
	if key != "forwarding" && key != "autoStart" {
		return fmt.Errorf("未知设置")
	}
	_, err := c.request("runtime", map[string]bool{key: on})
	return err
}
func (c *Control) Command(action string) error {
	if action != "disconnect" && action != "restart" {
		return fmt.Errorf("未知操作")
	}
	_, err := c.request(action, struct{}{})
	return err
}
