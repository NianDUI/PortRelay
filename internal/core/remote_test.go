package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestRemoteRequestLifetime(t *testing.T) {
	a := &syncAgent{m: &manager{}, remote: remoteControl{level: "diagnostics"}}
	now := time.Now().Unix()
	req := remoteRequest{Nonce: strings.Repeat("a", 32), Kind: "restart", Until: now + 90}
	a.remoteResponse(&req)
	if a.status().RemotePending == nil {
		t.Fatal("missing local prompt")
	}
	if _, err := a.remoteConfirm(context.Background(), syncAction{Code: req.Nonce}); err != nil {
		t.Fatal(err)
	}
	other := req
	other.Nonce = strings.Repeat("b", 32)
	a.remoteResponse(&other)
	if a.status().RemotePending != nil {
		t.Fatal("local cooldown bypassed")
	}
	a.remote.lastAction -= 31
	a.remoteResponse(&req)
	if a.status().RemotePending != nil {
		t.Fatal("replayed request")
	}
	a.remoteResponse(&other)
	other.Until = now - 1
	v := a.status()
	if v.RemotePending != nil || v.RemoteResult != "请求已过期" {
		t.Fatalf("stale request: %+v", v)
	}
	if _, err := a.remoteConfirm(context.Background(), syncAction{Code: other.Nonce, Allow: true}); err == nil {
		t.Fatal("expired request accepted")
	}
}

func TestRemoteDataScope(t *testing.T) {
	const hidden = "private-address"
	data, err := json.Marshal(summarizeRemote(flowView{Target: hidden, Peer: hidden, Rule: hidden, Decision: hidden, Name: "test"}))
	if err != nil || strings.Contains(string(data), hidden) {
		t.Fatalf("unexpected summary %s", data)
	}
	h := &syncHub{data: registry{Nodes: []syncNode{{}}, Devices: map[string]device{"member": {}}}}
	h.seen = map[string]int64{"member": 100}
	h.receiveStatus("member", &remoteSnapshot{Level: "status"}, 100)
	if _, err = h.remoteOwner(syncReq{ID: "member", Op: "remoteAsk", Kind: "speed"}, 110); err == nil {
		t.Fatal("read only accepted speed test")
	}
	if _, err = h.remoteOwner(syncReq{ID: "member", Op: "remoteView"}, 199); err != nil {
		t.Fatal(err)
	}
	if _, err = h.remoteOwner(syncReq{ID: "member", Op: "remoteView"}, 200); err == nil || !strings.Contains(err.Error(), "100 秒") || len(h.remote) > 0 {
		t.Fatal("expired snapshot retained")
	}
}
