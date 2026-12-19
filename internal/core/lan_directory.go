package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/netip"
	"path/filepath"
	"portrelay/internal/lan"
	"sort"
)

// Volatile directory on the primary only. Device identity comes from mTLS.
// Discovery never modifies WireGuard AllowedIPs or local port rules.
type lanCard struct {
	ID, Name, IP, PublicKey string
	Listen                  uint16
	Until                   int64
}

func (h *syncHub) directory(id string, q syncReq, now int64) (syncResp, error) {
	if h.cards == nil {
		h.cards = map[string]lanCard{}
	}
	for k, c := range h.cards {
		if c.Until <= now || k != fingerprint(h.owner) && !h.trusted(k) {
			delete(h.cards, k)
		}
	}
	switch q.Op {
	case "lanAllocate", "lanRelease":
		return h.lanAddress(id, q.Op == "lanRelease")
	case "lanPublish":
		c := q.Card
		ip, err := netip.ParseAddr(c.IP)
		key, e := base64.StdEncoding.Strict().DecodeString(c.PublicKey)
		if err != nil || !ip.Is4() || !ip.IsPrivate() || c.Listen == 0 || e != nil || len(key) != 32 || base64.StdEncoding.EncodeToString(key) != c.PublicKey {
			return syncResp{}, errors.New("虚拟 IP、端口或公钥无效")
		}
		for other, addr := range h.data.Addresses {
			if other != id && addr == c.IP {
				return syncResp{}, errors.New("虚拟 IP 已由其他成员保留")
			}
		}
		for other, card := range h.cards {
			if other != id && (card.IP == c.IP || card.PublicKey == c.PublicKey) {
				return syncResp{}, errors.New("其他设备已发布相同的虚拟 IP 或公钥")
			}
		}
		c.ID = id
		c.Name = h.data.Devices[id].Name
		if id == fingerprint(h.owner) {
			c.Name = "配置中心所有者"
		}
		c.Until = now + 600
		h.cards[id] = c
	case "lanWithdraw":
		delete(h.cards, id)
	}
	out := syncResp{Cards: []lanCard{}}
	for k, c := range h.cards {
		if k != id {
			out.Cards = append(out.Cards, c)
		}
	}
	sort.Slice(out.Cards, func(i, j int) bool { return out.Cards[i].ID < out.Cards[j].ID })
	return out, nil
}

func (a *syncAgent) lanDiscovery(ctx context.Context, q syncReq) (map[string]string, error) {
	if q.Op == "lanRelease" {
		a.m.Lock()
		enabled := a.m.lan.cfg.Enabled
		a.m.Unlock()
		if enabled {
			return nil, errors.New("请先关闭虚拟局域网并保存，再释放地址")
		}
	}
	if q.Op == "lanPublish" {
		a.m.Lock()
		cfg := a.m.lan.cfg
		a.m.Unlock()
		if cfg.IP == "" {
			return nil, errors.New("请先保存本机虚拟 IP 和端口")
		}
		key, e := lan.Key(filepath.Join(a.dir, "lan.key"))
		if e != nil {
			return nil, e
		}
		q.Card = lanCard{IP: cfg.IP, PublicKey: lan.Public(key), Listen: cfg.Listen}
	}
	reply, e := exchange(ctx, a.local.Nodes[0], a.cert, q)
	if e != nil {
		return nil, e
	}
	if q.Op == "lanAllocate" && reply.Address != "" {
		ip, err := netip.ParseAddr(reply.Address)
		if err != nil || !ip.Is4() || !ip.IsPrivate() {
			return nil, errors.New("配置中心返回的地址无效")
		}
		return map[string]string{"address": ip.String()}, nil
	}
	if q.Op == "lanRelease" && reply.Released {
		a.m.setLANPolicy(nil)
		return map[string]string{"status": "已释放地址并撤回名片"}, nil
	}
	if reply.Cards == nil {
		return nil, errors.New("请升级配置中心")
	}
	data, e := json.Marshal(reply.Cards)
	return map[string]string{"cards": string(data)}, e
}
