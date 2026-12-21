package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const controlALPN = "portrelay-control/1"
const meshALPN = "portrelay-mesh/1"
const exitALPN = "portrelay-exit/1"
const meshProbeBytes = 512 << 10

// Legacy clients wait 12s for a reply. Only clients that opt in to a
// longer reply window may extend an active transfer past the original 8s.
const meshProbeBudget = 8 * time.Second
const meshProbeLimit = 14 * time.Second
const meshProbeStep = 2 * time.Second

func (q meshRequest) probeLimit() time.Duration {
	if q.Probe && !q.Light && q.ProgressProbe {
		return meshProbeLimit
	}
	return meshProbeBudget
}

func (q meshRequest) dialLimit(chain bool) time.Duration {
	if chain && q.probeLimit() > meshProbeBudget {
		return 6 * time.Second
	}
	return 4 * time.Second
}

const maxExits = 3

type candidate struct {
	ControlBackup int `json:"controlBackup,omitempty"`

	Ports []int `json:"ports,omitempty"`
	Host  string
	Port  int
	Cert  []byte
	Token []byte
}
type permit struct {
	Domain      string
	Entry, Exit [32]byte
	Route       string
	Probe       bool
	Until       int64
}

func grant(entry, exit []byte, q meshRequest) []byte {
	domain := exitALPN
	if q.UDP {
		domain += "/udp"
	}
	b, _ := json.Marshal(permit{domain, sha256.Sum256(entry), sha256.Sum256(exit), q.Route, q.Probe, q.Until})
	return b
}
func readNodeCert(dir, host string, pool *x509.CertPool) []byte {
	if net.ParseIP(host) == nil || pool == nil {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(dir, "keys", host+".crt"))
	if err != nil {
		return nil
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil
	}
	if _, err = c.Verify(x509.VerifyOptions{DNSName: "server.portrelay", Roots: pool}); err != nil {
		return nil
	}
	return c.Raw
}

type meshExit struct {
	chain      *meshChain
	backup     int
	cert       []byte
	ports      []int
	host, addr string
	token      []byte
	cfg        *tls.Config
}
type mesh struct {
	chainUses  map[[32]byte]int64
	rechecking atomic.Bool
	udpRoutes  map[string]string
	downloads  sync.Map
	ports      peerPorts
	hub        *syncHub
	mu         sync.Mutex
	cert       tls.Certificate
	issuer     ed25519.PublicKey
	directDial func(context.Context, string, string) (net.Conn, error)
	paths      map[string]map[string]*pathStat
	probes     chan struct{}
}
type meshRequest struct {
	Packed        bool `json:"deflate1,omitempty"`
	maxHops       int
	Chains        []meshChain `json:"chains,omitempty"`
	Chain         *meshChain  `json:"chain,omitempty"`
	Echo          bool        `json:"echo,omitempty"`
	UDP           bool        `json:"udp,omitempty"`
	Download      string      `json:"download,omitempty"`
	NeedPort      bool        `json:"needPort,omitempty"`
	Signer        string      `json:"signer,omitempty"`
	entryPin      []byte
	Route         string `json:"route"`
	Target        string `json:"target,omitempty"`
	Until         int64
	Token         []byte
	Exits         []candidate `json:"exits,omitempty"`
	Large         bool        `json:"large,omitempty"`
	Probe         bool        `json:"probe,omitempty"`
	Light         bool        `json:"light,omitempty"`
	ProgressProbe bool        `json:"progressProbe,omitempty"`
}
type probeFailure struct {
	Bytes    int64  `json:"bytes"`
	Expected int64  `json:"expected"`
	MS       int64  `json:"ms"`
	Reason   string `json:"reason"`
}

type pathStat struct {
	packed          bool
	Loss            *peerLoss     `json:"loss,omitempty"`
	LastUsed        int64         `json:"-"`
	Jitter          float64       `json:"jitter,omitempty"`
	Source          string        `json:"source,omitempty"`
	PeerPort        int           `json:"peerPort,omitempty"`
	LinkMS          float64       `json:"linkMS,omitempty"`
	TargetMS        float64       `json:"targetMS,omitempty"`
	Success         int64         `json:"success,omitempty"`
	Goodput         float64       `json:"goodput,omitempty"`
	GoodAt          int64         `json:"goodAt,omitempty"`
	Via             string        `json:"via"`
	MS              float64       `json:"ms"`
	Failure         float64       `json:"failure"`
	At              int64         `json:"at"`
	Error           string        `json:"error,omitempty"`
	Mbps            float64       `json:"mbps,omitempty"`
	SpeedAt         int64         `json:"speedAt,omitempty"`
	SpeedIncomplete bool          `json:"speedIncomplete,omitempty"`
	SpeedFailure    *probeFailure `json:"speedFailure,omitempty"`
	Active          int           `json:"active"`
}
type meshReply struct {
	Packed   bool       `json:"deflate1,omitempty"`
	Echo     bool       `json:"echo,omitempty"`
	Download bool       `json:"download,omitempty"`
	Port     int        `json:"port,omitempty"`
	TTL      int64      `json:"ttlMs,omitempty"`
	TargetMS float64    `json:"targetMS,omitempty"`
	Via      string     `json:"via,omitempty"`
	Error    string     `json:"error,omitempty"`
	Paths    []pathStat `json:"paths,omitempty"`
}

// Length framing keeps the first application bytes out of the JSON decoder.
func sendFrame(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > 65535 {
		return fmt.Errorf("网状控制消息过长")
	}
	_, err = w.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(b))), b...))
	return err
}
func readFrame(r io.Reader, v any) error {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	data := make([]byte, binary.BigEndian.Uint16(hdr[:]))
	if _, err := io.ReadFull(r, data); err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// Peers prove possession of the entry key in TLS and present a short-lived
// client signature bound to both certificates, the route and the operation.
func loadMesh(dir string, cfg *tls.Config) (*mesh, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "keys", "client.crt"))
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("客户端证书无效")
	}
	issuer, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	pub, ok := issuer.PublicKey.(ed25519.PublicKey)
	if !ok {
		return nil, nil
	}
	m := &mesh{cert: cfg.Certificates[0], issuer: pub, paths: make(map[string]map[string]*pathStat), probes: make(chan struct{}, 1)}
	hub, err := openHub(dir, issuer.Raw, cfg)
	if err != nil {
		return nil, err
	}
	m.hub = hub
	peerTLS := cfg.Clone()
	peerTLS.NextProtos = []string{exitALPN}
	peerTLS.ClientCAs = nil
	peerTLS.ClientAuth = tls.RequireAnyClientCert
	peerTLS.SessionTicketsDisabled = true
	syncTLS := peerTLS.Clone()
	syncTLS.NextProtos = []string{syncALPN}
	cfg.NextProtos = []string{meshALPN, controlALPN}
	cfg.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		if len(hello.SupportedProtos) == 1 && hello.SupportedProtos[0] == exitALPN {
			return peerTLS, nil
		}
		if len(hello.SupportedProtos) == 1 && hello.SupportedProtos[0] == syncALPN {
			return syncTLS, nil
		}
		return hub.clientConfig(cfg), nil
	}
	return m, nil
}
func (m *mesh) verifyGrant(id string, data, sig []byte) bool {
	if ed25519.Verify(m.issuer, data, sig) {
		return true
	}
	return m.hub != nil && m.hub.verifyDevice(id, data, sig)
}
func (q meshRequest) validWindow(now int64) bool {
	return q.Until >= now && q.Until <= now+120
}
func (m *mesh) authorized(peer []byte, q meshRequest) bool {
	return q.validWindow(time.Now().Unix()) && !bytes.Equal(peer, m.cert.Certificate[0]) && m.verifyGrant(q.Signer, grant(peer, m.cert.Certificate[0], q), q.Token)
}

// An exit cannot recurse or dial an address supplied by a peer. Both servers
// must already have the same named destination in their local configuration.
func (m *mesh) terminal(conn *tls.Conn, targets map[string]string, c *config, cfg *tls.Config) {
	var q meshRequest
	if readFrame(conn, &q) != nil {
		return
	}
	cs := conn.ConnectionState()
	if q.Chain != nil && len(cs.PeerCertificates) > 0 {
		m.chainTerminal(conn, cs.PeerCertificates[0].Raw, q, targets, c, cfg)
		return
	}
	if len(cs.PeerCertificates) == 0 || !m.authorized(cs.PeerCertificates[0].Raw, q) {
		return
	}
	session := m.downloadOwner(q)
	target, ok := targets[q.Route]
	if q.UDP {
		if q.Probe || q.Download != "" || session != nil || strings.HasPrefix(q.Route, downloadPrefix) {
			return
		}
		target, ok = m.udpRoutes[q.Route]
	}
	if session == nil && (!ok || target != q.Target || len(q.Exits) != 0) {
		sendFrame(conn, meshReply{Error: "出口路由不匹配"})
		return
	}
	if q.NeedPort {
		if c == nil {
			return
		}
		sendFrame(conn, m.offerPort(sha256.Sum256(cs.PeerCertificates[0].Raw), *c, cfg, targets))
		return
	}
	if session != nil {
		session.attach(conn)
		return
	}
	probeDeadline := time.Now().Add(q.probeLimit())
	elapsed := startMeasurement()
	network := "tcp"
	if q.UDP {
		network = "udp"
	}
	backend, err := net.DialTimeout(network, target, 2500*time.Millisecond)
	if err != nil {
		sendFrame(conn, meshReply{Error: "出口到目标失败"})
		return
	}
	defer backend.Close()
	reply := meshReply{Packed: q.Packed && !q.Probe && !q.UDP, TargetMS: elapsed().Seconds() * 1000}
	handled := false
	if q.Probe && q.Echo && c == nil {
		backend.Close()
		handled = servePeerLoss(conn, reply)
	}
	if !handled && sendFrame(conn, reply) != nil {
		return
	}
	if q.Probe {
		backend.Close()
		if q.Light {
			return
		}
		writeMeshProbe(conn, nil, probeDeadline)
		return
	}
	conn.SetDeadline(time.Time{})
	if q.UDP {
		servePackets(conn, backend)
		return
	}
	var stream net.Conn = conn
	if reply.Packed {
		stream = pack(conn, nil)
	}
	bridge(stream, backend)
}

// Intermediate hops share a single deadline for both directions. Only the
// final exit generates data, and a short upstream read stays a short read.
func writeMeshProbe(dst, src net.Conn, deadline time.Time) {
	if dst.SetWriteDeadline(deadline) != nil {
		return
	}
	if src != nil {
		if src.SetReadDeadline(deadline) == nil {
			io.CopyN(dst, src, meshProbeBytes)
		}
		return
	}
	block := make([]byte, 32768)
	for i := 0; i < meshProbeBytes; i += len(block) {
		if _, err := dst.Write(block); err != nil {
			return
		}
	}
}

func (m *mesh) dial(ctx context.Context, e meshExit, q meshRequest, st *pathStat) (net.Conn, error) {

	if e.host == "" {
		if m.directDial != nil {
			return m.directDial(ctx, "tcp", q.Target)
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", q.Target)
	}
	return m.dialPeer(ctx, e, q, st)
}

func (m *mesh) stat(route, via string) *pathStat {
	if m.paths[route] == nil {
		m.paths[route] = map[string]*pathStat{}
	}
	if m.paths[route][via] == nil {
		m.paths[route][via] = &pathStat{Via: via}
	}
	return m.paths[route][via]
}
func (m *mesh) observe(route, via string, elapsed time.Duration, err error, mbps float64, measure pathStat) pathStat {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := m.stat(route, via)
	now := time.Now().Unix()
	if measure.Source == "retry" && v.Error == "" {
		return *v
	}
	v.Source = measure.Source
	if measure.Loss != nil {
		v.Loss = measure.Loss
	}
	for host, p := range m.paths[route] {
		if host != via && p.Active == 0 && now-p.At > 3600 {
			delete(m.paths[route], host)
		}
	}
	if now-v.At > 300 {
		v.Failure = 0
		v.MS = 0
		v.Jitter = 0
	}
	v.At = now
	v.PeerPort = measure.PeerPort
	v.LinkMS, v.TargetMS = measure.LinkMS, measure.TargetMS
	v.Failure *= 0.75
	v.Error = ""
	if err != nil {
		v.Failure += 0.25
		v.Error = err.Error()
		if via == "" {
			v.Error = "目标 TCP 建连失败: " + v.Error
		}
	} else {
		v.Success = now
		ms := elapsed.Seconds() * 1000
		if via == "" {
			v.TargetMS = ms
		}
		if v.MS == 0 {
			v.MS = ms
		} else {
			v.Jitter = .75*v.Jitter + .25*math.Abs(ms-v.MS)
			v.MS = .7*v.MS + .3*ms
		}
		if mbps > 0 {
			v.Mbps = mbps
			v.SpeedAt = now
			v.SpeedIncomplete = false
			v.SpeedFailure = nil
		} else if measure.SpeedIncomplete {
			v.SpeedIncomplete = true
			v.SpeedFailure = measure.SpeedFailure
		}
	}
	return *v
}
func (m *mesh) active(route, via string, delta int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := m.stat(route, via)
	v.Active += delta
	if delta > 0 {
		v.LastUsed = time.Now().UnixNano()
	}
}
func (p pathStat) cost(now int64, large bool) float64 {
	// Unknown direct paths get a chance first. A short cooldown allows recovery.
	if p.At == 0 || now-p.At > 300 {
		if p.Via == "" {
			return 0
		}
		return 5000
	}
	rules := runningRules.Load()
	if p.Error != "" && now-p.At < rules.CooldownSeconds {
		return 1e9 + p.Failure*rules.FailureCost
	}
	if p.Error != "" && p.Via == "" {
		return 0
	}
	score := p.MS + min(p.Jitter, 500)*.5 + rules.FailureCost*p.Failure
	if p.Via != "" {
		score += rules.HopCost
	}
	if large {
		score += float64(p.Active) * rules.ActiveCost
		capacity := p.capacity(now)
		if capacity > 0 {
			score += min(4000, rules.CapacityCost*float64(1+p.Active)/capacity)
		} else {
			score += 4000
		}
	}
	return score
}
func (p pathStat) capacity(now int64) float64 {
	var v float64
	if now-p.GoodAt < 900 {
		v = p.Goodput
	}
	if now-p.SpeedAt < 3600 && p.Mbps > 0 {
		if v == 0 {
			return p.Mbps
		}
		v = min(v, p.Mbps)
	}
	return v
}
func (m *mesh) candidates(q meshRequest) []meshExit {
	list := []meshExit{{}}
	// Expired exit grants must not start a peer connection. The locally
	// configured single-hop route remains available without an exit grant.
	if !q.validWindow(time.Now().Unix()) {
		return list
	}
	seen := map[string]bool{}
	seenCert := map[[32]byte]bool{}
	for _, n := range q.Exits {
		ip := net.ParseIP(n.Host)
		id := sha256.Sum256(n.Cert)
		if seenCert[id] || ip == nil || (!ip.IsGlobalUnicast() && !ip.IsLoopback()) || n.Port < 1 || n.Port > 65535 || !validBackup(n.Port, n.ControlBackup, n.Ports) || seen[ip.String()] || bytes.Equal(m.cert.Certificate[0], n.Cert) {
			continue
		}
		if !m.verifyGrant(q.Signer, grant(m.cert.Certificate[0], n.Cert, q), n.Token) {
			continue
		}
		cert, err := x509.ParseCertificate(n.Cert)
		if err != nil {
			continue
		}
		roots := x509.NewCertPool()
		roots.AddCert(cert)
		seen[ip.String()] = true
		seenCert[id] = true
		cfg := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: "server.portrelay", Certificates: []tls.Certificate{m.cert}, RootCAs: roots, NextProtos: []string{exitALPN}}
		list = append(list, meshExit{backup: n.ControlBackup, cert: n.Cert, ports: n.Ports, host: n.Host, addr: net.JoinHostPort(n.Host, fmt.Sprint(n.Port)), cfg: cfg, token: n.Token})
	}
	if strings.HasPrefix(q.Route, downloadPrefix) {
		return list
	}
	now := time.Now().Unix()
	bad := m.hub.unhealthyExits(list, now)
	m.mu.Lock()
	defer m.mu.Unlock()
	// Compare capacity only where the direct path is measured or unavailable.
	direct := m.stat(q.Route, "")
	compare := q.Large && (direct.capacity(now) > 0 || direct.Error != "")
	sort.SliceStable(list, func(i, j int) bool {
		return peerCost(m.stat(q.Route, list[i].host), now, compare, bad[list[i].host]) < peerCost(m.stat(q.Route, list[j].host), now, compare, bad[list[j].host])
	})
	m.preferRecent(q.Route, list, now, compare)
	return list
}

// Within one request, try a different first link before spending the
// remaining budget on another signed path via a failed peer. Preserve
// relative order, including the original route when no alternative exists.
type failedLinks map[string]bool

func (failed failedLinks) reorder(addr string, err error, remaining []meshExit) {
	var handshake *peerHandshakeError
	if addr == "" || !errors.As(err, &handshake) {
		return
	}
	failed[addr] = true
	sort.SliceStable(remaining, func(i, j int) bool {
		return !failed[remaining[i].addr] && failed[remaining[j].addr]
	})
}

func (m *mesh) forward(conn net.Conn, targets map[string]string) {
	var q meshRequest
	if readFrame(conn, &q) != nil || q.UDP {
		return
	}
	if strings.HasPrefix(q.Route, downloadPrefix) {
		m.joinDownload(conn, q)
		return
	}
	target, ok := targets[q.Route]
	if !ok || q.Chain != nil || len(q.Chains) > maxChains || len(q.Exits) > maxExits {
		sendFrame(conn, meshReply{Error: "服务端未配置该路由或候选过多"})
		return
	}
	q.Target = target
	if len(q.Chains) > 0 {
		tc, ok := conn.(*tls.Conn)
		if !ok {
			return
		}
		peers := tc.ConnectionState().PeerCertificates
		if len(peers) == 0 || fingerprint(peers[0].Raw) != q.Signer {
			return
		}
	}
	list := m.candidates(q)
	more := m.extraChains(q)
	list = append(list, more...)
	m.preferProvenChain(q, list, len(more), time.Now().Unix())
	if q.Probe {
		select {
		case m.probes <- struct{}{}:
			defer func() { <-m.probes }()
		default:
			sendFrame(conn, meshReply{Error: "节点正在检测"})
			return
		}
		m.probe(conn, q, list)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var reply meshReply
	failed := failedLinks{}
	for i, e := range list {
		if ctx.Err() != nil {
			break
		}
		start := time.Now()
		limit := 3500 * time.Millisecond
		if len(more) > 0 && e.chain == nil {
			limit = min(limit, 6*time.Second/time.Duration(len(list)-len(more)))
		}
		attempt, stop := context.WithTimeout(ctx, limit)
		var measure pathStat
		remote, err := m.dial(attempt, e, q, &measure)
		stop()
		stat := m.observe(q.Route, e.host, time.Since(start), err, 0, measure)
		reply.Paths = append(reply.Paths, stat)
		if err != nil {
			failed.reorder(e.addr, err, list[i+1:])
			continue
		}
		defer remote.Close()
		reply.Via = e.host
		reply.Packed = q.Packed
		if q.Download != "" && e.host == "" {
			if keys, keyErr := keysForDownload(conn); keyErr == nil {
				state := conn.(*tls.Conn).ConnectionState()
				if len(state.PeerCertificates) > 0 && fingerprint(state.PeerCertificates[0].Raw) == q.Signer {
					sender := &downloadSender{Conn: conn, keys: keys, owner: q.Signer, parallel: q.Download == "parallel"}
					m.downloads.Store(keys.id, sender)
					defer m.downloads.Delete(keys.id)
					defer sender.stop()
					reply.Download = true
					if sendFrame(conn, reply) != nil {
						return
					}
					conn.SetDeadline(time.Time{})
					conn = sender
				}
			}
		}
		if !reply.Download && sendFrame(conn, reply) != nil {
			return
		}
		conn.SetDeadline(time.Time{})
		// A capable exit decodes the block stream. For a legacy exit, decode here.
		if reply.Packed && !measure.packed {
			conn = pack(conn, nil)
		}
		m.active(q.Route, e.host, 1)
		defer m.active(q.Route, e.host, -1)
		traffic := &meshTraffic{Conn: remote}
		began := time.Now()
		bridge(conn, traffic)
		if duration := time.Since(began); duration >= time.Second && max(traffic.up, traffic.down) >= 256<<10 {
			rate := float64(max(traffic.up, traffic.down)) * 8e-6 / duration.Seconds()
			m.mu.Lock()
			v := m.stat(q.Route, e.host)
			if now := time.Now().Unix(); now-v.GoodAt >= 900 || rate > v.Goodput {
				v.GoodAt, v.Goodput = now, rate
			}
			m.mu.Unlock()
		}
		return
	}
	reply.Error = "入口及候选出口均未连接目标"
	sendFrame(conn, reply)
}
func readMeshProbe(c net.Conn, deadline, limit time.Time) (float64, *probeFailure) {
	start := startMeasurement()
	err := c.SetReadDeadline(deadline)
	var n int64
	// A stalled path gets no extension. Renew only after a complete block,
	// never beyond the absolute scan limit, even if bytes keep trickling in.
	for err == nil && n < meshProbeBytes {
		var got int64
		got, err = io.CopyN(io.Discard, c, 32<<10)
		n += got
		if err == nil && n < meshProbeBytes && deadline.Before(limit) {
			next := time.Now().Add(meshProbeStep)
			if limit.Before(next) {
				next = limit
			}
			if next.After(deadline) {
				deadline = next
				err = c.SetReadDeadline(deadline)
			}
		}
	}
	elapsed := start()
	if speed := measuredMbps(n, elapsed); err == nil && speed > 0 {
		return speed, nil
	}
	reason := "读取中断"
	switch {
	case os.IsTimeout(err):
		reason = "读取超时"
	case err == io.EOF || err == io.ErrUnexpectedEOF:
		reason = "对端提前结束"
	case err == nil:
		reason = "计时无效"
	}
	return 0, &probeFailure{Bytes: n, Expected: meshProbeBytes, MS: elapsed.Milliseconds(), Reason: reason}
}

func (m *mesh) probe(conn net.Conn, q meshRequest, list []meshExit) {
	var wg sync.WaitGroup
	results := make([]pathStat, len(list))
	began := time.Now()
	deadline, limit := began.Add(meshProbeBudget), began.Add(q.probeLimit())
	ctx, cancel := context.WithDeadline(context.Background(), limit)
	defer cancel()
	if limit.After(deadline) {
		conn.SetWriteDeadline(limit.Add(time.Second))
	}
	for i, e := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if q.Light {
				if v, ok := m.recent(q.Route, e.host, time.Now().Unix()); ok && (!q.Echo || e.host == "" || v.Loss != nil && time.Now().Unix()-v.Loss.At < 300) {
					results[i] = v
					return
				}
			}
			start := time.Now()
			attempt, stop := context.WithTimeout(ctx, q.dialLimit(e.chain != nil))
			var measure pathStat
			c, err := m.dial(attempt, e, q, &measure)
			stop()
			elapsed := time.Since(start)
			speed := 0.0
			if err == nil {
				defer c.Close()
				if e.host != "" && !q.Light {
					speed, measure.SpeedFailure = readMeshProbe(c, deadline, limit)
					measure.SpeedIncomplete = measure.SpeedFailure != nil
				}
			}
			if measure.Loss != nil {
				elapsed = time.Duration((measure.LinkMS + measure.TargetMS) * float64(time.Millisecond))
			}
			results[i] = m.observe(q.Route, e.host, elapsed, err, speed, measure)
		}()
	}
	wg.Wait()
	m.retryProbe(q, list, results)
	sendFrame(conn, meshReply{Paths: results})
}

func (p pathStat) label() string {
	if p.Via == "" {
		return "目标"
	}
	return p.Via + " → 目标"
}
func (r *routeState) meshQuery(host string, large bool) meshRequest {
	q := meshRequest{Packed: r.Compress, Route: r.Name, Large: large, maxHops: r.Policy.MaxHops}
	if r.ServerRoute != "" {
		q.Route = r.ServerRoute
	}
	for _, p := range r.pools {
		if p.Host == host {
			q.entryPin = p.pin
		}
		if p.Host != host && p.Type != "tcp" && p.Control != 0 && len(p.pin) > 0 && p.client.capability.Load() >= 0 {
			q.Exits = append(q.Exits, candidate{ControlBackup: p.ControlBackup, Ports: p.Ports, Host: p.Host, Port: p.Control, Cert: p.pin})
		}
	}
	if len(q.Exits) > maxExits {
		q.Exits = r.stats.shortlist(host, q.Exits, large, time.Now().Unix())
	}
	return q
}

func (c *client) connectMesh(ctx context.Context, index int, q meshRequest) (net.Conn, meshReply, error) {
	cfg := c.cfg.Clone()
	cfg.NextProtos = []string{meshALPN}
	var reply meshReply
	conn, err := c.controlTLS(ctx, c.endpoints[index], c.probeBackup, cfg, c.dialer.Timeout)
	if err != nil {
		return nil, reply, err
	}
	if conn.ConnectionState().NegotiatedProtocol != meshALPN {
		conn.Close()
		if q.Probe || strings.HasPrefix(q.Route, downloadPrefix) {
			return nil, reply, fmt.Errorf("节点未启用网状转发")
		}
		raw, e := c.connect(ctx, index, q.Route)
		return raw, reply, e
	}
	key, ok := cfg.Certificates[0].PrivateKey.(ed25519.PrivateKey)
	if !ok {
		conn.Close()
		return nil, reply, fmt.Errorf("网状转发需要 Ed25519 客户端身份")
	}
	entry := conn.ConnectionState().PeerCertificates[0].Raw
	if len(q.entryPin) > 0 && !bytes.Equal(entry, q.entryPin) {
		conn.Close()
		return nil, reply, fmt.Errorf("入口证书不匹配")
	}
	if q.Probe {
		q.ProgressProbe = !q.Light
		q.Packed = false
	}
	q.Signer = fingerprint(cfg.Certificates[0].Certificate[0])
	q.Until = time.Now().Unix() + 60
	q.signChains(key, entry)
	for i, n := range q.Exits {
		q.Exits[i].Token = ed25519.Sign(key, grant(entry, n.Cert, q))
	}
	unhook := context.AfterFunc(ctx, func() { conn.Close() })
	defer unhook()
	conn.SetDeadline(time.Now().Add(max(12*time.Second, q.probeLimit()+2*time.Second)))
	if err = sendFrame(conn, q); err == nil {
		err = readFrame(conn, &reply)
	}
	if err != nil {
		conn.Close()
		return nil, reply, err
	}
	if reply.Error != "" {
		conn.Close()
		return nil, reply, fmt.Errorf("%s", reply.Error)
	}
	conn.SetDeadline(time.Time{})
	if reply.Packed {
		if !q.Packed {
			conn.Close()
			return nil, reply, fmt.Errorf("未协商压缩")
		}
		if !reply.Download {
			return pack(conn, nil), reply, nil
		}
	}
	return conn, reply, nil
}

// bridge has exactly one reader and one writer; totals are read after both return.
type meshTraffic struct {
	net.Conn
	up, down int64
}

func (t *meshTraffic) Read(b []byte) (int, error) {
	n, e := t.Conn.Read(b)
	t.down += int64(n)
	return n, e
}
func (t *meshTraffic) Write(b []byte) (int, error) {
	n, e := t.Conn.Write(b)
	t.up += int64(n)
	return n, e
}
func (t *meshTraffic) CloseWrite() error {
	return t.Conn.(interface{ CloseWrite() error }).CloseWrite()
}

func (m *metrics) remember(entry string, paths []pathStat) {
	m.Lock()
	defer m.Unlock()
	if m.paths == nil {
		m.paths = make(map[string]map[string]pathStat)
	}
	if m.paths[entry] == nil {
		m.paths[entry] = make(map[string]pathStat)
	}
	for _, p := range paths {
		if p.Source == "" {
			p.Source = "business"
		}
		old := m.paths[entry][p.Via]
		if old.At > p.At {
			continue
		}
		if old.SpeedAt > p.SpeedAt {
			p.SpeedAt = old.SpeedAt
			p.Mbps = old.Mbps
		}
		m.paths[entry][p.Via] = p
	}
}

func (m *metrics) shortlist(entry string, nodes []candidate, large bool, now int64) []candidate {
	m.Lock()
	defer m.Unlock()
	cost := func(h string) float64 {
		v, ok := m.paths[entry][h]
		if !ok {
			return 5000
		}
		return v.cost(now, large)
	}
	sort.SliceStable(nodes, func(i, j int) bool { return cost(nodes[i].Host) < cost(nodes[j].Host) })
	// Keep two preferred exits and explore one of the remainder each five minutes.
	rest := nodes[maxExits-1:]
	rest[0] = rest[(int(sha256.Sum256([]byte(entry))[0])+int(now/300))%len(rest)]
	return nodes[:maxExits]
}
