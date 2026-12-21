package main

import (
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"portrelay/internal/release"
	"portrelay/web"
	"strings"
	"time"
)

func check(e error) {
	if e != nil {
		log.Fatal(e)
	}
}
func main() {
	if len(os.Args) != 2 {
		log.Fatal("init | sign | web | core | verify | verify-github")
	}
	home, e := os.UserHomeDir()
	check(e)
	key := filepath.Join(home, ".config/PortRelayRelease/signing.key")
	const file = "dist/release.json"
	switch os.Args[1] {
	case "init":
		if len(release.Public) != 0 {
			log.Fatal("已有公钥")
		}
		pub, priv, e := ed25519.GenerateKey(rand.Reader)
		check(e)
		check(os.MkdirAll(filepath.Dir(key), 0700))
		f, e := os.OpenFile(key, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		check(e)
		_, e = f.Write(priv)
		check(e)
		check(f.Close())
		check(os.WriteFile("internal/release/release.pub", pub, 0644))
		return
	case "sign", "web", "core":
		k, e := os.ReadFile(key)
		check(e)
		if len(k) != 64 || !ed25519.PrivateKey(k).Public().(ed25519.PublicKey).Equal(ed25519.PublicKey(release.Public)) {
			log.Fatal("签名密钥不匹配")
		}
		m := release.Manifest{CoreAPI: release.CoreAPI, CoreBuild: release.CoreBuild, CoreVersion: release.CoreVersion, Cores: map[string]release.Artifact{}, Version: release.Version, Build: release.Build, Files: map[string]release.Artifact{}}
		m.Rules, e = os.ReadFile("internal/core/strategy.json")
		check(e)
		for p, f := range release.CoreFiles {
			a, e := release.Inspect(filepath.Join("dist", f))
			check(e)
			m.Cores[p] = a
		}
		for p, f := range release.Files {
			a, e := release.Inspect(filepath.Join("dist", f))
			check(e)
			m.Files[p] = a
		}
		if os.Args[1] == "sign" {
			native, err := exec.Command("python3", "scripts/native-versions.py").Output()
			check(err)
			check(json.Unmarshal(native, &m.MinApp))
			for _, platform := range []string{"darwin-arm64", "windows-amd64", "android-arm64"} {
				if m.MinApp[platform] == "" {
					log.Fatal("缺少原生版本信息 ", platform)
				}
			}
		} else {
			previous, e := os.ReadFile(file)
			check(e)
			old, e := release.Verify(previous)
			check(e)
			m.MinApp = old.MinApp
			if old.Build != m.Build || old.Version != m.Version {
				log.Fatal("核心版本变更，需要完整发布")
			}
			if os.Args[1] == "web" {
				if old.CoreBuild != m.CoreBuild {
					log.Fatal("请先发布核心")
				}
				for p, a := range m.Cores {
					if old.Cores[p] != a {
						log.Fatal("核心文件已更改")
					}
				}
			} else if m.CoreBuild <= old.CoreBuild {
				log.Fatal("请提升 CoreBuild")
			}
			for p, a := range m.Files {
				if os.Args[1] == "core" && strings.HasPrefix(p, "linux-") {
					continue
				}
				if old.Files[p] != a {
					log.Fatal("原安装包已更改")
				}
			}
		}
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		content := web.Page()
		if len(m.MinApp) > 0 {
			floors, err := json.Marshal(m.MinApp)
			check(err)
			content = bytes.ReplaceAll(content, []byte("/*NATIVE_MINIMUM*/{}"), floors)
		}
		_, e = gz.Write(content)
		check(e)
		check(gz.Close())
		m.Web = buf.Bytes()
		m.WebAPI = release.WebAPI
		m.WebVersion = time.Now().UnixMilli()
		b, e := json.Marshal(m)
		check(e)
		raw, e := json.Marshal(release.Envelope{Payload: b, Signature: ed25519.Sign(k, b)})
		check(e)
		check(os.WriteFile(file, raw, 0644))
	case "verify", "verify-github":
	default:
		log.Fatal("init | sign | web | core | verify | verify-github")
	}
	raw, e := os.ReadFile(file)
	check(e)
	m, e := release.Verify(raw)
	check(e)
	for p, f := range release.Files {
		a, e := release.Inspect(filepath.Join("dist", f))
		check(e)
		if a != m.Files[p] {
			log.Fatal("文件校验失败 ", p)
		}
	}
	for p, f := range release.CoreFiles {
		a, e := release.Inspect(filepath.Join("dist", f))
		check(e)
		if a != m.Cores[p] {
			log.Fatal("核心校验失败 ", p)
		}
	}
	if os.Args[1] == "verify-github" {
		if m.Version != release.Version || m.Build != release.Build || m.CoreVersion != release.CoreVersion || m.CoreBuild != release.CoreBuild {
			log.Fatal("签名清单与当前源码的应用或核心版本不一致")
		}
		fmt.Println(m.Version, m.Build, m.CoreVersion, m.CoreBuild)
		return
	}
	fmt.Println("已验证应用", m.Version, "核心", m.CoreVersion, len(m.Cores), "个平台")
}
