package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"portrelay/internal/lan"
	"slices"
	"strings"
	"time"
)

type lanRule struct {
	From, To string
	Port     uint16
	UDP      bool
}
type lanMember struct{ ID, Name, IP, PublicKey string }
type lanPolicy struct {
	Revision int
	Admin    bool
	Self     string
	Members  []lanMember
	Rules    []lanRule
}

// Keys are pinned to authenticated device identities. Releasing an address
// removes all of that member's grants before the address can be reassigned.
func (r *registry) forgetLAN(id string) {
	if r.LANKeys[id] == "" {
		return
	}
	r.LANKeys = maps.Clone(r.LANKeys)
	delete(r.LANKeys, id)
	r.LANRules = slices.DeleteFunc(slices.Clone(r.LANRules), func(v lanRule) bool { return v.From == id || v.To == id })
	r.LANRevision++
}
func (h *syncHub) policyFor(id string, overview bool) *lanPolicy {
	owner := fingerprint(h.owner)
	p := &lanPolicy{Self: id, Admin: id == owner, Revision: h.data.LANRevision}
	visible := map[string]bool{id: true}
	for _, r := range h.data.LANRules {
		if overview && p.Admin || r.From == id || r.To == id {
			p.Rules = append(p.Rules, r)
			visible[r.From], visible[r.To] = true, true
		}
	}
	for other, key := range h.data.LANKeys {
		if !visible[other] && !(overview && p.Admin) {
			continue
		}
		if other != owner && !h.trusted(other) {
			continue
		}
		d := h.data.Devices[other]
		name := d.Name
		if other == owner {
			name = "管理设备"
		} else if p.Admin && d.Alias != "" {
			name = d.Alias
		}
		p.Members = append(p.Members, lanMember{other, name, h.data.Addresses[other], key})
	}
	slices.SortFunc(p.Members, func(a, b lanMember) int { return strings.Compare(a.ID, b.ID) })
	return p
}
func (h *syncHub) changeLAN(id string, q syncReq) (syncResp, error) {
	next := h.data
	switch q.Op {
	case "lanPolicy":
		return syncResp{LAN: h.policyFor(id, true)}, nil
	case "lanEnroll":
		key := q.Card.PublicKey
		raw, e := base64.StdEncoding.Strict().DecodeString(key)
		if e != nil || len(raw) != 32 || base64.StdEncoding.EncodeToString(raw) != key || next.Addresses[id] == "" || next.Addresses[id] != q.Card.IP {
			return syncResp{}, errors.New("请先申请、保存本机虚拟地址并核对公钥")
		}
		if old := next.LANKeys[id]; old != "" {
			if old != key {
				return syncResp{}, errors.New("本机公钥已变化，请先释放原地址并重新申请")
			}
			return syncResp{LAN: h.policyFor(id, true)}, nil
		}
		for _, k := range next.LANKeys {
			if k == key {
				return syncResp{}, errors.New("公钥已绑定其他设备")
			}
		}
		next.LANKeys = maps.Clone(next.LANKeys)
		if next.LANKeys == nil {
			next.LANKeys = map[string]string{}
		}
		next.LANKeys[id] = key
	case "lanGrant", "lanDeny":
		if id != fingerprint(h.owner) {
			return syncResp{}, errors.New("仅管理设备可修改权限")
		}
		if q.Base != next.LANRevision {
			return syncResp{}, errors.New("权限已变化，请刷新后再操作")
		}
		r := q.Rule
		if r.Port == 0 || r.From == r.To || next.LANKeys[r.From] == "" || next.LANKeys[r.To] == "" {
			return syncResp{}, errors.New("请选择两台已登记设备和有效虚拟端口")
		}
		i := slices.Index(next.LANRules, r)
		if q.Op == "lanGrant" {
			if i >= 0 || len(next.LANRules) >= 256 {
				return syncResp{}, errors.New("规则重复或已达 256 条上限")
			}
			next.LANRules = append(slices.Clone(next.LANRules), r)
		} else {
			if i < 0 {
				return syncResp{}, errors.New("没有对应的权限规则")
			}
			next.LANRules = slices.Delete(slices.Clone(next.LANRules), i, i+1)
		}
	default:
		return syncResp{}, errors.New("未知权限操作")
	}
	next.Sequence++
	next.LANRevision++
	if err := h.commit(next); err != nil {
		return syncResp{}, err
	}
	return syncResp{LAN: h.policyFor(id, true)}, nil
}
func (a *syncAgent) lanPolicyCommand(ctx context.Context, q syncReq) (map[string]string, error) {
	if q.Op == "lanEnroll" {
		a.m.Lock()
		ip := a.m.lan.cfg.IP
		a.m.Unlock()
		key, err := lan.Key(filepath.Join(a.dir, "lan.key"))
		if err != nil {
			return nil, err
		}
		q.Card = lanCard{PublicKey: lan.Public(key), IP: ip}
	}
	res, err := exchange(ctx, a.local.Nodes[0], a.cert, q)
	if err != nil {
		return nil, err
	}
	if res.LAN == nil {
		return nil, errors.New("请先升级配置中心")
	}
	a.m.setLANPolicy(res.LAN)
	data, err := json.Marshal(res.LAN)
	return map[string]string{"policy": string(data)}, err
}

// A grant can only narrow locally configured rules. The central service
// never chooses the local destination, public endpoint, or trusted keys.
func (p *lanPolicy) filter(c lan.Config, key string) (lan.Config, string) {
	out := c
	out.Ports = nil
	out.Peers = nil
	if p == nil {
		return out, "等待主节点确认成员权限"
	}
	ids := map[string]string{}
	for _, m := range p.Members {
		if m.ID == p.Self && m.IP == c.IP && m.PublicKey == key {
			ids[c.IP] = p.Self
		}
		for _, peer := range c.Peers {
			if m.ID != p.Self && m.IP == peer.IP && m.PublicKey == peer.PublicKey {
				ids[peer.IP] = m.ID
			}
		}
	}
	if ids[c.IP] != p.Self || p.Self == "" {
		return out, "请核对本机地址和公钥后登记设备"
	}
	allowed := map[string]bool{}
	for _, v := range c.Ports {
		other := ids[v.Peer]
		if other == "" || other == p.Self {
			continue
		}
		r := lanRule{p.Self, other, v.Remote, v.UDP}
		if v.Share {
			r.From, r.To = r.To, r.From
		}
		if slices.Contains(p.Rules, r) {
			out.Ports = append(out.Ports, v)
			allowed[v.Peer] = true
		}
	}
	for _, v := range c.Peers {
		if allowed[v.IP] {
			out.Peers = append(out.Peers, v)
		}
	}
	if len(out.Ports) == 0 {
		return out, "暂无匹配的成员权限，所有端口已关闭"
	}
	return out, ""
}

const policyTTL = 110 * time.Second

func (m *manager) setLANPolicy(p *lanPolicy) {
	m.Lock()
	defer m.Unlock()
	l := &m.lan
	if l.expiry != nil {
		l.expiry.Stop()
		l.expiry = nil
	}
	l.policy = p
	if p != nil {
		l.until = time.Now().Add(policyTTL)
		deadline := l.until
		l.expiry = time.AfterFunc(policyTTL, func() {
			m.Lock()
			defer m.Unlock()
			if l.until == deadline {
				m.expireLANPolicy()
			}
		})
	} else {
		m.expireLANPolicy()
		return
	}
	if !l.cfg.Managed || !l.cfg.Enabled || m.paused || m.ctx == nil || m.ctx.Err() != nil {
		return
	}
	if l.active != nil {
		next, _ := p.filter(l.cfg, l.publicKey)
		if slices.Equal(next.Peers, l.effective.Peers) && slices.Equal(next.Ports, l.effective.Ports) {
			return
		}
		m.stopLAN()
	}
	m.startLAN()
}
func (m *manager) expireLANPolicy() {
	m.lan.policy = nil
	m.lan.until = time.Time{}
	if m.lan.cfg.Managed && m.lan.cfg.Enabled {
		m.stopLAN()
		m.lan.lastError = "成员权限未确认或已过期，已关闭受管端口"
	}
}
