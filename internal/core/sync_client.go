package core

import (
	"bytes"
	"context"
	"crypto/tls"

	"encoding/base64"
	"encoding/json"
	"fmt"
	qrcode "github.com/skip2/go-qrcode"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"portrelay/internal/release"
	"runtime"
	"strings"
	"sync"
	"time"
)

type localSync struct {
	AutoCore    bool   `json:",omitempty"`
	RemoteLevel string `json:",omitempty"`
	Nodes       []syncNode
	Version     int
	Digest      string
	Pending     bool
	Name        string
}
type syncView struct {
	WebVersion                                         string
	RulesVersion                                       int
	SupportsAutoCore, AutoCore                         bool
	AutoCoreStatus                                     string
	RemoteLevel, RemoteResult                          string
	RemotePending                                      *remoteRequest
	OS, AppVersion, CoreVersion, SystemName            string
	SupportsDeviceNames, SupportsBackupRefresh         bool
	Enabled, Owner, Writer, Pending, Conflict, Offline bool
	ID, Name, Hub, Message                             string
	Version, Remote                                    int
	Last                                               int64
	Devices                                            []device
	History                                            []revision
	LastSeen                                           map[string]int64
	Preview                                            *config
	Replicas                                           []string
}
type syncAgent struct {
	health         []peerView
	remote         remoteControl
	systemName     string
	webVersion     string
	autoCore       bool
	autoCoreStatus string
	updateMu       sync.Mutex
	webMu          sync.Mutex
	m              *manager
	dir, file      string
	op             sync.Mutex
	local          localSync
	cert           tls.Certificate
	seq            int64
	backgroundSeq  int64 // protected by op, never advances the foreground config cursor
	bgHadPolicy    bool
	mu             sync.Mutex
	view           syncView
	cancel         context.CancelFunc
	reading        bool
	wake           chan struct{}
	pause          bool
	background     bool
	commands       int
}
type invitation struct {
	Node syncNode
	Code string
}
type syncAction struct {
	Rule                                    lanRule
	Action, Host, Name, Code, ID, Direction string
	Version, Base                           int
	Writer, Allow                           bool
}

func newSyncAgent(m *manager) *syncAgent {
	dir := filepath.Dir(m.path)
	a := &syncAgent{systemName: systemDeviceName(), m: m, dir: dir, file: filepath.Join(dir, "sync-local.json"), wake: make(chan struct{}, 1)}
	if b, e := os.ReadFile(a.file); e == nil {
		if e = json.Unmarshal(b, &a.local); e != nil {
			a.view.Message = "同步记录损坏，已暂停"
			a.local = localSync{}
		}
	}
	a.autoCore = a.local.AutoCore
	content, _ := a.webPage()
	a.webVersion = pageID(content)
	a.background = androidVisibilityPipe()
	a.remote.level = a.local.RemoteLevel
	a.view.Name = a.local.Name
	if a.view.Name == "" {
		a.view.Name = a.systemName
	}
	if len(a.local.Nodes) > 0 {
		a.view.Enabled = true
		a.view.Pending = a.local.Pending
		a.view.Version = a.local.Version
		a.view.Hub = a.local.Nodes[0].Host
	}
	return a
}
func (a *syncAgent) status() syncView {
	a.mu.Lock()
	defer a.mu.Unlock()
	v := a.view
	a.remote.expire(time.Now().Unix())
	v.RemoteLevel = a.remote.level
	v.RemoteResult = a.remote.result
	if a.remote.pending != nil {
		v.RemotePending = a.remote.pending
	}
	v.WebVersion = a.webVersion
	v.RulesVersion = runningRules.Load().Version
	v.SupportsAutoCore = worker && release.CoreFiles[release.Platform] != ""
	v.AutoCore = a.autoCore
	v.AutoCoreStatus = a.autoCoreStatus
	v.OS = runtime.GOOS
	v.AppVersion = appVersion()
	v.CoreVersion = release.CoreVersion
	v.SupportsDeviceNames = true
	v.SystemName = a.systemName
	return v
}
func (a *syncAgent) signal() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cancel != nil {
		a.cancel()
	}
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// reconnect interrupts only background reads. A configuration push or
// interactive command must receive its original result even during handover.
func (a *syncAgent) reconnect() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pause || a.commands > 0 || !a.view.Enabled {
		return
	}
	if a.reading && a.cancel != nil {
		a.cancel()
	}
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *syncAgent) identity(generate bool) error {
	base := filepath.Join(a.dir, "keys")
	if generate {
		if e := os.MkdirAll(base, 0700); e != nil {
			return e
		}
		_, keyErr := os.Stat(filepath.Join(base, "client.key"))
		_, crtErr := os.Stat(filepath.Join(base, "client.crt"))
		if os.IsNotExist(keyErr) && os.IsNotExist(crtErr) {
			if e := createIdentity(base, "client"); e != nil {
				return e
			}
		}
	}
	cert, e := tls.LoadX509KeyPair(filepath.Join(base, "client.crt"), filepath.Join(base, "client.key"))
	if e != nil {
		return e
	}
	a.cert = cert
	a.mu.Lock()
	a.view.ID = fingerprint(cert.Certificate[0])
	a.mu.Unlock()
	return nil
}
func (a *syncAgent) current() config {
	a.m.Lock()
	defer a.m.Unlock()
	return cloneConfig(a.m.cfg)
}
func (a *syncAgent) profile(c config) profile {
	p := profile{Config: sharedConfig(c), Pins: map[string][]byte{}}
	tlsCfg, e := identity(a.dir, "client")
	if e != nil {
		return p
	}
	for _, n := range c.Relays {
		if n.Type == "tcp" {
			continue
		}
		if pin := readNodeCert(a.dir, n.Host, tlsCfg.RootCAs); len(pin) > 0 {
			p.Pins[n.Host] = pin
		}
	}
	return p
}
func (a *syncAgent) backup() error {
	backup := filepath.Join(a.dir, "client.before-sync.json")
	if _, e := os.Stat(backup); os.IsNotExist(e) {
		return save(backup, a.current())
	} else {
		return e
	}
}
func (a *syncAgent) install(p profile, digest string, owner bool) error {
	if e := validProfile(p); e != nil {
		return e
	}
	m := a.m
	m.Lock()
	defer m.Unlock()
	if digest != configDigest(m.cfg) {
		return fmt.Errorf("配置在同步期间发生变化，请重试")
	}
	c := mergeLocal(p.Config, m.cfg)
	raw, _ := json.Marshal(c)
	c, err := parseConfig(raw)
	if err != nil {
		return err
	}
	if !owner {
		var bundle []byte
		for h, der := range p.Pins {
			b := certPEM(der)
			if err = os.WriteFile(filepath.Join(a.dir, "keys", h+".crt"), b, 0600); err != nil {
				return err
			}
			bundle = append(bundle, b...)
		}
		if len(bundle) > 0 {
			if err = os.WriteFile(filepath.Join(a.dir, "keys", "server.crt"), bundle, 0600); err != nil {
				return err
			}
		}
	}
	return m.applyLocked(c, true)
}
func (a *syncAgent) record(reply syncResp, mode string, replica bool) error {
	if reply.Pending {
		a.mu.Lock()
		a.view.Pending = true
		a.view.Message = "等待管理设备批准"
		a.mu.Unlock()
		return nil
	}
	if reply.Current == nil {
		return fmt.Errorf("配置中心尚未初始化")
	}
	v := reply.Current
	if v.Version < a.local.Version {
		return fmt.Errorf("副本尚未追上本机版本")
	}
	current := a.current()
	digest := configDigest(current)
	remote := configDigest(v.Profile.Config)
	conflict := digest != remote && digest != a.local.Digest && mode != "download" && a.local.Version > 0
	if mode == "published" && digest != remote {
		conflict = true
	}
	if !conflict {
		if digest != remote || a.local.Pending || mode == "download" {
			if e := a.install(v.Profile, digest, reply.Owner); e != nil {
				return e
			}
		}
		next := localSync{RemoteLevel: a.local.RemoteLevel, Nodes: reply.Nodes, Version: v.Version, Digest: remote, Name: a.local.Name}
		if len(next.Nodes) == 0 {
			return fmt.Errorf("配置中心地址无效")
		}
		if reply.Owner || a.local.Pending || len(a.local.Nodes) == 0 || !bytes.Equal(a.local.Nodes[0].Cert, next.Nodes[0].Cert) {
			next.RemoteLevel = ""
		}
		if next.RemoteLevel != a.local.RemoteLevel || next.Version != a.local.Version || a.local.Pending || a.local.Digest != remote || !sameNodes(next.Nodes, a.local.Nodes) {
			if e := save(a.file, next); e != nil {
				return e
			}
		}
		if next.RemoteLevel != a.local.RemoteLevel {
			a.mu.Lock()
			a.remote = remoteControl{}
			a.mu.Unlock()
		}
		a.local = next
	}
	if replica && conflict && v.Version == a.local.Version && remote == a.local.Digest && reply.Writer {
		conflict = false
	}
	if !replica {
		a.seq = reply.Sequence
	}
	a.mergePaths(reply.Paths)
	a.mu.Lock()
	defer a.mu.Unlock()
	msg := "已同步"
	if replica {
		msg = "主节点离线 · 只读副本"
	}
	if conflict {
		msg = "本地和共享配置存在差异，请选择保留的版本"
	}
	a.view = syncView{SupportsBackupRefresh: reply.SupportsBackupRefresh, Enabled: true, Owner: reply.Owner, Writer: reply.Writer, Conflict: conflict, ID: a.view.ID, Name: a.local.Name, Hub: a.local.Nodes[0].Host, Version: a.local.Version, Remote: v.Version, Message: msg, Last: time.Now().Unix(), Offline: replica, Devices: reply.Devices, History: reply.History, LastSeen: reply.LastSeen}
	if conflict {
		a.view.Preview = &v.Profile.Config
	}
	for _, n := range a.local.Nodes[1:] {
		a.view.Replicas = append(a.view.Replicas, n.Host)
	}
	return nil
}
func sameNodes(a, b []syncNode) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}
func (a *syncAgent) mergePaths(all map[string]map[string][]pathStat) {
	m := a.m
	m.Lock()
	defer m.Unlock()
	for _, entry := range m.entries {
		s := entry.state.stats
		s.Lock()
		if s.paths == nil {
			s.paths = map[string]map[string]pathStat{}
		}
		for host, list := range all[entry.state.Name] {
			if s.paths[host] == nil {
				s.paths[host] = map[string]pathStat{}
			}
			for _, p := range list {
				if time.Now().Unix()-p.At < 300 && p.At > s.paths[host][p.Via].At {
					s.paths[host][p.Via] = p
				}
			}
		}
		s.Unlock()
	}
}
func (a *syncAgent) setup(ctx context.Context, host string) error {
	c := a.current()
	p := a.profile(c)
	var nodes []syncNode
	for _, n := range c.Relays {
		if n.Disabled || n.Control == 0 || len(p.Pins[n.Host]) == 0 {
			continue
		}
		node := syncNode{Host: n.Host, Control: n.Control, ControlBackup: n.ControlBackup, Cert: p.Pins[n.Host]}
		if n.Host == host {
			nodes = append([]syncNode{node}, nodes...)
		} else {
			nodes = append(nodes, node)
		}
	}
	if len(nodes) == 0 || nodes[0].Host != host {
		return fmt.Errorf("请选择拥有独立证书的托管节点")
	}
	if e := a.backup(); e != nil {
		return e
	}
	var primary syncResp
	for i, n := range nodes {
		reply, e := exchange(ctx, n, a.cert, syncReq{Op: "setup", Nodes: nodes, Profile: &p})
		if e != nil {
			return fmt.Errorf("%s: %w", n.Host, e)
		}
		if i == 0 {
			primary = reply
		}
	}
	if primary.Current == nil || a.local.Version == 0 && configDigest(primary.Current.Profile.Config) != configDigest(c) {
		return fmt.Errorf("中心已有不同配置，请先备份并核对")
	}
	return a.record(primary, "", false)
}
func (a *syncAgent) join(ctx context.Context, x syncAction) error {
	if len(a.local.Nodes) > 0 {
		return fmt.Errorf("已关联配置中心")
	}
	var inv invitation
	b, e := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(strings.TrimSpace(x.Code), "PR1."))
	if e != nil || json.Unmarshal(b, &inv) != nil || !strings.HasPrefix(strings.TrimSpace(x.Code), "PR1.") || net.ParseIP(inv.Node.Host) == nil || !certValid(inv.Node.Cert, true) || inv.Code == "" {
		return fmt.Errorf("配对码无效")
	}
	if e = a.backup(); e != nil {
		return e
	}
	q := syncReq{Op: "pair", Code: inv.Code, Name: a.local.Name, OS: runtime.GOOS}
	if x.Direction == "upload" {
		q.Profile = &profile{Config: sharedConfig(a.current())}
	} else if x.Direction != "download" {
		return fmt.Errorf("请选择同步方向")
	}
	res, e := exchange(ctx, inv.Node, a.cert, q)
	if e != nil {
		return e
	}
	if !res.Pending {
		return fmt.Errorf("未收到配对确认")
	}
	a.local.Nodes = []syncNode{inv.Node}
	a.local.Pending = true
	if e = save(a.file, a.local); e != nil {
		return e
	}
	a.mu.Lock()
	a.view.Enabled = true
	a.view.Hub = inv.Node.Host
	a.view.Name = a.local.Name
	a.mu.Unlock()
	return a.record(res, "", false)
}

// Keep the watcher from taking the operation lock again ahead of an interactive request.
func (a *syncAgent) beginCommand() func() {
	a.mu.Lock()
	a.commands++
	if a.cancel != nil {
		a.cancel()
	}
	a.mu.Unlock()
	a.op.Lock()
	return func() {
		a.op.Unlock()
		a.mu.Lock()
		a.commands--
		a.mu.Unlock()
		a.signal()
	}
}
func (a *syncAgent) action(ctx context.Context, x syncAction) (map[string]string, error) {
	defer a.beginCommand()()
	if x.Action == "autoCore" {
		if !a.status().SupportsAutoCore || len(a.local.Nodes) == 0 || a.local.Pending {
			return nil, fmt.Errorf("当前设备不支持自动切换核心")
		}
		next := a.local
		next.AutoCore = x.Allow
		if err := save(a.file, next); err != nil {
			return nil, err
		}
		a.local = next
		a.mu.Lock()
		a.autoCore = x.Allow
		a.autoCoreStatus = ""
		a.mu.Unlock()
		return map[string]string{}, nil
	}
	if x.Action == "remoteLevel" {
		return nil, a.setRemote(x.Direction)
	}
	if x.Action == "cancel" && a.local.Pending {
		if e := os.Remove(a.file); e != nil {
			return nil, e
		}
		a.local = localSync{}
		a.mu.Lock()
		a.remote = remoteControl{}
		a.view = syncView{Name: a.systemName}
		a.mu.Unlock()
		return nil, nil
	}
	if e := a.identity(x.Action == "join"); e != nil {
		return nil, e
	}
	if x.Action == "setup" || x.Action == "join" {
		if len(a.local.Nodes) > 0 {
			return nil, fmt.Errorf("已关联配置中心")
		}
		if strings.TrimSpace(x.Name) == "" {
			x.Name = a.systemName
		}
		name, err := deviceLabel(x.Name, false)
		if err != nil {
			return nil, err
		}
		a.local.Name = name
	}
	switch x.Action {
	case "setup":
		return nil, a.setup(ctx, x.Host)
	case "join":
		return nil, a.join(ctx, x)
	}
	if len(a.local.Nodes) == 0 {
		return nil, fmt.Errorf("尚未配对")
	}
	q := syncReq{Op: x.Action, ID: x.ID, Base: x.Base, Version: x.Version, Writer: x.Writer}
	mode := ""
	switch x.Action {
	case "lanPolicy", "lanEnroll", "lanGrant", "lanDeny":
		q.Rule = x.Rule
		return a.lanPolicyCommand(ctx, q)
	case "previewNodes", "refreshNodes", "previewBackups", "refreshBackups":
		return a.refreshNodes(ctx, x)
	case "lanAllocate", "lanRelease", "lanPublish", "lanWithdraw", "lanDiscover":
		return a.lanDiscovery(ctx, q)
	case "rename", "alias":
		view := a.status()
		alias := x.Action == "alias"
		if a.local.Pending || alias && (!view.Owner || x.ID == "") {
			return nil, fmt.Errorf("设备尚未批准或无管理权限")
		}
		name, err := deviceLabel(x.Name, alias)
		if err != nil {
			return nil, err
		}
		if !alias {
			if !view.Owner {
				if _, err = exchange(ctx, a.local.Nodes[0], a.cert, syncReq{Op: "rename", Name: name}); err != nil {
					return nil, err
				}
			}
			next := a.local
			next.Name = name
			if err = save(a.file, next); err != nil {
				return nil, err
			}
			a.local = next
			a.mu.Lock()
			a.view.Name = name
			a.mu.Unlock()
		} else {
			q.Name = name
			reply, err := exchange(ctx, a.local.Nodes[0], a.cert, q)
			if err != nil {
				return nil, err
			}
			a.mu.Lock()
			a.view.Devices = reply.Devices
			a.view.LastSeen = reply.LastSeen
			a.mu.Unlock()
		}
		return nil, nil
	case "download":
		q.Op = "pull"
		mode = "download"
	case "push":
		p := a.profile(a.current())
		q.Profile = &p
		mode = "published"
	case "invite", "approve", "revoke", "rollback", "pull":
	default:
		return nil, fmt.Errorf("未知操作")
	}
	res, e := exchange(ctx, a.local.Nodes[0], a.cert, q)
	if e != nil {
		return nil, e
	}
	if x.Action == "download" && (res.Current == nil || x.Base != res.Current.Version) {
		return nil, fmt.Errorf("远端已更新，请重新确认")
	}
	if e = a.record(res, mode, false); e != nil {
		return nil, e
	}
	if x.Action == "invite" {
		b, _ := json.Marshal(invitation{a.local.Nodes[0], res.Code})
		code := "PR1." + base64.RawURLEncoding.EncodeToString(b)
		// Four pixels per module keeps the grid uniform at native display size.
		png, e := qrcode.Encode(code, qrcode.Medium, -4)
		if e != nil {
			return nil, e
		}
		return map[string]string{"code": code, "qr": base64.StdEncoding.EncodeToString(png)}, nil
	}
	return nil, nil
}

func (a *syncAgent) step(ctx context.Context) time.Duration {
	a.op.Lock()
	defer a.op.Unlock()
	if len(a.local.Nodes) == 0 || ctx.Err() != nil {
		return time.Hour
	}
	if len(a.cert.Certificate) == 0 {
		if err := a.identity(false); err != nil {
			a.message(err)
			return time.Minute
		}
	}
	// Mark the round interruptible before taking the visibility snapshot.
	// A transition during request preparation must not start a stale watch.
	a.mu.Lock()
	a.reading = true
	background := a.background
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.reading = false
		a.mu.Unlock()
	}()
	view := a.status()
	if background {
		// Managed LAN authorization is independent of status sharing.
		// Renew only from the authenticated primary and never advance
		// the foreground config cursor or run a command in this branch.
		a.m.Lock()
		managed := !a.m.paused && a.m.lan.cfg.Enabled && a.m.lan.cfg.Managed
		// A normal watch can outlast a lease even on a healthy connection.
		// Ask immediately when the previous lease cannot cover a full
		// watch. A reply without a policy must resume normal polling.
		renew := managed && a.bgHadPolicy && time.Until(a.m.lan.until) <= syncWatchDelay
		a.m.Unlock()
		share := !view.Owner && view.RemoteLevel != ""
		if a.local.Pending || (!managed && !share) {
			return time.Hour
		}
		if renew {
			a.backgroundSeq = 0
		} else if a.backgroundSeq == 0 && !managed {
			a.backgroundSeq = a.seq
		}
		q := syncReq{Op: "watch", Sequence: a.backgroundSeq}
		q.LastSync = view.Last
		q.WebVersion, q.RulesVersion = view.WebVersion, view.RulesVersion
		if share {
			q.Snapshot = a.m.remoteSnapshot("status", view.RemoteResult)
		}
		res, err := exchange(ctx, a.local.Nodes[0], a.cert, q)
		if ctx.Err() != nil {
			return 0
		}
		if err != nil || res.Sequence <= 0 {
			if res.Error != "" {
				a.m.setLANPolicy(nil)
			}
			return 30 * time.Second
		}
		if managed {
			a.m.setLANPolicy(res.LAN)
		}
		a.bgHadPolicy = managed && res.LAN != nil
		a.backgroundSeq = res.Sequence
		return 0
	}
	a.backgroundSeq = 0
	a.bgHadPolicy = false
	current := a.current()
	q := syncReq{Op: "pull"}
	if !a.local.Pending && a.seq != 0 {
		if configDigest(current) != a.local.Digest && !view.Conflict {
			if view.Writer {
				p := a.profile(current)
				q = syncReq{Op: "push", Base: a.local.Version, Profile: &p}
			}
		} else {
			q = syncReq{Op: "watch", Sequence: a.seq}
		}
	}
	if q.Op == "watch" && !view.Owner && view.RemoteLevel != "" {
		q.Snapshot = a.m.remoteSnapshot(view.RemoteLevel, view.RemoteResult)
	}
	q.LastSync = view.Last
	q.WebVersion, q.RulesVersion = view.WebVersion, view.RulesVersion
	if q.Op == "push" {
		a.mu.Lock()
		a.reading = false
		hidden := a.background
		a.mu.Unlock()
		if hidden || ctx.Err() != nil {
			return 0
		}
	}
	res, err := exchange(ctx, a.local.Nodes[0], a.cert, q)
	if ctx.Err() != nil {
		return 0
	}
	if err != nil {
		a.seq = 0
		if res.Error != "" {
			a.m.setLANPolicy(nil)
		}
		if res.Error == "" && !a.local.Pending {
			for _, n := range a.local.Nodes[1:] {
				rep, e := exchange(ctx, n, a.cert, syncReq{Op: "pull"})
				if e == nil && a.record(rep, "", true) == nil {
					return 30 * time.Second
				}
			}
		}
		a.message(err)
		return 12 * time.Second
	}
	if q.Op == "pull" || q.Op == "watch" {
		a.mu.Lock()
		a.health = res.Health
		a.mu.Unlock()
		a.m.setLANPolicy(res.LAN)
	}
	if q.Snapshot != nil && res.Request != nil {
		a.remoteResponse(res.Request)
	}
	if res.Current == nil && !res.Pending {
		a.mu.Lock()
		if res.Owner && res.LastSeen != nil {
			a.view.Devices = res.Devices
			a.view.LastSeen = res.LastSeen
		}
		if !a.view.Conflict {
			a.view.Last = time.Now().Unix()
			a.view.Offline = false
			a.view.Message = "已同步"
		}
		a.mu.Unlock()
		return 0
	}
	// A saved offline edit can be retried if the primary still has our exact baseline.
	if q.Op == "pull" && res.Writer && res.Current != nil && a.local.Version > 0 && res.Current.Version == a.local.Version && configDigest(res.Current.Profile.Config) == a.local.Digest && configDigest(a.current()) != a.local.Digest && !view.Conflict {
		a.seq = res.Sequence
		a.mu.Lock()
		a.view.Writer = true
		a.mu.Unlock()
		return 0
	}
	mode := ""
	if q.Op == "push" {
		mode = "published"
	}
	if e := a.record(res, mode, false); e != nil {
		a.message(e)
		return 15 * time.Second
	}
	if res.Pending {
		return 3 * time.Second
	}
	return 0
}
func (a *syncAgent) message(e error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.view.Message = e.Error()
	a.view.Offline = true
}
func androidVisibilityPipe() bool {
	return runtime.GOOS == "android" && os.Getenv("PORTRELAY_VISIBILITY_PIPE") == "1" && !worker
}

// Only the foreground service owns this input. EOF or a malformed signal
// leaves the client in read-only mode. Web requests cannot raise this privilege.
func (a *syncAgent) visibilityLoop(in io.Reader) {
	defer a.setBackground(true)
	var b [1]byte
	for {
		if _, err := io.ReadFull(in, b[:]); err != nil || b[0] > 1 {
			return
		}
		a.setBackground(b[0] == 0)
	}
}

func (a *syncAgent) setBackground(hidden bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.background == hidden {
		return
	}
	a.background = hidden
	if hidden && a.remote.pending != nil {
		a.remote.pending = nil
		a.remote.result = "已离开前台，请求已取消"
	}
	if a.reading && a.cancel != nil {
		a.cancel()
	}
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *syncAgent) run(parent context.Context) {
	if a.status().SupportsAutoCore {
		go a.autoCoreLoop(parent)
	}
	if androidVisibilityPipe() {
		go a.visibilityLoop(os.Stdin)
	}
	for parent.Err() == nil {
		ctx, cancel := context.WithCancel(parent)
		a.mu.Lock()
		a.cancel = cancel
		paused := a.pause || a.commands > 0
		a.mu.Unlock()
		delay := time.Hour
		if !paused {
			delay = a.step(ctx)
		}
		cancel()
		timer := time.NewTimer(delay)
		select {
		case <-parent.Done():
			timer.Stop()
			return
		case <-a.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}
func (a *syncAgent) api(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method == "GET" {
		json.NewEncoder(w).Encode(a.status())
		return
	}
	var x syncAction
	if e := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&x); e != nil {
		http.Error(w, "无效请求", 400)
		return
	}
	if x.Action == "pause" || x.Action == "resume" {
		a.mu.Lock()
		a.pause = x.Action == "pause"
		if a.pause && a.remote.pending != nil {
			a.remote.pending = nil
			a.remote.result = "同步已暂停，请求已取消"
		}
		a.mu.Unlock()
		a.signal()
		w.WriteHeader(204)
		return
	}
	var res map[string]string
	var e error
	if x.Action == "remoteView" || x.Action == "remoteAsk" {
		res, e = a.remoteOwnerCall(r.Context(), x)
	} else if x.Action == "remoteConfirm" {
		res, e = a.remoteConfirm(r.Context(), x)
	} else if x.Action == "webUpdate" || x.Action == "webReset" {
		res, e = a.webUpdate(r.Context(), x.Action == "webReset")
	} else if x.Action == "rollbackRules" {
		a.webMu.Lock()
		e = useRules(a.dir, nil, true)
		a.webMu.Unlock()
	} else if x.Action == "rollbackCore" && worker {
		res = map[string]string{"switch": "yes"}
	} else if x.Action == "upgradeCore" || x.Action == "checkUpdate" || x.Action == "getUpdate" {
		res, e = a.update(r.Context(), x.Action)
	} else {
		res, e = a.action(r.Context(), x)
	}
	if e != nil {
		http.Error(w, e.Error(), 409)
		return
	}
	json.NewEncoder(w).Encode(res)
	if res["switch"] == "yes" {
		http.NewResponseController(w).Flush()
		if x.Action == "rollbackCore" {
			notifySupervisor("rollback")
		} else {
			notifySupervisor("upgrade")
		}
	}
}

func (a *syncAgent) shareMeasurements(name string, rows []topologyRow) {
	view := a.status()
	if !view.Enabled || view.Pending || !view.Writer {
		return
	}
	defer a.beginCommand()()
	if len(a.local.Nodes) == 0 {
		return
	}
	paths := map[string][]pathStat{}
	for _, r := range rows {
		if len(r.Paths) > 0 {
			paths[r.Entry] = r.Paths
		}
	}
	if len(paths) == 0 {
		return
	}
	_, _ = exchange(a.m.ctx, a.local.Nodes[0], a.cert, syncReq{Op: "paths", Paths: map[string]map[string][]pathStat{name: paths}})
}
