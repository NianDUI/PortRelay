package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const maxChains = 12
const chainSep = " → "

type meshChain struct {
	Nonce     [16]byte
	IDs       []string
	Signature []byte
}

func (p meshChain) message(q meshRequest) []byte {
	raw, _ := json.Marshal(struct {
		Nonce                 [16]byte
		Domain, Signer, Route string
		IDs                   []string
		Probe, Light          bool
		Until                 int64
	}{p.Nonce, "portrelay-tcp-chain-v1", q.Signer, q.Route, p.IDs, q.Probe, q.Light, q.Until})
	return raw
}

// Permute the already shortlisted exits, never arbitrary client addresses.
// A three-exit shortlist yields six three-hop and six four-hop paths.
func (q *meshRequest) signChains(key ed25519.PrivateKey, entry []byte) {
	q.Chains = nil
	if q.maxHops < 3 || q.maxHops > 4 || q.UDP || len(q.Exits) > maxExits || strings.HasPrefix(q.Route, downloadPrefix) {
		return
	}
	var visit func([]string)
	visit = func(ids []string) {
		if len(ids) >= 3 {
			p := meshChain{IDs: slices.Clone(ids)}
			rand.Read(p.Nonce[:])
			p.Signature = ed25519.Sign(key, p.message(*q))
			q.Chains = append(q.Chains, p)
		}
		if len(ids) >= q.maxHops {
			return
		}
		for _, n := range q.Exits {
			id := fingerprint(n.Cert)
			if !slices.Contains(ids, id) {
				visit(append(ids, id))
			}
		}
	}
	visit([]string{fingerprint(entry)})
}

type chainRoute struct {
	nodes    []syncNode
	position int
	penalty  float64
	ports    [][]int
}

func (m *mesh) chainRoute(p meshChain, q meshRequest, prev []byte) (chainRoute, bool) {
	var r chainRoute
	if m.hub == nil || q.UDP || strings.HasPrefix(q.Route, downloadPrefix) || len(p.IDs) < 3 || len(p.IDs) > 4 || !q.validWindow(time.Now().Unix()) || !m.verifyGrant(q.Signer, p.message(q), p.Signature) {
		return r, false
	}
	h := m.hub
	h.Lock()
	defer h.Unlock()
	registry := h.peerRegistry()
	r.position = -1
	now := time.Now().Unix()
	for i, id := range p.IDs {
		n, ok := registry[id]
		if !ok || slices.Contains(p.IDs[:i], id) || !certValid(n.Cert, true) {
			return r, false
		}
		if bytes.Equal(n.Cert, m.cert.Certificate[0]) {
			r.position = i
		}
		if i > 0 {
			sample := h.health[p.IDs[i-1]][id]
			r.penalty += 100
			if sample.fresh(now) {
				r.penalty += sample.MS + sample.Jitter*.5 + float64(sample.Failures)*3000
			} else {
				r.penalty += 500
			}
		}
		var ports []int
		relays := h.data.current().Profile.Config.Relays
		if len(relays) > 0 {
			for _, v := range relays {
				if v.Host == n.Host && !v.Disabled && v.Control == n.Control && v.ControlBackup == n.ControlBackup && v.Type != "tcp" {
					ports = v.Ports
					break
				}
			}
			if len(ports) != 2 {
				return r, false
			}
		}
		r.ports = append(r.ports, ports)
		r.nodes = append(r.nodes, n)
	}
	if prev == nil {
		return r, r.position == 0
	}
	return r, r.position > 0 && bytes.Equal(r.nodes[r.position-1].Cert, prev)
}
func (r chainRoute) exit(m *mesh, p *meshChain) meshExit {
	next := r.nodes[r.position+1]
	cert, _ := x509.ParseCertificate(next.Cert)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, Certificates: []tls.Certificate{m.cert}, NextProtos: []string{exitALPN}, ServerName: "server.portrelay"}
	var path []string
	for _, n := range r.nodes[r.position+1:] {
		path = append(path, n.Host)
	}
	return meshExit{ports: r.ports[r.position+1], chain: p, cert: next.Cert, backup: next.ControlBackup, host: strings.Join(path, chainSep), addr: net.JoinHostPort(next.Host, strconv.Itoa(next.Control)), cfg: cfg}
}

func (m *mesh) extraChains(q meshRequest) []meshExit {
	if len(q.Chains) == 0 || len(q.Chains) > maxChains {
		return nil
	}
	type option struct {
		e     meshExit
		score float64
	}
	var choices []option
	seen := map[string]bool{}
	for i, p := range q.Chains {
		r, ok := m.chainRoute(p, q, nil)
		if !ok {
			continue
		}
		e := r.exit(m, &q.Chains[i])
		if seen[e.host] {
			continue
		}
		seen[e.host] = true
		choices = append(choices, option{e, r.penalty})
	}
	now := time.Now().Unix()
	m.mu.Lock()
	for i, v := range choices {
		if stat := m.paths[q.Route][v.e.host]; stat != nil && now-stat.At < 300 {
			choices[i].score += stat.cost(now, q.Large) - 500
		}
	}
	m.mu.Unlock()
	sort.SliceStable(choices, func(i, j int) bool { return choices[i].score < choices[j].score })
	if len(choices) < 2 {
		if len(choices) == 0 {
			return nil
		}
		return []meshExit{choices[0].e}
	}
	// Give the longer route a chance even when all samples are cold.
	best, other := choices[0].e, choices[1].e
	for _, v := range choices[1:] {
		if len(v.e.chain.IDs) != len(best.chain.IDs) {
			other = v.e
			break
		}
	}
	return []meshExit{best, other}
}

// Promote at most one already authorized chain. Never use historical
// addresses to recreate a route or change probe order. A cold chain
// is still available at the end of the normal fallback list.
func (m *mesh) preferProvenChain(q meshRequest, list []meshExit, extra int, now int64) {
	if extra == 0 || q.Probe {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	stats := m.paths[q.Route]
	rules := runningRules.Load()
	short := len(list) - extra
	best, pos := -1, short
	var score float64
	for i := short; i < len(list); i++ {
		p := stats[list[i].host]
		if p == nil || p.Error != "" || p.Success <= 0 || p.Success > now || now-p.Success >= 90 {
			continue
		}
		cost := p.cost(now, q.Large) + float64(len(list[i].chain.IDs)-2)*rules.HopCost
		slot := short
		for slot > 0 {
			prev := stats[list[slot-1].host]
			if prev == nil {
				break
			}
			if prev.Error != "" && prev.At <= now && now-prev.At < rules.CooldownSeconds {
				slot--
				continue
			}
			// Keep aggregation on a usable local exit. For bulk transfers
			// require both measured spare capacity and a clear score win.
			if !q.Large || q.Download != "" || prev.Error != "" || prev.Success <= 0 || prev.Success > now || now-prev.Success >= 90 ||
				prev.SpeedIncomplete || p.SpeedIncomplete || prev.capacity(now) <= 0 ||
				p.capacity(now)/float64(1+p.Active) < 1.25*prev.capacity(now)/float64(1+prev.Active) ||
				cost >= .9*prev.cost(now, true) {
				break
			}
			slot--
		}
		if slot < pos || slot == pos && best >= 0 && cost < score {
			best, pos, score = i, slot, cost
		}
	}
	if best >= 0 {
		e := list[best]
		copy(list[pos+1:best+1], list[pos:best])
		list[pos] = e
	}
}

// Intermediates only contact the next registered identity in a signed path.
// Every hop has to configure the same target locally, including the exit.
func (m *mesh) chainTerminal(conn *tls.Conn, prev []byte, q meshRequest, targets map[string]string, c *config, cfg *tls.Config) {
	target, known := targets[q.Route]
	if !known || target != q.Target || len(q.Exits) != 0 || len(q.Chains) != 0 || q.Download != "" || q.Echo {
		return
	}
	r, ok := m.chainRoute(*q.Chain, q, prev)
	if !ok {
		return
	}
	if q.NeedPort {
		if c != nil {
			sendFrame(conn, m.offerPort(sha256.Sum256(prev), *c, cfg, targets))
		}
		return
	}
	if c != nil || !m.consumeChain(q) {
		return
	}
	probeDeadline := time.Now().Add(q.probeLimit())
	// The initial TLS deadline includes the handshake. A signed manual
	// probe may still need the full downstream dial window before replying.
	if q.probeLimit() > meshProbeBudget {
		conn.SetWriteDeadline(probeDeadline)
	}
	ctx, cancel := context.WithTimeout(context.Background(), q.dialLimit(true))
	defer cancel()
	var remote net.Conn
	var err error
	var st pathStat
	if r.position == len(r.nodes)-1 {
		elapsed := startMeasurement()
		remote, err = (&net.Dialer{Timeout: 2500 * time.Millisecond}).DialContext(ctx, "tcp", target)
		st.TargetMS = elapsed().Seconds() * 1000
	} else {
		e := r.exit(m, q.Chain)
		remote, err = m.dialPeer(ctx, e, q, &st)
	}
	if err != nil {
		sendFrame(conn, meshReply{Error: fmt.Sprintf("第 %d 跳连接失败", r.position+1)})
		return
	}
	defer remote.Close()
	packed := q.Packed && !q.Probe
	if sendFrame(conn, meshReply{Packed: packed, TargetMS: st.TargetMS}) != nil {
		return
	}
	if q.Probe {
		if q.Light {
			return
		}
		if r.position == len(r.nodes)-1 {
			writeMeshProbe(conn, nil, probeDeadline)
		} else {
			writeMeshProbe(conn, remote, probeDeadline)
		}
		return
	}
	conn.SetDeadline(time.Time{})
	var stream net.Conn = conn
	if packed && !st.packed {
		stream = pack(conn, nil)
	}
	bridge(stream, remote)
}

// Consume only data requests. Negotiating a port does not open a target.
func (m *mesh) consumeChain(q meshRequest) bool {
	key := sha256.Sum256(q.Chain.Signature)
	now := time.Now().Unix()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.chainUses == nil {
		m.chainUses = make(map[[32]byte]int64)
	}
	if m.chainUses[key] >= now || !q.validWindow(now) {
		return false
	}
	if len(m.chainUses) >= 16384 {
		for k, t := range m.chainUses {
			if t < now {
				delete(m.chainUses, k)
			}
		}
		if len(m.chainUses) >= 16384 {
			return false
		}
	}
	m.chainUses[key] = q.Until
	return true
}

func validVia[T any](host, via string, hosts map[string]T) bool {
	if via == "" {
		return true
	}
	parts := strings.Split(via, chainSep)
	if len(parts) > maxExits {
		return false
	}
	for i, h := range parts {
		if _, ok := hosts[h]; !ok || h == host || slices.Contains(parts[:i], h) {
			return false
		}
	}
	return true
}
