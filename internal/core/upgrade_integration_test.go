package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"portrelay/internal/release"
	"testing"
	"time"
)

// Set PORTRELAY_UPGRADE_FIXTURE to a directory with trusted old and current
// executables, release.json and the corresponding signed platform core.
func TestSignedUpgradeIntegration(t *testing.T) {
	root := os.Getenv("PORTRELAY_UPGRADE_FIXTURE")
	if root == "" {
		t.Skip("no local upgrade fixture")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := filepath.Abs(root)
	must(err)
	suffix := filepath.Ext(release.CoreFiles[release.Platform])
	old, current := filepath.Join(root, "old"+suffix), filepath.Join(root, "current"+suffix)
	hub, client := t.TempDir(), t.TempDir()
	copyFile := func(src, dst string) {
		data, e := os.ReadFile(src)
		must(e)
		must(os.WriteFile(dst, data, 0600))
	}
	initCmd := exec.Command(current, "init")
	initCmd.Dir = hub
	initCmd.Stderr = os.Stderr
	must(initCmd.Run())
	must(os.Mkdir(filepath.Join(client, "keys"), 0700))
	for _, name := range []string{"client.key", "client.crt", "server.crt"} {
		copyFile(filepath.Join(hub, "keys", name), filepath.Join(client, "keys", name))
	}
	copyFile(filepath.Join(hub, "keys/server.crt"), filepath.Join(client, "keys/127.0.0.1.crt"))
	dir := filepath.Join(hub, "state/releases")
	must(os.MkdirAll(dir, 0700))
	for _, name := range []string{"release.json", release.CoreFiles[release.Platform]} {
		copyFile(filepath.Join(root, name), filepath.Join(dir, name))
	}
	listen := func() net.Listener { l, e := net.Listen("tcp4", "127.0.0.1:0"); must(e); return l }
	echo := listen()
	defer echo.Close()
	go func() {
		for {
			c, e := echo.Accept()
			if e != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	web, local, control := listen(), listen(), listen()
	host := web.Addr().String()
	addr := local.Addr().String()
	port := control.Addr().(*net.TCPAddr).Port
	cfg := func(folder, body string) {
		must(os.WriteFile(filepath.Join(folder, "fixture.json"), []byte(body), 0600))
	}
	cfg(hub, fmt.Sprintf(`{"mode":"server","host":"127.0.0.1","control":%d,"ports":[28000,28030],"routes":[{"name":"echo","target":%q}]}`, port, echo.Addr().String()))
	cfg(client, fmt.Sprintf(`{"mode":"client","interface":"system","web":%q,"topologyMinutes":-1,"speedHours":-1,"routes":[{"name":"echo","listen":%q}],"relays":[{"host":"127.0.0.1","control":%d,"ports":[28000,28030]}]}`, host, addr, port))
	start := func(bin, folder string) {
		cmd := exec.Command(bin, "fixture.json")
		cmd.Dir = folder
		cmd.Stderr = os.Stderr
		must(cmd.Start())
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait(); time.Sleep(400 * time.Millisecond) })
	}
	control.Close()
	start(current, hub)
	web.Close()
	local.Close()
	start(old, client)
	httpc := http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	origin := "http://" + host
	api := func(action string) (map[string]any, error) {
		method, path := "GET", "/api/menu"
		if action != "" {
			method, path = "POST", "/api/sync"
		}
		body, _ := json.Marshal(map[string]string{"Action": action, "Host": "127.0.0.1", "Name": "integration"})
		req, e := http.NewRequest(method, origin+path, bytes.NewReader(body))
		if e != nil {
			return nil, e
		}
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-PortRelay", "save")
		res, e := httpc.Do(req)
		if e != nil {
			return nil, e
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			b, _ := io.ReadAll(io.LimitReader(res.Body, 256))
			return nil, fmt.Errorf("%s: %s", action, b)
		}
		var v map[string]any
		e = json.NewDecoder(res.Body).Decode(&v)
		return v, e
	}
	wait := func(last any) any {
		end := time.Now().Add(25 * time.Second)
		for time.Now().Before(end) {
			if v, e := api(""); e == nil && v["pid"] != nil && v["pid"] != last {
				return v["pid"]
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("worker not ready")
		return nil
	}
	pid := wait(nil)
	call := func(action string) map[string]any { t.Helper(); v, e := api(action); must(e); return v }
	call("setup")
	before := call("checkUpdate")["core"]
	ping := func(c net.Conn) {
		must(c.SetDeadline(time.Now().Add(6 * time.Second)))
		_, e := c.Write([]byte("test"))
		must(e)
		var b [4]byte
		_, e = io.ReadFull(c, b[:])
		must(e)
		if string(b[:]) != "test" {
			t.Fatal("corrupt echo")
		}
	}
	connect := func() net.Conn {
		c, e := net.DialTimeout("tcp4", addr, 4*time.Second)
		must(e)
		t.Cleanup(func() { c.Close() })
		ping(c)
		return c
	}
	a := connect()
	if call("upgradeCore")["switch"] != "yes" {
		t.Fatal("newer core required")
	}
	pid = wait(pid)
	ping(a)
	b := connect()
	updated := call("checkUpdate")
	after := updated["core"]
	if before != after && updated["available"] != "yes" {
		t.Fatal("core upgrade hid the older desktop shell")
	}
	if after == before || after == nil {
		t.Fatal("not upgraded")
	}
	call("rollbackCore")
	wait(pid)
	ping(a)
	ping(b)
	connect()
	if call("checkUpdate")["core"] != before {
		t.Fatal("rollback failed")
	}
	t.Logf("%v -> %v -> %v, both sessions survived", before, after, before)
}
