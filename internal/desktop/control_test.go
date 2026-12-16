package desktop

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLocalOnly(t *testing.T) {
	for _, addr := range []string{"localhost:80", "127.0.0.1:1/path", "0.0.0.0:80", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:80@evil", "[::1]:443"} {
		if _, err := New(addr); err == nil {
			t.Fatal(addr)
		}
	}
}
func TestTray(t *testing.T) {
	h := http.NewServeMux()
	h.HandleFunc("GET /api/menu", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"forwarding":true,"autoStart":false}`)) })
	h.HandleFunc("POST /api/runtime", func(w http.ResponseWriter, r *http.Request) {
		var v map[string]bool
		if r.Header.Get("Origin") != "http://"+r.Host || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("X-PortRelay") != "save" || json.NewDecoder(r.Body).Decode(&v) != nil || !v["autoStart"] || len(v) != 1 {
			t.Error("invalid request")
		}
		w.WriteHeader(204)
	})
	h.HandleFunc("POST /api/restart", func(w http.ResponseWriter, r *http.Request) { http.Error(w, "配置错误", 409) })
	h.HandleFunc("POST /api/disconnect", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/api/menu", 302) })
	srv := httptest.NewServer(h)
	defer srv.Close()
	c, err := New(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.Status()
	if err != nil || !s.Forwarding || s.AutoStart {
		t.Fatal(s, err)
	}
	if err = c.Set("autoStart", true); err != nil {
		t.Fatal(err)
	}
	if err = c.Command("restart"); err == nil || !strings.Contains(err.Error(), "配置错误") {
		t.Fatal(err)
	}
	if c.Command("disconnect") == nil || c.Command("bad") == nil || c.Set("invalid", true) == nil {
		t.Fatal("unexpected success")
	}
}
