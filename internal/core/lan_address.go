package core

import (
	"errors"
	"fmt"
	"maps"
)

// Called under the registry lock. Reservations are private to this group and
// carry no WireGuard keys, service permissions or public network endpoints.
func (h *syncHub) lanAddress(id string, release bool) (syncResp, error) {
	current := h.data.Addresses[id]
	if !release && current != "" {
		return syncResp{Address: current}, nil
	}
	if release && current == "" {
		delete(h.cards, id)
		return syncResp{Released: true}, nil
	}
	next := h.data
	next.Addresses = maps.Clone(h.data.Addresses)
	if next.Addresses == nil {
		next.Addresses = map[string]string{}
	}
	if release {
		delete(next.Addresses, id)
		next.forgetLAN(id)
	} else {
		used := map[string]bool{}
		for _, ip := range next.Addresses {
			used[ip] = true
		}
		for _, card := range h.cards {
			used[card.IP] = true
		}
		for i := 1; i <= 254; i++ {
			ip := fmt.Sprintf("10.91.1.%d", i)
			if !used[ip] {
				next.Addresses[id] = ip
				break
			}
		}
		if next.Addresses[id] == "" {
			return syncResp{}, errors.New("虚拟地址池已满")
		}
	}
	next.Sequence++
	if err := h.commit(next); err != nil {
		return syncResp{}, err
	}
	if release {
		delete(h.cards, id)
	}
	return syncResp{Address: next.Addresses[id], Released: release}, nil
}
