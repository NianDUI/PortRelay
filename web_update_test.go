package main

import (
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"path/filepath"
	"portrelay/internal/release"
	"testing"
)

func TestSignedWebCache(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	old := release.Public
	release.Public = pub
	defer func() { release.Public = old }()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	html := []byte("<!doctype html><title>new</title>")
	gz.Write(html)
	gz.Close()
	sign := func(api, build int) []byte {
		b, _ := json.Marshal(release.Manifest{Version: release.Version, Build: build, WebAPI: api, WebVersion: 9, Web: buf.Bytes(), Files: map[string]release.Artifact{"android-arm64": {Size: 8, Hash: string(bytes.Repeat([]byte("0"), 64))}}})
		raw, _ := json.Marshal(release.Envelope{Payload: b, Signature: ed25519.Sign(key, b)})
		return raw
	}
	a := syncAgent{dir: t.TempDir()}
	test := func(raw []byte, disabled bool, expected []byte) {
		t.Helper()
		if e := save(filepath.Join(a.dir, "web-cache.json"), webCache{Manifest: raw, Disabled: disabled}); e != nil {
			t.Fatal(e)
		}
		got, _ := a.webPage()
		if !bytes.Equal(got, expected) {
			t.Fatal("unexpected WebView content")
		}
	}
	older := sign(release.WebAPI, release.Build-1)
	test(older, false, page)
	if _, err := release.Verify(older); err != release.ErrOlderBuild {
		t.Fatal("old release not identified")
	}
	older[len(older)-6] ^= 1
	if _, err := release.Verify(older); err == nil || err == release.ErrOlderBuild {
		t.Fatal("bad signature treated as older release")
	}
	good := sign(release.WebAPI, release.Build)
	test(good, false, html)
	test(good, true, page)
	test(sign(release.WebAPI+1, release.Build), false, page)
	good[len(good)-6] ^= 1
	test(good, false, page)
}
