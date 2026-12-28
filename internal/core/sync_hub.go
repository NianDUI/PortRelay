package core

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"github.com/quic-go/quic-go"
	"io"
	"net"
	"os"
	"path/filepath"
	"portrelay/internal/release"
	"strconv"
	"strings"
	"sync"
	"time"
)

const syncALPN = "portrelay-sync/1"
const maxSync = 4 << 20
const syncWatchDelay = 42 * time.Second

type syncNode struct {
	ControlBackup int `json:",omitempty"`
	Host          string
	Control       int
	Cert          []byte
}
type profile struct {
	Config config
	Pins   map[string][]byte
}
type revision struct {
	Version int
	At      int64
	Author  string
	Profile profile
}
type device struct {
	ProposalSchema int `json:",omitempty"`
	deviceReport
	Alias           string
	BuildLabel      string
	ID, Name, OS    string
	Cert            []byte
	Pending, Writer bool
	Proposal        *config
	Base            int
	Until           int64
}
type registry struct {
	LANKeys     map[string]string `json:",omitempty"`
	LANRevision int               `json:",omitempty"`
	LANRules    []lanRule         `json:",omitempty"`
	Addresses   map[string]string `json:",omitempty"`
	Sequence    int64
	Nodes       []syncNode
	Devices     map[string]device
	History     []revision
	Paths       map[string]map[string][]pathStat
}
type syncReq struct {
	ProfileSchema int `json:",omitempty"`
	Rule          lanRule
	Snapshot      *remoteSnapshot `json:",omitempty"`
	Kind          string          `json:",omitempty"`
	Card          lanCard
	deviceReport
	Platform, Hash, BuildLabel string
	Offset                     int64
	Op, ID, Name, OS, Code     string
	Nodes                      []syncNode
	Version, Base              int
	Sequence                   int64
	Writer                     bool
	Profile                    *profile
	Paths                      map[string]map[string][]pathStat
}
type mirrorBuild struct {
	Label string
	Seen  int64
}

type syncResp struct {
	SupportsSetWriter      bool                   `json:",omitempty"`
	MirrorBuilds           map[string]mirrorBuild `json:",omitempty"`
	SupportsBackupRefresh  bool                   `json:",omitempty"`
	Linked                 bool                   `json:",omitempty"`
	LAN                    *lanPolicy             `json:",omitempty"`
	Address                string                 `json:",omitempty"`
	Released               bool                   `json:",omitempty"`
	HealthOK               bool                   `json:",omitempty"`
	Samples                []peerSample           `json:",omitempty"`
	Health                 []peerView             `json:",omitempty"`
	Snapshot               *remoteSnapshot        `json:",omitempty"`
	Request                *remoteRequest         `json:",omitempty"`
	Cards                  []lanCard
	BuildLabel             string
	Manifest, Block        []byte
	Error, Code            string
	Sequence               int64
	Owner, Writer, Pending bool
	Current                *revision
	Devices                []device
	History                []revision
	Nodes                  []syncNode
	Replica                *registry
	Paths                  map[string]map[string][]pathStat
	LastSeen               map[string]int64
}
type syncHub struct {
	mirrorBuilds map[string]mirrorBuild
	lanPresence  map[lanPair]*quic.Conn
	lanWait      map[lanPair]*lanWait
	health       peerTable
	remote       map[string]*remoteSlot
	cards        map[string]lanCard
	reports      map[string]deviceReport
	builds       map[string]string
	sync.Mutex
	path         string
	owner, self  []byte
	cert         tls.Certificate
	data         registry
	seen         map[string]int64
	invite       string
	until        int64
	changed      chan struct{}
	lastReplica  time.Time
	mirrorCancel context.CancelFunc
}

func fingerprint(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }
func certValid(b []byte, server bool) bool {
	c, err := x509.ParseCertificate(b)
	if err != nil {
		return false
	}
	if _, ok := c.PublicKey.(ed25519.PublicKey); !ok {
		return false
	}
	roots := x509.NewCertPool()
	roots.AddCert(c)
	opts := x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	if server {
		opts.DNSName = "server.portrelay"
		opts.KeyUsages = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	}
	_, err = c.Verify(opts)
	return err == nil
}
func certPEM(b []byte) []byte { return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: b}) }
func syncWrite(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > maxSync {
		return fmt.Errorf("同步数据过大")
	}
	_, err = w.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...))
	return err
}
func syncRead(r io.Reader, v any) error {
	var b [4]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(b[:])
	if n > maxSync {
		return fmt.Errorf("同步消息超过限制")
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(r, data); err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}
func openSync(ctx context.Context, n syncNode, cert tls.Certificate) (net.Conn, error) {
	c, err := x509.ParseCertificate(n.Cert)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(c)
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, ServerName: "server.portrelay", Certificates: []tls.Certificate{cert}, NextProtos: []string{syncALPN}}
	d := &net.Dialer{Timeout: 7 * time.Second}
	if err = configureDialer(d, "auto"); err != nil {
		return nil, err
	}
	conn, err := dialWithBackup(ctx, net.JoinHostPort(n.Host, strconv.Itoa(n.Control)), n.ControlBackup, d.Timeout, func(ctx context.Context, addr string) (net.Conn, error) {
		return (&tls.Dialer{NetDialer: d, Config: cfg}).DialContext(ctx, "tcp", addr)
	})
	if err != nil {
		return nil, err
	}

	cs := conn.(*tls.Conn).ConnectionState()
	if cs.NegotiatedProtocol != syncALPN || !bytes.Equal(cs.PeerCertificates[0].Raw, n.Cert) {
		conn.Close()
		return nil, fmt.Errorf("同步服务身份不匹配")
	}
	return conn, nil
}
func exchange(ctx context.Context, n syncNode, cert tls.Certificate, q syncReq) (syncResp, error) {
	q.ProfileSchema = currentProfileSchema
	q.BuildLabel = buildLabel
	q.AppVersion = appVersion()
	q.CoreVersion = release.CoreVersion
	var reply syncResp
	conn, err := openSync(ctx, n, cert)
	if err != nil {
		return reply, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	limit := 12 * time.Second
	if q.Op == "watch" || q.Op == "mirror" {
		limit = 57 * time.Second
	}
	conn.SetDeadline(time.Now().Add(limit))
	if err = syncWrite(conn, q); err == nil {
		err = syncRead(conn, &reply)
	}
	if err == nil && reply.Error != "" {
		err = fmt.Errorf("%s", reply.Error)
	}
	return reply, err
}
func openHub(dir string, owner []byte, cfg *tls.Config) (*syncHub, error) {
	h := &syncHub{path: filepath.Join(dir, "state", "hub.json"), owner: owner, self: cfg.Certificates[0].Certificate[0], cert: cfg.Certificates[0], seen: map[string]int64{}, changed: make(chan struct{})}
	b, e := os.ReadFile(h.path)
	if e == nil {
		if e = json.Unmarshal(b, &h.data); e != nil {
			return nil, e
		}
	} else if !os.IsNotExist(e) {
		return nil, e
	}
	return h, nil
}
func (h *syncHub) primary() bool {
	return len(h.data.Nodes) > 0 && bytes.Equal(h.self, h.data.Nodes[0].Cert)
}
func (h *syncHub) trusted(id string) bool {
	d, ok := h.data.Devices[id]
	return ok && !d.Pending && (h.primary() || time.Since(h.lastReplica) < 5*time.Minute)
}
func (h *syncHub) clientConfig(base *tls.Config) *tls.Config {
	h.Lock()
	defer h.Unlock()
	if len(h.data.Devices) == 0 {
		return nil
	}
	cfg := base.Clone()
	cfg.GetConfigForClient = nil
	cfg.SessionTicketsDisabled = true
	cfg.ClientCAs = base.ClientCAs.Clone()
	for _, d := range h.data.Devices {
		if h.trusted(d.ID) {
			if crt, e := x509.ParseCertificate(d.Cert); e == nil {
				cfg.ClientCAs.AddCert(crt)
			}
		}
	}
	return cfg
}
func (h *syncHub) verifyDevice(id string, body, sig []byte) bool {
	h.Lock()
	defer h.Unlock()
	if !h.trusted(id) {
		return false
	}
	d := h.data.Devices[id]
	c, e := x509.ParseCertificate(d.Cert)
	if e != nil || !certValid(d.Cert, false) {
		return false
	}
	return ed25519.Verify(c.PublicKey.(ed25519.PublicKey), body, sig)
}
func (h *syncHub) serve(conn *tls.Conn) {
	cs := conn.ConnectionState()
	if len(cs.PeerCertificates) != 1 {
		return
	}
	var q syncReq
	if syncRead(conn, &q) != nil {
		return
	}
	conn.SetDeadline(time.Now().Add(55 * time.Second))
	raw := cs.PeerCertificates[0].Raw
	if q.Op == "lanLink" {
		h.serveLANRelay(conn, raw, q.ID)
		return
	}
	h.Lock()
	if q.Op == "build" || q.Op == "package" {
		allowed := h.allowed(raw, q.Op)
		var builds map[string]mirrorBuild
		if allowed && q.Op == "build" && h.primary() {
			builds = h.recentBuilds(time.Now().Unix())
		}
		h.Unlock()
		if allowed {
			reply := releaseReply(filepath.Join(filepath.Dir(h.path), "releases"), q)
			reply.MirrorBuilds = builds
			syncWrite(conn, reply)
		} else {
			syncWrite(conn, syncResp{Error: "未授权"})
		}
		return
	}
	var slot *remoteSlot
	var wake chan struct{}
	delay := syncWatchDelay
	id := fingerprint(raw)
	if q.Op == "watch" && h.allowed(raw, q.Op) && h.primary() {
		slot = h.receiveStatus(id, q.Snapshot, time.Now().Unix())
		if slot != nil {
			wake = slot.wake
			if slot.liveUntil > time.Now().Unix() {
				delay = 3 * time.Second
			}
			if slot.request != nil {
				delay = 0
			}
		}
	}
	if (q.Op == "watch" || q.Op == "mirror") && q.Sequence == h.data.Sequence && q.Sequence > 0 && h.allowed(raw, q.Op) {
		change := h.changed
		h.seen[fingerprint(raw)] = time.Now().Unix()
		h.Unlock()
		select {
		case <-change:
		case <-wake:
		case <-time.After(delay):
		}
		h.Lock()
	}
	reply, err := h.handle(raw, q)
	if err == nil && slot != nil && h.remote[id] == slot && (slot.wake == wake || slot.wake == nil) && slot.request != nil && slot.request.Until > time.Now().Unix() {
		reply.Request = slot.request
		slot.request = nil
	}
	if err != nil {
		reply = syncResp{Error: err.Error()}
	}
	// Copy the response under lock so concurrent commits cannot change its contents.
	b, e := json.Marshal(reply)
	h.Unlock()
	if e == nil {
		syncWrite(conn, json.RawMessage(b))
	}
}
func (h *syncHub) allowed(raw []byte, op string) bool {
	if op == "mirror" {
		if !h.primary() || !certValid(raw, true) {
			return false
		}
		for _, n := range h.data.Nodes[1:] {
			if bytes.Equal(raw, n.Cert) {
				return true
			}
		}
		return false
	}
	return certValid(raw, false) && (bytes.Equal(raw, h.owner) || h.trusted(fingerprint(raw)))
}
func (h *syncHub) commit(next registry) error {
	select {
	case <-drain:
		return fmt.Errorf("核心正在切换")
	default:
	}
	raw, e := json.Marshal(next)
	if e != nil {
		return e
	}
	if len(raw) > maxSync-65536 {
		return fmt.Errorf("同步空间已满")
	}
	if e = os.MkdirAll(filepath.Dir(h.path), 0700); e != nil {
		return e
	}
	if e = save(h.path, next); e != nil {
		return e
	}
	if !sameNodes(h.data.Nodes, next.Nodes) {
		h.health = nil
	}
	h.data = next
	close(h.changed)
	h.changed = make(chan struct{})
	return nil
}
func (d registry) current() revision {
	if len(d.History) == 0 {
		return revision{}
	}
	return d.History[len(d.History)-1]
}
func (d *registry) appendVersion(p profile, by string) error {
	if err := validProfile(p); err != nil {
		return err
	}
	d.History = append(d.History, revision{d.current().Version + 1, time.Now().Unix(), by, p})
	if len(d.History) > 20 {
		d.History = d.History[len(d.History)-20:]
	}
	return nil
}
func (h *syncHub) handle(raw []byte, q syncReq) (syncResp, error) {
	var out syncResp
	denied := fmt.Errorf("设备未授权或已撤销")
	id := fingerprint(raw)
	owner := bytes.Equal(raw, h.owner) && certValid(raw, false)
	now := time.Now().Unix()
	if q.Op == "peerHealth" {
		return h.peerReply(raw, now)
	}
	if q.Op == "mirror" {
		if !h.allowed(raw, q.Op) {
			return out, denied
		}
		if validBuildLabel(q.BuildLabel) {
			if h.mirrorBuilds == nil {
				h.mirrorBuilds = make(map[string]mirrorBuild)
			}
			h.mirrorBuilds[id] = mirrorBuild{Label: q.BuildLabel, Seen: now}
		}
		out.Sequence = h.data.Sequence
		if q.Sequence != out.Sequence {
			out.Replica = &h.data
		}
		return out, nil
	}
	if !certValid(raw, false) {
		return out, denied
	}
	dev := h.data.Devices[id]
	if q.Op == "pair" {
		if !h.primary() || owner || dev.ID != "" || q.Code == "" || q.Code != h.invite || now > h.until || len(q.Name) > 160 || len(q.OS) > 32 {
			return out, fmt.Errorf("配对邀请已失效或设备已登记")
		}
	} else if !owner && !h.trusted(id) {
		if dev.Pending && dev.Until > now && (q.Op == "pull" || q.Op == "watch") {
			out.Pending = true
			return out, nil
		}
		return out, denied
	}
	if !h.primary() && q.Op != "pull" && q.Op != "setup" {
		return out, fmt.Errorf("副本只读")
	}
	if !h.primary() && !owner && time.Since(h.lastReplica) > 5*time.Minute {
		return out, fmt.Errorf("副本授权信息过期")
	}
	if q.Op == "remoteView" || q.Op == "remoteAsk" {
		if !owner || !h.primary() {
			return out, denied
		}
		return h.remoteOwner(q, now)
	}
	switch q.Op {
	case "lanPolicy", "lanEnroll", "lanGrant", "lanDeny":
		return h.changeLAN(id, q)
	}
	if q.Op == "lanAllocate" || q.Op == "lanRelease" || q.Op == "lanPublish" || q.Op == "lanWithdraw" || q.Op == "lanDiscover" {
		return h.directory(id, q, now)
	}
	if len(q.BuildLabel) <= 64 && dev.ID != "" {
		if h.builds == nil {
			h.builds = map[string]string{}
		}
		h.builds[id] = q.BuildLabel
		if h.reports == nil {
			h.reports = map[string]deviceReport{}
		}
		if len(q.AppVersion) <= 40 && len(q.CoreVersion) <= 40 && len(q.WebVersion) <= 40 && q.RulesVersion >= 0 {
			report := q.deviceReport
			if report.WebVersion == "" {
				report.WebVersion = h.reports[id].WebVersion
			}
			if report.RulesVersion == 0 {
				report.RulesVersion = h.reports[id].RulesVersion
			}
			if report.LastSync <= 0 || report.LastSync > now+120 {
				report.LastSync = h.reports[id].LastSync
			}
			h.reports[id] = report
		}
	}
	h.seen[id] = now
	if q.Op == "pull" || q.Op == "watch" {
		out.Health = h.healthView(now)
		if h.primary() && h.data.LANKeys[id] != "" {
			out.LAN = h.policyFor(id, false)
		}
	}
	out.Owner = owner
	out.Writer = owner || dev.Writer
	if q.Op == "watch" && q.Sequence == h.data.Sequence {
		out.Sequence = q.Sequence
		if owner {
			out.LastSeen = h.seen
			out.Devices = h.deviceList(now)
		}
		return out, nil
	}
	switch q.Op {
	case "pull", "watch":
	case "invite":
		if !owner {
			return out, denied
		}
		var b [24]byte
		if _, e := rand.Read(b[:]); e != nil {
			return out, e
		}
		h.invite = base64.RawURLEncoding.EncodeToString(b[:])
		h.until = now + 300
		out.Code = h.invite
	default:
		if !owner && q.Op != "pair" && q.Op != "rename" && !((q.Op == "push" || q.Op == "paths") && dev.Writer) {
			return out, denied
		}
		var next registry
		b, _ := json.Marshal(h.data)
		if err := json.Unmarshal(b, &next); err != nil {
			return out, err
		}
		if next.Devices == nil {
			next.Devices = map[string]device{}
		}
		for k, d := range next.Devices {
			if d.Pending && d.Until <= now {
				delete(next.Devices, k)
			}
		}
		current := next.current()
		name := dev.Name
		if owner {
			name = "管理设备"
		}
		conflict := fmt.Errorf("版本冲突，请先比较本地和云端配置")
		if err := next.checkWriterSchema(q); err != nil {
			return out, err
		}
		switch q.Op {
		case "refreshBackups":
			if !owner || !h.primary() || current.Version == 0 || q.Base != current.Version || len(q.Nodes) != 0 {
				return out, conflict
			}
			nodes, code, err := backupPlan(current.Profile, next.Nodes)
			if err != nil {
				return out, err
			}
			if code != q.Code {
				return out, fmt.Errorf("备用端口或名单已变化，请重新核对")
			}
			next.Nodes = nodes
		case "refreshNodes":
			if !owner || !h.primary() || current.Version == 0 || q.Base != current.Version {
				return out, conflict
			}
			expected, _, err := registrationPlan(current.Profile, next.Nodes[0])
			if err != nil || !sameNodes(expected, q.Nodes) {
				return out, fmt.Errorf("共享配置或节点证书不一致，请先同步")
			}
			next.Nodes = expected
		case "setup":
			if !owner || len(q.Nodes) == 0 || len(q.Nodes) > 32 {
				return out, denied
			}
			found := false
			for _, n := range q.Nodes {
				if net.ParseIP(n.Host) == nil || n.Control < 1 || n.Control > 65535 || !validBackup(n.Control, n.ControlBackup, nil) || !certValid(n.Cert, true) {
					return out, fmt.Errorf("同步节点无效")
				}
				if bytes.Equal(n.Cert, h.self) {
					found = true
				}
			}
			if !found || len(next.Nodes) > 0 && !bytes.Equal(next.Nodes[0].Cert, q.Nodes[0].Cert) {
				return out, denied
			}
			next.Nodes = q.Nodes
			if bytes.Equal(h.self, q.Nodes[0].Cert) && current.Version == 0 {
				if q.Profile == nil {
					return out, fmt.Errorf("缺少初始配置")
				}
				if e := next.appendVersion(*q.Profile, name); e != nil {
					return out, e
				}
			}
		case "pair":
			d := device{ID: id, Name: strings.TrimSpace(q.Name), OS: q.OS, Cert: raw, Pending: true, Base: current.Version, Until: now + 600}
			if q.Profile != nil {
				p := profile{q.Profile.Config, current.Profile.Pins}
				if e := validProfile(p); e != nil {
					return out, e
				}
				d.Proposal = &p.Config
				d.ProposalSchema = q.writerSchema()
			}
			next.Devices[id] = d
		case "rename", "alias":
			target := id
			if q.Op == "alias" {
				if !owner {
					return out, denied
				}
				target = q.ID
			} else if owner || q.ID != "" && q.ID != id {
				return out, denied
			}
			d, ok := next.Devices[target]
			if !ok || d.Pending {
				return out, denied
			}
			value, err := deviceLabel(q.Name, q.Op == "alias")
			if err != nil {
				return out, err
			}
			if q.Op == "rename" {
				d.Name = value
			} else {
				d.Alias = value
			}
			next.Devices[target] = d
		case "setWriter":
			d, ok := next.Devices[q.ID]
			if !owner || !ok || d.Pending {
				return out, denied
			}
			d.Writer = q.Writer
			next.Devices[q.ID] = d
		case "approve", "revoke":
			d, ok := next.Devices[q.ID]
			if !ok {
				return out, fmt.Errorf("设备不存在或申请已过期")
			}
			if q.Op == "revoke" {
				delete(next.Devices, q.ID)
				delete(next.Addresses, q.ID)
				next.forgetLAN(q.ID)
				delete(h.seen, q.ID)
				delete(h.cards, q.ID)
				delete(h.remote, q.ID)
				delete(h.reports, q.ID)
				delete(h.builds, q.ID)
				break
			}
			if !d.Pending {
				return out, denied
			}
			if d.Proposal != nil {
				if d.Base != current.Version || q.Base != current.Version {
					return out, conflict
				}
				if e := next.appendVersion(profile{*d.Proposal, current.Profile.Pins}, d.Name); e != nil {
					return out, e
				}
			}
			d.Pending = false
			d.Proposal = nil
			d.ProposalSchema = 0
			d.Writer = q.Writer
			next.Devices[q.ID] = d
		case "push":
			if q.Base != current.Version {
				return out, conflict
			}
			if q.Profile == nil {
				return out, fmt.Errorf("缺少配置")
			}
			if !owner {
				q.Profile.Pins = current.Profile.Pins
			}
			if e := next.appendVersion(*q.Profile, name); e != nil {
				return out, e
			}
		case "rollback":
			if q.Base != current.Version {
				return out, conflict
			}
			ok := false
			for _, v := range next.History {
				if v.Version == q.Version {
					if e := next.appendVersion(v.Profile, "恢复版本 "+strconv.Itoa(v.Version)); e != nil {
						return out, e
					}
					ok = true
					break
				}
			}
			if !ok {
				return out, fmt.Errorf("版本不存在")
			}
		case "paths":
			next.Paths = cleanPaths(next.Paths, current.Profile.Config)
			for k, v := range cleanPaths(q.Paths, current.Profile.Config) {
				next.Paths[k] = v
			}
		default:
			return out, fmt.Errorf("不支持的同步操作")
		}
		replicaSetup := q.Op == "setup" && !bytes.Equal(h.self, next.Nodes[0].Cert)
		if replicaSetup {
			// Replica setup carries no authoritative sequence or permissions.
			// Re-registering the same list must not advance past a revocation.
			next.Sequence = 0
		} else {
			next.Sequence++
		}
		if e := h.commit(next); e != nil {
			return out, e
		}
		if replicaSetup {
			h.lastReplica = time.Time{}
			if h.mirrorCancel != nil {
				h.mirrorCancel()
			}
		}
		if q.Op == "pair" {
			h.invite = ""
			out.Pending = true
			return out, nil
		}
	}
	out.Sequence = h.data.Sequence
	out.SupportsBackupRefresh = owner && h.primary()
	out.SupportsSetWriter = owner && h.primary()
	out.Nodes = h.data.Nodes
	v := h.data.current()
	if v.Version > 0 {
		out.Current = &v
	}
	out.Paths = h.data.Paths
	if owner {
		out.LastSeen = h.seen
		out.Devices = h.deviceList(now)
		for i := len(h.data.History) - 1; i >= 0; i-- {
			v := h.data.History[i]
			v.Profile = profile{}
			out.History = append(out.History, v)
		}
	}
	return out, nil
}
func (h *syncHub) mirrorLoop(ctx context.Context) {
	for ctx.Err() == nil {
		h.Lock()
		if h.primary() || len(h.data.Nodes) == 0 {
			changed := h.changed
			h.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-changed:
				continue
			}
		}
		host := h.data.Nodes[0]
		seq := h.data.Sequence
		if h.lastReplica.IsZero() {
			seq = 0
		}
		changed := h.changed
		pull, cancel := context.WithCancel(ctx)
		h.mirrorCancel = cancel
		h.Unlock()
		result, e := exchange(pull, host, h.cert, syncReq{Op: "mirror", Sequence: seq})
		cancel()
		h.Lock()
		h.mirrorCancel = nil
		if changed != h.changed {
			// Ignore even a successful old response after local re-registration.
			h.Unlock()
			continue
		}
		if e == nil {
			if result.Replica != nil {
				e = h.commit(*result.Replica)
			} else if seq == 0 || result.Sequence != seq {
				e = fmt.Errorf("未收到完整的主节点授权名单")
			}
			if e == nil {
				h.lastReplica = time.Now()
			}
		}
		h.Unlock()
		if e != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
			}
		}
	}
}
