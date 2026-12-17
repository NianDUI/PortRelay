package core

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"portrelay/internal/release"
	"strings"
	"sync"
	"time"
)

const blockSize = 512 << 10

var buildLabel = release.Platform + " " + release.CoreVersion

func releaseReply(dir string, q syncReq) syncResp {
	out := syncResp{BuildLabel: buildLabel}
	raw, e := os.ReadFile(filepath.Join(dir, "release.json"))
	if e != nil {
		return out
	}
	if q.Op == "build" {
		out.Manifest = raw
		return out
	}
	m, e := release.Verify(raw)
	a, ok := m.Files[q.Platform]
	name := release.Files[q.Platform]
	if platform, core := strings.CutPrefix(q.Platform, "core/"); core {
		a, ok = m.Cores[platform]
		name = release.CoreFiles[platform]
	}
	if e != nil || !ok || q.Offset < 0 || q.Offset >= a.Size || a.Hash != q.Hash {
		return syncResp{Error: "安装包信息已变化，请重新检查"}
	}
	f, e := os.Open(filepath.Join(dir, name))
	if e != nil {
		return syncResp{Error: "未找到安装包"}
	}
	defer f.Close()
	out.Block = make([]byte, min(blockSize, a.Size-q.Offset))
	if _, e = f.ReadAt(out.Block, q.Offset); e != nil {
		return syncResp{Error: "读取安装包失败"}
	}
	return out
}
func (a *syncAgent) update(ctx context.Context, action string) (map[string]string, error) {
	a.updateMu.Lock()
	defer a.updateMu.Unlock()
	download := action == "getUpdate"
	done := a.beginCommand()
	nodes := append([]syncNode(nil), a.local.Nodes...)
	cert, e := tls.LoadX509KeyPair(filepath.Join(a.dir, "keys/client.crt"), filepath.Join(a.dir, "keys/client.key"))
	done()
	if e != nil || len(nodes) == 0 {
		return nil, fmt.Errorf("请先配对")
	}
	ctx, cancel := context.WithTimeout(ctx, 85*time.Second)
	defer cancel()
	results := make([]string, len(nodes))
	var wg sync.WaitGroup
	var primary syncResp
	for i, n := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, e := exchange(ctx, n, cert, syncReq{Op: "build"})
			if i == 0 {
				primary = r
			}
			if e != nil || r.BuildLabel == "" {
				r.BuildLabel = "不可用"
			}
			results[i] = n.Host + " · " + r.BuildLabel
		}()
	}
	wg.Wait()
	state := coreState(coreDir(a.m.path))
	shell := os.Getenv("PORTRELAY_SHELL")
	if shell == "" {
		shell = release.Version
	}
	info := map[string]string{"local": release.Platform + " " + shell, "core": release.CoreVersion, "last": state.Status, "rules": fmt.Sprint(runningRules.Load().Version), "nodes": strings.Join(results, "\n")}
	if len(readRules(a.dir).Active) > 0 || len(readRules(a.dir).Previous) > 0 {
		info["ruleRollback"] = "yes"
	}
	if worker && (len(state.Active) > 0 || len(state.Previous) > 0) {
		info["rollback"] = "yes"
	}
	if len(primary.Manifest) == 0 {
		info["status"] = "主节点未提供发布清单"
		return info, nil
	}
	m, e := release.Verify(primary.Manifest)
	if e == release.ErrOlderBuild && action == "checkUpdate" {
		info["status"] = e.Error()
		return info, nil
	}
	if e != nil {
		return nil, e
	}
	p := release.Platform
	if worker && m.CoreAPI == release.CoreAPI && m.CoreBuild > max(release.CoreBuild, state.Max) && m.Cores[p].Size > 0 {
		info["newCore"] = m.CoreVersion
		if action == "upgradeCore" {
			dir := coreDir(a.m.path)
			if e = fetchArtifact(ctx, nodes[0], cert, "core/"+p, m.Cores[p], corePath(dir, m.CoreBuild)); e != nil {
				return nil, e
			}
			if e = save(filepath.Join(dir, "pending.json"), json.RawMessage(primary.Manifest)); e != nil {
				return nil, e
			}
			info["switch"] = "yes"
			return info, nil
		}
	}
	if action == "upgradeCore" {
		return nil, fmt.Errorf("暂无兼容的新核心")
	}
	item, ok := m.Files[p]
	if !ok {
		info["status"] = "暂无对应平台安装包"
		return info, nil
	}
	// A hot-swapped worker may already be current while the shell that
	// launched it still needs the full desktop package.
	if m.Build == release.Build && shell == m.Version {
		info["status"] = "已是最新版本"
		return info, nil
	}
	info["status"] = fmt.Sprintf("可更新到 %s · %.1f MB", m.Version, float64(item.Size)/1e6)
	if !download {
		info["available"] = "yes"
		return info, nil
	}
	if e = fetchArtifact(ctx, nodes[0], cert, p, item, filepath.Join(a.dir, "updates", release.Files[p])); e != nil {
		return nil, e
	}
	info["status"] = "签名和文件校验通过"
	info["file"] = release.Files[p]
	return info, nil
}
func fetchArtifact(ctx context.Context, n syncNode, cert tls.Certificate, p string, item release.Artifact, target string) error {
	dir := filepath.Dir(target)
	var e error
	if e = os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	f, e := os.CreateTemp(dir, ".download-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	defer f.Close()
	for pos := int64(0); pos < item.Size; {
		r, e := exchange(ctx, n, cert, syncReq{Op: "package", Platform: p, Offset: pos, Hash: item.Hash})
		if e != nil {
			return e
		}
		if int64(len(r.Block)) != min(blockSize, item.Size-pos) {
			return fmt.Errorf("安装包不完整")
		}
		if _, e = f.Write(r.Block); e != nil {
			return e
		}
		pos += int64(len(r.Block))
	}
	if e = f.Close(); e != nil {
		return e
	}
	if got, e := release.Inspect(f.Name()); e != nil || got != item {
		return fmt.Errorf("安装包校验失败")
	}
	if e = os.Chmod(f.Name(), 0700); e != nil {
		return e
	}
	if e = os.Rename(f.Name(), target); e != nil {
		return e
	}
	return nil
}
