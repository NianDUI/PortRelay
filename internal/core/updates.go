package core

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"go/version"
	"net"
	"os"
	"path/filepath"
	"portrelay/internal/release"
	"strings"
	"sync"
	"time"
)

const blockSize = 512 << 10

var buildLabel = release.Platform + " " + release.CoreVersion

func validBuildLabel(label string) bool {
	platform, v, ok := strings.Cut(label, " ")
	return ok && len(label) <= 64 && (release.Files[platform] != "" || platform == release.Platform) && version.IsValid("go"+v)
}

// Caller holds the hub lock. Match the current registered certificate, never
// an address that might have been reassigned after a node replacement.
func (h *syncHub) recentBuilds(now int64) map[string]mirrorBuild {
	out := make(map[string]mirrorBuild)
	for _, node := range h.data.Nodes[1:] {
		id := fingerprint(node.Cert)
		if b, ok := h.mirrorBuilds[id]; ok && b.Seen <= now && b.Seen >= now-180 {
			out[id] = b
		}
	}
	return out
}

func timeoutBuildLine(node syncNode, reports map[string]mirrorBuild) string {
	if b, ok := reports[fingerprint(node.Cert)]; ok && validBuildLabel(b.Label) {
		return node.Host + " · " + b.Label + " · 查询超时，主节点近 3 分钟内收到上报"
	}
	return node.Host + " · 不可用 · 版本查询超时"
}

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
func installRequired(m release.Manifest, platform, shell string, managed bool) bool {
	if m.Version == shell {
		return false
	}
	if strings.HasPrefix(platform, "android-") {
		return true
	}
	if !managed || m.CoreAPI != release.CoreAPI {
		return true
	}
	minimum := m.MinApp[platform]
	return minimum != "" && version.Compare("go"+shell, "go"+minimum) < 0
}

// Only retry the read-only version lookup. Never replay a command or retry
// rejected identities. Bound the second attempt even when the peer stalls.
func queryBuild(ctx context.Context, query func(context.Context) (syncResp, error)) (syncResp, error) {
	r, err := query(ctx)
	var invalid *tls.CertificateVerificationError
	if ctx.Err() != nil || errors.As(err, &invalid) || !buildTimeout(err) {
		return r, err
	}
	return retryBuild(ctx, 12*time.Second, query)
}

func retryBuild(ctx context.Context, limit time.Duration, query func(context.Context) (syncResp, error)) (syncResp, error) {
	retry, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	r, err := query(retry)
	// exchange closes the socket when the deadline fires. A blocked TLS read
	// can consequently report net.ErrClosed instead of a timeout.
	if ctx.Err() == nil && retry.Err() == context.DeadlineExceeded && errors.Is(err, net.ErrClosed) {
		return r, context.DeadlineExceeded
	}
	return r, err
}

func buildTimeout(err error) bool {
	var timeout net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout())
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
	timedOut := make([]bool, len(nodes))
	failed := make([]bool, len(nodes))
	var wg sync.WaitGroup
	var primary syncResp
	for i, n := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, e := queryBuild(ctx, func(attempt context.Context) (syncResp, error) {
				return exchange(attempt, n, cert, syncReq{Op: "build"})
			})
			if i == 0 {
				primary = r
			}
			if e != nil || !validBuildLabel(r.BuildLabel) {
				failed[i] = true
				timedOut[i] = buildTimeout(e)
				r.BuildLabel = "不可用"
			}
			results[i] = n.Host + " · " + r.BuildLabel
		}()
	}
	wg.Wait()
	for i, expired := range timedOut {
		if expired {
			results[i] = timeoutBuildLine(nodes[i], primary.MirrorBuilds)
		}
	}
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
	info["newVersion"] = m.Version
	if m.MinApp[p] != "" || m.CoreAPI != release.CoreAPI {
		info["installRequired"] = "no"
		if installRequired(m, p, shell, worker) {
			info["installRequired"] = "yes"
		}
	}
	for i, line := range results {
		if failed[i] {
			continue
		}
		parts := strings.Fields(line)
		current := parts[len(parts)-1]
		switch version.Compare("go"+current, "go"+m.CoreVersion) {
		case -1:
			results[i] += " · 可更新至 " + m.CoreVersion
		case 0:
			results[i] += " · 已是最新"
		case 1:
			results[i] += " · 领先通道"
		}
	}
	info["nodes"] = strings.Join(results, "\n")
	if worker && m.CoreAPI == release.CoreAPI && m.CoreBuild > max(release.CoreBuild, state.Max) && m.Cores[p].Size > 0 {
		info["newCore"] = m.CoreVersion
		attemptFile := filepath.Join(coreDir(a.m.path), "auto-attempt.json")
		if action == "autoUpgrade" {
			var attempted int
			if raw, err := os.ReadFile(attemptFile); err == nil {
				if err = json.Unmarshal(raw, &attempted); err != nil {
					return nil, err
				}
				if attempted >= m.CoreBuild {
					info["attempted"] = "yes"
					return info, nil
				}
			} else if !os.IsNotExist(err) {
				return nil, err
			}
		}
		if action == "autoUpgrade" && (info["installRequired"] != "no" || !a.idleForCore()) {
			return info, nil
		}
		if action == "upgradeCore" || action == "autoUpgrade" {
			dir := coreDir(a.m.path)
			if e = fetchArtifact(ctx, nodes[0], cert, "core/"+p, m.Cores[p], corePath(dir, m.CoreBuild)); e != nil {
				return nil, e
			}
			if action == "autoUpgrade" && (!a.idleForCore() || ctx.Err() != nil) {
				return info, ctx.Err()
			}
			if e = save(filepath.Join(dir, "pending.json"), json.RawMessage(primary.Manifest)); e != nil {
				return nil, e
			}
			if action == "autoUpgrade" {
				if !a.idleForCore() || ctx.Err() != nil {
					return info, ctx.Err()
				}
				if err := save(attemptFile, m.CoreBuild); err != nil {
					return nil, err
				}
				notifySupervisor("upgrade")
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

// Poll locally while busy. Never start a network check on an unpaired device.
func (a *syncAgent) idleForCore() bool {
	a.mu.Lock()
	allowed := a.autoCore && a.view.Enabled && !a.view.Pending && !a.pause && !a.background && a.commands == 0
	a.mu.Unlock()
	if !allowed {
		return false
	}
	m := a.m
	m.Lock()
	defer m.Unlock()
	return len(m.flows) == 0 && m.lan.active == nil && !m.probing && !m.diagnosing && len(m.testing) == 0
}

func (a *syncAgent) autoCoreLoop(ctx context.Context) {
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if !a.idleForCore() {
			timer.Reset(time.Minute)
			continue
		}
		info, err := a.update(ctx, "autoUpgrade")
		if ctx.Err() != nil {
			return
		}
		if info["switch"] == "yes" {
			return
		}
		msg := "已检查 · 暂无可切换的核心"
		delay := 6 * time.Hour
		switch {
		case err != nil:
			msg = "检查失败，稍后重试"
			delay = 30 * time.Minute
		case info["installRequired"] == "yes":
			msg = "需安装应用"
		case info["attempted"] == "yes":
			msg = "此构建已尝试，需手动重试"
		case info["newCore"] != "":
			msg = "等待空闲或兼容性确认"
			delay = 10 * time.Minute
		}
		a.mu.Lock()
		if a.autoCore {
			a.autoCoreStatus = msg
		}
		a.mu.Unlock()
		timer.Reset(delay)
	}
}
