package main

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestStreamHistory(t *testing.T) {
	m := manager{history: []flowView{{ID: "first"}}}
	var cursor string
	check := func(reset bool, n int) {
		t.Helper()
		f := m.flowFrame(&cursor)
		if f["reset"] != reset || len(f["closed"].([]flowView)) != n {
			t.Fatal(f)
		}
	}
	check(true, 1)
	check(false, 0)
	m.history = append(m.history, flowView{ID: "second"})
	check(false, 1)
	m.history = nil
	check(true, 0)
	m.history = []flowView{{ID: "third"}}
	check(true, 1)
}

func TestEvents(t *testing.T) {
	m := manager{cfg: config{Web: "127.0.0.1:16380"}, started: time.Now(), history: []flowView{{ID: "first"}}}
	srv := httptest.NewServer(&m)
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/api/events?flows=1", nil)
	req.Host = m.cfg.Web
	client := srv.Client()
	client.Timeout = 3 * time.Second
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal(res.Status)
	}
	scanner := bufio.NewScanner(res.Body)
	count := 0
	for scanner.Scan() {
		if scanner.Text() == "" {
			continue
		}
		var data struct {
			Sample      int64 `json:"sampleAt"`
			Connections struct {
				Closed []flowView `json:"closed"`
			} `json:"connections"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(scanner.Text(), "data: ")), &data); err != nil {
			t.Fatal(err)
		}
		if data.Sample == 0 || len(data.Connections.Closed) != 1-count {
			t.Fatal(data)
		}
		count++
		if count == 2 {
			return
		}
	}
	t.Fatal("stream ended early", scanner.Err())
}

func TestMenuSummary(t *testing.T) {
	stats := &metrics{}
	r := &routeState{stats: stats}
	m := manager{entries: map[string]mapping{"local": {state: r}}}
	done := stats.begin("direct")
	menu := m.menuSnapshot()
	done()
	row := menu["rows"].(map[string]any)["local"].(map[string]any)
	if len(row) != 3 || row["summary"] != "1 条连接" || row["active"].(map[string]int)["direct"] != 1 {
		t.Fatal(row)
	}
	if _, ok := menu["config"]; ok {
		t.Fatal("unexpected full config")
	}
	if got := m.menuSnapshot()["rows"].(map[string]any)["local"].(map[string]any)["summary"]; got != "空闲" {
		t.Fatal(got)
	}
}
