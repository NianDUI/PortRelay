//go:build windows && desktop

package winapp

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"portrelay/internal/desktop"
	"portrelay/web"
)

// Inject only the absent runtime result. Windows must open the URL using the
// real shell handler and execute the management page's JavaScript.
func TestMissingWebViewBrowser(t *testing.T) {
	if os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" || os.Getenv("PORTRELAY_BROWSER_TEST") != "isolated" {
		t.Skip("requires disposable hosted Windows desktop")
	}
	dir := t.TempDir()
	loaded := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(web.Page())
	})
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
		select {
		case loaded <- struct{}{}:
		default:
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	ctl, err := desktop.New(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	runWindow(dir, ctl.URL(), func() (string, error) { return "", nil })
	select {
	case <-loaded:
		t.Log("Default browser loaded PortRelay and requested the live event stream")
	case <-time.After(35 * time.Second):
		t.Fatal("No management page event request from the default browser")
	}
	if _, err := os.Stat(filepath.Join(dir, "WebView2")); !os.IsNotExist(err) {
		t.Fatal("unexpected WebView2 profile")
	}
}
