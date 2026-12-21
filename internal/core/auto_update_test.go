package core

import (
	"portrelay/internal/release"
	"testing"
)

func TestInstallPolicy(t *testing.T) {
	m := release.Manifest{Version: "1.2.13", CoreAPI: release.CoreAPI, MinApp: map[string]string{"darwin-arm64": "1.2.10", "windows-amd64": "1.2.12"}}
	for _, tc := range []struct {
		platform, shell string
		managed, want   bool
	}{
		{"darwin-arm64", "1.2.10", true, false},
		{"darwin-arm64", "1.2.9", true, true},
		{"darwin-arm64", "1.2.12", false, true},
		{"windows-amd64", "1.2.10", true, true},
		{"windows-amd64", "1.2.12", true, false},
		{"android-arm64", "1.2.12", false, true},
		{"android-arm64", "1.2.13", false, false},
	} {
		if got := installRequired(m, tc.platform, tc.shell, tc.managed); got != tc.want {
			t.Errorf("%+v got %t", tc, got)
		}
	}
	m.CoreAPI++
	if !installRequired(m, "darwin-arm64", "1.2.12", true) {
		t.Fatal("incompatible API")
	}
}

func TestAutoCoreIdle(t *testing.T) {
	a := newSyncAgent(&manager{path: t.TempDir() + "/client.json"})
	a.view.Enabled = true
	if a.idleForCore() {
		t.Fatal("enabled without consent")
	}
	a.autoCore = true
	if !a.idleForCore() {
		t.Fatal("idle blocked")
	}
	a.m.flows = map[string]*flow{"test": {}}
	if a.idleForCore() {
		t.Fatal("active flow")
	}
	delete(a.m.flows, "test")
	a.pause = true
	if a.idleForCore() {
		t.Fatal("sync paused")
	}
	a.pause = false
	a.view.Pending = true
	if a.idleForCore() {
		t.Fatal("unapproved")
	}
}
