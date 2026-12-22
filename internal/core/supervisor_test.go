package core

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"portrelay/internal/release"
	"strings"
	"testing"
)

func TestBuiltinAdoption(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	original := release.Public
	release.Public = pub
	defer func() { release.Public = original }()
	sign := func(build, core int) []byte {
		a := release.Artifact{Size: 1, Hash: strings.Repeat("0", 64)}
		b, _ := json.Marshal(release.Manifest{Version: "1.0.0", Build: build, CoreBuild: core, Files: map[string]release.Artifact{"android-arm64": a}, Cores: map[string]release.Artifact{release.Platform: a}})
		raw, _ := json.Marshal(release.Envelope{Payload: b, Signature: ed25519.Sign(key, b)})
		return raw
	}
	older := sign(release.Build-1, release.CoreBuild)
	if _, err := release.Verify(older); err != release.ErrOlderBuild {
		t.Fatal("old package accepted")
	}
	for _, raw := range [][]byte{older, sign(release.Build, release.CoreBuild), sign(release.Build-1, release.CoreBuild-1)} {
		r := coreRecord{Active: raw, Previous: older, Max: release.CoreBuild + 1}
		if !r.adoptBuiltin() || len(r.Active)+len(r.Previous) != 0 || r.Max != release.CoreBuild+1 || r.adoptBuiltin() || strings.Contains(r.Status, "失败") {
			t.Fatal("incorrect migration")
		}
	}
	older[len(older)-6] ^= 1
	for _, raw := range [][]byte{nil, older, sign(release.Build, release.CoreBuild+1)} {
		r := coreRecord{Active: raw}
		if r.adoptBuiltin() {
			t.Fatal("incorrectly suppressed verification")
		}
	}
}

func TestPreviousBuiltinFailure(t *testing.T) {
	r := coreRecord{Max: release.CoreBuild, Status: "启动失败，已恢复内置核心"}
	if r.adoptBuiltin() {
		t.Fatal("current failure hidden")
	}
	r.Max--
	if !r.adoptBuiltin() || strings.Contains(r.Status, "失败") {
		t.Fatal("obsolete failure remained")
	}
}
