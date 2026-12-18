package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Refresh is a distinct owner action because a registered replica receives
// configuration and membership data, including when clients are offline.
func registrationPlan(p profile, primary syncNode) ([]syncNode, string, error) {
	var nodes []syncNode
	seen := map[string]bool{}
	for _, r := range p.Config.Relays {
		if r.Disabled || r.Type == "tcp" || r.Control == 0 {
			continue
		}
		n := syncNode{Host: r.Host, Control: r.Control, ControlBackup: r.ControlBackup, Cert: p.Pins[r.Host]}
		id := fingerprint(n.Cert)
		if !certValid(n.Cert, true) || seen[id] {
			return nil, "", fmt.Errorf("%s 缺少有效的独立证书", r.Host)
		}
		seen[id] = true
		if n.Host == primary.Host {
			if !bytes.Equal(n.Cert, primary.Cert) || n.Control != primary.Control {
				return nil, "", fmt.Errorf("请先核对主节点证书及控制端口")
			}
			nodes = append([]syncNode{n}, nodes...)
		} else {
			nodes = append(nodes, n)
		}
	}
	if len(nodes) == 0 || nodes[0].Host != primary.Host || len(nodes) > 32 {
		return nil, "", fmt.Errorf("必须启用原主节点，登记节点最多 32 个")
	}
	raw, _ := json.Marshal(nodes)
	return nodes, fingerprint(raw), nil
}

func (a *syncAgent) refreshNodes(ctx context.Context, x syncAction) (map[string]string, error) {
	v := a.status()
	if !v.Owner || v.Pending || v.Offline || v.Conflict || len(a.local.Nodes) == 0 || x.Base != a.local.Version {
		return nil, fmt.Errorf("请在管理设备上先完成同步")
	}
	cfg := a.current()
	if configDigest(cfg) != a.local.Digest {
		return nil, fmt.Errorf("本机配置有变更，请先同步")
	}
	nodes, code, err := registrationPlan(a.profile(cfg), a.local.Nodes[0])
	if err != nil {
		return nil, err
	}
	if x.Action == "previewNodes" {
		lines := []string{"主节点 " + nodes[0].Host}
		for _, n := range nodes[1:] {
			lines = append(lines, fmt.Sprintf("只读副本 %s · %s", n.Host, fingerprint(n.Cert)[:16]))
		}
		for _, old := range a.local.Nodes[1:] {
			kept := false
			for _, n := range nodes {
				if bytes.Equal(n.Cert, old.Cert) {
					kept = true
					break
				}
			}
			if !kept {
				lines = append(lines, "停止同步至 "+old.Host)
			}
		}
		return map[string]string{"code": code, "preview": strings.Join(lines, "\n")}, nil
	}
	if x.Code != code {
		return nil, fmt.Errorf("节点列表已变化，请重新核对")
	}
	q := syncReq{Op: "refreshNodes", Nodes: nodes, Base: x.Base}
	resp, err := exchange(ctx, nodes[0], a.cert, q)
	if err != nil {
		return nil, err
	}
	if err = a.record(resp, "", false); err != nil {
		return nil, err
	}
	var failed []string
	for _, n := range nodes[1:] {
		if _, err = exchange(ctx, n, a.cert, syncReq{Op: "setup", Nodes: nodes}); err != nil {
			failed = append(failed, n.Host)
		}
	}
	if len(failed) != 0 {
		return nil, fmt.Errorf("主节点名单已更新，以下副本未确认，请恢复后重试：%s", strings.Join(failed, "、"))
	}
	return nil, nil
}
