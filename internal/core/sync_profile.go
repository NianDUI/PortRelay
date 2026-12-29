package core

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"time"
)

func cloneConfig(c config) config {
	c.Routes = append([]route(nil), c.Routes...)
	c.Relays = append([]relay(nil), c.Relays...)
	return c
}
func sharedConfig(local config) config {
	c := cloneConfig(local)
	c.TopologyMinutes = 0
	c.Web = ""
	c.Interface = ""
	for i := range c.Relays {
		c.Relays[i].Interface = ""
	}
	for i, r := range c.Routes {
		if r.SharedListen != "" {
			c.Routes[i].Listen = r.SharedListen
			c.Routes[i].SharedListen = ""
		}
	}
	return c
}
func configDigest(c config) string {
	b, _ := json.Marshal(sharedConfig(c))
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func mergeLocal(shared, local config) config {
	c := cloneConfig(shared)
	c.TopologyMinutes = local.TopologyMinutes
	c.Web = local.Web
	c.Interface = local.Interface
	for i, n := range c.Relays {
		for _, old := range local.Relays {
			if old.Host == n.Host {
				c.Relays[i].Interface = old.Interface
			}
		}
	}
	for i, r := range c.Routes {
		for _, old := range local.Routes {
			if old.Name == r.Name && old.SharedListen != "" {
				c.Routes[i].SharedListen = r.Listen
				c.Routes[i].Listen = old.Listen
			}
		}
	}
	return c
}
func validProfile(p profile) error {
	c := p.Config
	if c.Mode != "client" || c.TopologyMinutes != 0 || c.Interface != "" || c.Web != "" || len(c.Routes) > 256 || len(c.Relays) > 128 {
		return fmt.Errorf("共享配置格式无效")
	}
	for _, r := range c.Routes {
		if r.SharedListen != "" {
			return fmt.Errorf("共享配置不能包含本地覆盖")
		}
	}
	for _, n := range c.Relays {
		if n.Interface != "" {
			return fmt.Errorf("共享配置不能包含设备网卡")
		}
	}
	for h, b := range p.Pins {
		if net.ParseIP(h) == nil || !certValid(b, true) {
			return fmt.Errorf("节点证书无效")
		}
	}
	b, e := json.Marshal(c)
	if e != nil {
		return e
	}
	if len(b) > 128<<10 {
		return fmt.Errorf("配置过大")
	}
	_, e = parseConfig(b)
	return e
}
func validListen(v string) bool {
	host, port, e := net.SplitHostPort(v)
	n, err := strconv.Atoi(port)
	return e == nil && err == nil && n > 0 && n < 65536 && net.ParseIP(host).IsLoopback()
}
func cleanPaths(source map[string]map[string][]pathStat, c config) map[string]map[string][]pathStat {
	out := map[string]map[string][]pathStat{}
	hosts := map[string]bool{}
	for _, n := range c.Relays {
		if n.Control > 0 && !n.Disabled {
			hosts[n.Host] = true
		}
	}
	now := time.Now().Unix()
	for _, r := range c.Routes {
		for h, list := range source[r.Name] {
			if !hosts[h] {
				continue
			}
			for _, x := range list {
				if !validVia(h, x.Via, hosts) || x.At < now-300 || x.At > now+60 || x.Failure < 0 || x.Failure > 1 {
					continue
				}
				if out[r.Name] == nil {
					out[r.Name] = map[string][]pathStat{}
				}
				if len(out[r.Name][h]) >= maxExits+3 {
					break
				}
				if x.Error != "" {
					x.Error = "最近检测失败"
				}
				if l := x.Loss; l != nil && (l.Sent != peerPackets || l.At > now+60 || now-l.At >= 600 || l.Arrived > l.Sent || l.Arrived < l.Returned || l.Returned < 0 || l.Median < 0 || l.Median > 60000) {
					x.Loss = nil
				}
				x.Active = 0
				out[r.Name][h] = append(out[r.Name][h], x)
			}
		}
	}
	return out
}

// A legacy writer may silently drop fields it cannot decode. Keep pulls and
// explicit server-side history operations available during rolling upgrades.
const (
	backupSchema         = 1
	compressionSchema    = 2
	uploadSchema         = 3
	adaptiveSchema       = 4
	currentProfileSchema = adaptiveSchema
)

func (q syncReq) writerSchema() int {
	schema := q.ProfileSchema
	// 1.2.0 shipped before the schema marker and already supports backup ports.
	if schema == 0 && q.CoreVersion == "1.2.0" {
		schema = backupSchema
	}
	return schema
}

func (d registry) checkWriterSchema(q syncReq) error {
	schema := q.writerSchema()
	if q.Op == "approve" {
		pending := d.Devices[q.ID]
		if pending.Proposal == nil {
			return nil
		}
		schema = pending.ProposalSchema
	}
	if schema >= currentProfileSchema {
		return nil
	}
	switch q.Op {
	case "setup", "refreshNodes", "refreshBackups":
		for _, n := range d.Nodes {
			if n.ControlBackup != 0 && schema < backupSchema {
				return fmt.Errorf("请先升级本机核心，避免覆盖配置中心的备用控制端口")
			}
		}
		return nil
	case "pair":
		if q.Profile == nil {
			return nil
		}
	case "push", "approve":
	default:
		return nil
	}
	current := d.current().Profile.Config
	if schema < adaptiveSchema {
		has := func(p policy) bool { return p.Upload != "" || p.UploadMin != 0 || p.UploadMax != 0 }
		if has(current.Policy) {
			return fmt.Errorf("共享配置含自动上传策略，请升级核心")
		}
		for _, r := range current.Routes {
			if has(r.Policy) {
				return fmt.Errorf("共享映射含自动上传策略，请升级核心")
			}
		}
	}
	if schema < uploadSchema {
		if current.Policy.UploadPaths != 0 || current.Policy.UploadNode != "" {
			return fmt.Errorf("共享配置已启用上传调度，请升级本机核心后再上传")
		}
		for _, r := range current.Routes {
			if r.Policy.UploadPaths != 0 || r.Policy.UploadNode != "" {
				return fmt.Errorf("共享映射已启用上传调度，请升级本机核心后再上传")
			}
		}
	}
	for _, n := range current.Relays {
		if n.ControlBackup != 0 && schema < backupSchema {
			return fmt.Errorf("共享配置已启用备用控制端口，请升级本机核心后再上传")
		}
	}
	for _, r := range current.Routes {
		if r.Compress && schema < compressionSchema {
			return fmt.Errorf("共享配置已启用 TCP 压缩，请升级本机核心后再上传")
		}
	}
	return nil
}
