package core

import (
	"context"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestRuntimeSwitch(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	target, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer target.Close()
	reserve, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	addr := reserve.Addr().String()
	reserve.Close()
	cfg := config{Mode: "client", Web: "127.0.0.1:16380", Policy: policy{Direct: "only", Threshold: 1}, DirectTimeout: "1s", Routes: []route{{Name: "test", Listen: addr, Direct: target.Addr().String()}}}
	m := &manager{path: filepath.Join(dir, "client.json"), ctx: ctx, login: loginItem{path: filepath.Join(dir, "startup"), content: []byte("1")}}
	if err := m.apply(cfg, false); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if l := m.entries[addr].listener; l != nil {
			l.Close()
		}
	}()
	post := func(data string, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", "http://"+cfg.Web+"/api/runtime", strings.NewReader(data))
		r.Header.Set("Origin", "http://"+cfg.Web)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-PortRelay", "save")
		rec := httptest.NewRecorder()
		m.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Fatalf("%s: %d %s", data, rec.Code, rec.Body.String())
		}
	}
	post("{}", 400)
	post(`{"forwarding":false,"autoStart":true}`, 400)
	post(`{"autoStart":true}`, 204)
	if !m.login.installed() {
		t.Fatal("autostart not written")
	}
	post(`{"autoStart":false}`, 204)
	if m.login.installed() {
		t.Fatal("autostart not removed")
	}
	conn, e := net.DialTimeout("tcp", addr, time.Second)
	if e != nil {
		t.Fatal(e)
	}
	defer conn.Close()
	target.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second))
	remote, e := target.Accept()
	if e != nil {
		t.Fatal(e)
	}
	defer remote.Close()
	post(`{"forwarding":false}`, 204)
	conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("session survived")
	} else if n, ok := err.(net.Error); ok && n.Timeout() {
		t.Fatal("session timed out")
	}
	if err := m.apply(cfg, true); err != nil {
		t.Fatal(err)
	}
	row := m.snapshot(&metadataCache{})["rows"].(map[string]any)[addr].(map[string]any)
	if row["listening"] != false || row["summary"] != "转发已关闭" {
		t.Fatalf("wrong paused status: %v", row)
	}
	if m.entries[addr].listener != nil {
		t.Fatal("config reload reactivated listener")
	}
	next := &manager{path: m.path}
	if next.readPause() != nil || !next.paused {
		t.Fatal("lost pause")
	}
	block, e := net.Listen("tcp4", addr)
	if e != nil {
		t.Fatal(e)
	}
	post(`{"forwarding":true}`, 409)
	if !m.paused || m.menuSnapshot()["forwarding"] != false {
		t.Fatal("bind error changed state")
	}
	block.Close()
	post(`{"forwarding":true}`, 204)
	if _, e = os.Stat(m.path + ".paused"); !os.IsNotExist(e) {
		t.Fatal("stale pause")
	}
	c, e := net.DialTimeout("tcp", addr, time.Second)
	if e != nil {
		t.Fatal(e)
	}
	c.Close()
}

func TestMacLoginItem(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip()
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PORTRELAY_LOGIN_APP", "")
	app := filepath.Join(dir, "Applications/PortRelay.app/Contents/MacOS")
	if err := os.MkdirAll(app, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "PortRelay"), nil, 0700); err != nil {
		t.Fatal(err)
	}
	l := startupItem("")
	if !strings.HasPrefix(l.path, dir+"/") {
		t.Fatal("unexpected login path")
	}
	if err := l.set(true); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("plutil", "-lint", l.path).CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	if err := l.set(false); err != nil || l.installed() {
		t.Fatal("login item removal", err)
	}
}
