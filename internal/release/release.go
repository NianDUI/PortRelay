package release

import (
	"crypto/ed25519"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
)

const Version = "1.2.16"
const Build = 40
const CoreAPI = 1
const CoreBuild = 40
const CoreVersion = "1.2.16"

var CoreFiles = map[string]string{"darwin-arm64": "core-darwin-arm64", "windows-amd64": "core-windows-amd64.exe", "linux-amd64": "portrelay-linux-amd64", "linux-arm64": "portrelay-linux-arm64"}

const WebAPI = 7

var Platform = runtime.GOOS + "-" + runtime.GOARCH
var Files = map[string]string{"android-arm64": "PortRelay-android-arm64.apk", "darwin-arm64": "PortRelay-macOS-arm64.zip", "windows-amd64": "PortRelay-windows-amd64.zip", "linux-amd64": "portrelay-linux-amd64", "linux-arm64": "portrelay-linux-arm64"}

//go:embed release.pub
var Public []byte

type Artifact struct {
	Size int64
	Hash string
}
type Manifest struct {
	MinApp             map[string]string `json:",omitempty"`
	CoreAPI, CoreBuild int
	CoreVersion        string
	Cores              map[string]Artifact
	Rules              json.RawMessage
	WebAPI             int
	WebVersion         int64
	Web                []byte
	Version            string
	Build              int
	Files              map[string]Artifact
}
type Envelope struct{ Payload, Signature []byte }

var ErrOlderBuild = fmt.Errorf("本机版本高于发布版本")

func Verify(raw []byte) (Manifest, error) {
	m, err := verifiedManifest(raw)
	if err == nil && m.Build < Build {
		return Manifest{}, ErrOlderBuild
	}
	return m, err
}

// BuiltInCovers only classifies saved state. It never authorizes an install.
func BuiltInCovers(raw []byte) bool {
	m, err := verifiedManifest(raw)
	_, ok := m.Cores[Platform]
	return err == nil && ok && m.CoreBuild > 0 && m.CoreBuild <= CoreBuild
}

func verifiedManifest(raw []byte) (Manifest, error) {
	var e Envelope
	var m Manifest
	if json.Unmarshal(raw, &e) != nil || len(Public) != 32 || !ed25519.Verify(Public, e.Payload, e.Signature) || json.Unmarshal(e.Payload, &m) != nil || m.Build < 1 || m.Version == "" || len(m.Files) == 0 {
		return Manifest{}, fmt.Errorf("发布签名或版本无效")
	}
	for k, a := range m.Files {
		if Files[k] == "" || a.Size <= 0 || a.Size > 512<<20 || len(a.Hash) != 64 {
			return Manifest{}, fmt.Errorf("安装包信息无效")
		}
	}
	for k, a := range m.Cores {
		if CoreFiles[k] == "" || a.Size <= 0 || a.Size > 128<<20 || len(a.Hash) != 64 {
			return Manifest{}, fmt.Errorf("核心信息无效")
		}
	}
	return m, nil
}
func Inspect(path string) (Artifact, error) {
	f, e := os.Open(path)
	if e != nil {
		return Artifact{}, e
	}
	defer f.Close()
	h := sha256.New()
	n, e := io.Copy(h, f)
	return Artifact{n, fmt.Sprintf("%x", h.Sum(nil))}, e
}
