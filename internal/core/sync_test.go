package core

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"portrelay/internal/lan"
	"strings"
	"testing"
	"time"
)

func TestDeviceSync(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	admin := t.TempDir()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	keys := filepath.Join(admin, "keys")
	must(os.Mkdir(keys, 0700))
	must(createIdentity(keys, "client"))
	adminCert, e := os.ReadFile(filepath.Join(keys, "client.crt"))
	must(e)
	adminKey, e := tls.LoadX509KeyPair(filepath.Join(keys, "client.crt"), filepath.Join(keys, "client.key"))
	must(e)
	server := func() (syncNode, *syncHub) {
		dir := t.TempDir()
		k := filepath.Join(dir, "keys")
		must(os.Mkdir(k, 0700))
		must(createIdentity(k, "server"))
		must(os.WriteFile(filepath.Join(k, "client.crt"), adminCert, 0600))
		cfg, e := identity(dir, "server")
		must(e)
		graph, e := loadMesh(dir, cfg)
		must(e)
		l, e := net.Listen("tcp4", "127.0.0.1:0")
		must(e)
		t.Cleanup(func() { l.Close() })
		go graph.hub.mirrorLoop(ctx)
		go func() {
			for {
				conn, e := l.Accept()
				if e != nil {
					return
				}
				go serveLeaseGraph(conn, config{Host: "127.0.0.1", Ports: []int{0, 0}}, cfg, nil, graph)
			}
		}()
		return syncNode{Host: "127.0.0.1", Control: l.Addr().(*net.TCPAddr).Port, Cert: graph.cert.Certificate[0]}, graph.hub
	}
	master, h := server()
	replica, rh := server()
	raw := []byte(`{"mode":"client","interface":"system","web":"127.0.0.1:16380","routes":[{"name":"first","disabled":true,"listen":"127.0.0.1:44021","direct":"192.0.2.5:9000"}]}`)
	cfg, e := parseConfig(raw)
	must(e)
	p := profile{sharedConfig(cfg), map[string][]byte{master.Host: master.Cert}}
	call := func(n syncNode, key tls.Certificate, q syncReq) syncResp {
		t.Helper()
		res, e := exchange(ctx, n, key, q)
		must(e)
		return res
	}
	setup := syncReq{Op: "setup", Nodes: []syncNode{master, replica}, Profile: &p}
	for _, n := range setup.Nodes {
		call(n, adminKey, setup)
	}
	t.Run("MemberPermissionsAndLocalOnly", func(t *testing.T) {
		n, _ := server()
		initial := call(n, adminKey, syncReq{Op: "setup", Nodes: []syncNode{n}, Profile: &p})
		owner := newSyncAgent(&manager{ctx: ctx, path: filepath.Join(admin, "client.json"), cfg: cloneConfig(cfg)})
		must(owner.record(initial, "", false))
		if !owner.status().SupportsSetWriter {
			t.Fatal("missing permission capability")
		}
		dir := t.TempDir()
		member := &manager{ctx: ctx, path: filepath.Join(dir, "client.json")}
		must(member.apply(cloneConfig(cfg), false))
		win := newSyncAgent(member)
		must(win.identity(true))
		id := win.status().ID
		invite := call(n, adminKey, syncReq{Op: "invite"})
		call(n, win.cert, syncReq{Op: "pair", Code: invite.Code, Name: "Windows"})
		change := syncAction{Action: "setWriter", ID: id}
		if _, err := owner.action(ctx, change); err == nil {
			t.Fatal("pending device changed")
		}
		call(n, adminKey, syncReq{Op: "approve", ID: id, Writer: true})
		win.local.Pending = true
		must(win.record(call(n, win.cert, syncReq{Op: "pull"}), "", false))
		_, err := owner.action(ctx, change)
		must(err)
		win.step(ctx)
		if win.status().Writer || owner.status().Devices[0].Writer {
			t.Fatal("downgrade not applied")
		}
		for _, req := range []syncReq{{Op: "setWriter", ID: id, Writer: true}, {Op: "push", Profile: &p, Base: 1}} {
			if _, err := exchange(ctx, n, win.cert, req); err == nil {
				t.Fatal("read-only device allowed", req.Op)
			}
		}
		change.Writer = true
		_, err = owner.action(ctx, change)
		must(err)
		win.step(ctx)
		if !win.status().Writer || win.status().ID != id || win.status().Version != 1 {
			t.Fatal("permission changed identity or revision")
		}
		_, err = win.action(ctx, syncAction{Action: "localOnly"})
		must(err)
		legacyPaired := func() bool {
			raw, err := os.ReadFile(win.file)
			must(err)
			var legacy struct{ Nodes []syncNode }
			must(json.Unmarshal(raw, &legacy))
			return len(legacy.Nodes) > 0
		}
		if legacyPaired() {
			t.Fatal("older core could upload local-only edits after rollback")
		}
		edited := win.current()
		edited.Routes[0].Name = "windows-only"
		must(member.apply(edited, true))
		win = newSyncAgent(member)
		win.step(ctx)
		if !win.status().LocalOnly || !win.status().Writer || win.status().Conflict {
			t.Fatal("lost local mode on restart")
		}
		for _, op := range []string{"push", "download", "refreshNodes"} {
			if _, err := win.action(ctx, syncAction{Action: op, Base: 1}); err == nil {
				t.Fatal("local mode accepted", op)
			}
		}
		// A non-config event wakes the long poll without changing the shared version.
		call(n, adminKey, syncReq{Op: "alias", ID: id, Name: "Office"})
		win.step(ctx)
		check := call(n, adminKey, syncReq{Op: "pull"})
		if check.Current.Version != 1 || check.Devices[0].Alias != "Office" {
			t.Fatal("local edit escaped")
		}
		shared := profile{Config: sharedConfig(cfg), Pins: p.Pins}
		shared.Config.Routes[0].Name = "shared"
		call(n, adminKey, syncReq{Op: "push", Profile: &shared, Base: 1})
		win.step(ctx)
		if win.status().Remote != 2 || win.status().Version != 1 || win.current().Routes[0].Name != "windows-only" {
			t.Fatal("local settings replaced")
		}
		if _, err = win.action(ctx, syncAction{Action: "resumeSync", Base: 1}); err == nil || !win.status().LocalOnly {
			t.Fatal("stale resume accepted")
		}
		_, err = win.action(ctx, syncAction{Action: "resumeSync", Base: 2})
		must(err)
		if !legacyPaired() || newSyncAgent(member).status().LocalOnly || win.current().Routes[0].Name != "shared" {
			t.Fatal("resume failed")
		}
		old, err := os.ReadFile(filepath.Join(dir, "client.before-resume.json"))
		must(err)
		if !strings.Contains(string(old), "windows-only") {
			t.Fatal("backup missing")
		}
	})
	t.Run("ControlBackup", func(t *testing.T) {
		closed := tcpTestListener(t)
		n := master
		n.ControlBackup = n.Control
		n.Control = closed.Addr().(*net.TCPAddr).Port
		closed.Close()
		if res := call(n, adminKey, syncReq{Op: "pull"}); !res.Owner || res.Current == nil {
			t.Fatal("missing configuration over backup")
		}
	})
	t.Run("LegacyBackupWrite", func(t *testing.T) {
		n, _ := server()
		initial := profile{Config: cloneConfig(p.Config), Pins: map[string][]byte{n.Host: n.Cert}}
		initial.Config.Relays = []relay{{Host: n.Host, Control: n.Control, ControlBackup: 31999, Ports: []int{42000, 42010}}}
		call(n, adminKey, syncReq{Op: "setup", Nodes: []syncNode{n}, Profile: &initial})
		initial.Config.Relays[0].ControlBackup = 0
		q := syncReq{Op: "push", Base: 1, Profile: &initial, deviceReport: deviceReport{CoreVersion: "1.1.17"}}
		conn, err := openSync(ctx, n, adminKey)
		must(err)
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		must(syncWrite(conn, q))
		var result syncResp
		must(syncRead(conn, &result))
		if !strings.Contains(result.Error, "备用控制端口") {
			t.Fatal(result.Error)
		}
		got := call(n, adminKey, syncReq{Op: "pull"}).Current
		if got.Version != 1 || got.Profile.Config.Relays[0].ControlBackup != 31999 {
			t.Fatal("legacy write changed backup")
		}
		got = call(n, adminKey, q).Current
		if got.Version != 2 || got.Profile.Config.Relays[0].ControlBackup != 0 {
			t.Fatal("explicit removal failed")
		}
	})
	t.Run("BackupOnlyRefresh", func(t *testing.T) {
		primary, hub := server()
		second, copyHub := server()
		extra, _ := server()
		second.Host = "192.0.2.11"
		extra.Host = "192.0.2.12"
		second.ControlBackup = 31001
		old := []syncNode{primary, second}
		c := profile{Config: sharedConfig(cfg), Pins: map[string][]byte{}}
		for _, n := range []syncNode{extra, second, primary} {
			c.Pins[n.Host] = n.Cert
			c.Config.Relays = append(c.Config.Relays, relay{Host: n.Host, Control: n.Control, Ports: []int{12000, 12010}})
		}
		c.Config.Relays[2].ControlBackup = 31002
		setup := syncReq{Op: "setup", Nodes: old, Profile: &c}
		res := call(primary, adminKey, setup)
		if !res.SupportsBackupRefresh {
			t.Fatal("missing capability")
		}
		mirror := second
		mirror.Host = "127.0.0.1"
		call(mirror, adminKey, setup)
		next, code, err := backupPlan(c, old)
		must(err)
		if len(next) != 2 || next[0].ControlBackup != 31002 || next[1].ControlBackup != 0 || old[0].ControlBackup != 0 || old[1].ControlBackup != 31001 {
			t.Fatal("unexpected plan")
		}
		for _, q := range []syncReq{
			{Op: "refreshBackups", Base: 2, Code: code},
			{Op: "refreshBackups", Base: 1, Code: "stale"},
			{Op: "refreshBackups", Base: 1, Code: code, Nodes: []syncNode{extra}},
		} {
			if _, err := exchange(ctx, primary, adminKey, q); err == nil {
				t.Fatal("accepted invalid plan")
			}
		}
		q := syncReq{Op: "refreshBackups", Base: 1, Code: code}
		if _, err := exchange(ctx, mirror, adminKey, q); err == nil {
			t.Fatal("replica accepted change")
		}
		res = call(primary, adminKey, q)
		if !sameNodes(res.Nodes, next) || res.Current.Version != 1 {
			t.Fatal("registry or version mismatch")
		}
		if _, err = exchange(ctx, primary, adminKey, q); err == nil {
			t.Fatal("accepted stale confirmation")
		}
		hub.Lock()
		leaked := hub.allowed(extra.Cert, "mirror")
		hub.Unlock()
		if leaked {
			t.Fatal("unregistered relay gained mirror access")
		}
		deadline := time.Now().Add(4 * time.Second)
		for {
			copyHub.Lock()
			synced := sameNodes(copyHub.data.Nodes, next)
			copyHub.Unlock()
			if synced {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("mirror did not receive backup ports")
			}
			time.Sleep(20 * time.Millisecond)
		}
		builds := call(primary, adminKey, syncReq{Op: "build"}).MirrorBuilds
		if builds[fingerprint(second.Cert)].Label != buildLabel {
			t.Fatal("missing authenticated replica build")
		}
		c.Pins[second.Host] = extra.Cert
		if _, _, err = backupPlan(c, old); err == nil {
			t.Fatal("changed replica certificate")
		}
		c.Pins[second.Host] = second.Cert
		c.Config.Relays[1].Control++
		if _, _, err = backupPlan(c, old); err == nil {
			t.Fatal("changed primary port")
		}
	})
	t.Run("RefreshRegistry", func(t *testing.T) {
		c := profile{Config: config{Relays: []relay{
			{Host: "192.0.2.4", Control: replica.Control},
			{Host: master.Host, Control: master.Control},
			{Host: "192.0.2.3", Type: "tcp"},
		}}, Pins: map[string][]byte{master.Host: master.Cert, "192.0.2.4": replica.Cert}}
		nodes, code, err := registrationPlan(c, master)
		if err != nil || len(nodes) != 2 || nodes[0].Host != master.Host {
			t.Fatalf("plan: %v", err)
		}
		if _, err = exchange(ctx, master, adminKey, syncReq{Op: "refreshNodes", Base: 1, Nodes: nodes}); err == nil {
			t.Fatal("accepted unshared relays")
		}
		// Exercise the actual owner operation against a fresh primary.
		n, hub := server()
		c.Config.Mode = "client"
		c.Config.Routes = cfg.Routes
		c.Config.Relays[1].Control = n.Control
		c.Pins[n.Host] = n.Cert
		for i := range c.Config.Relays {
			c.Config.Relays[i].Ports = []int{42000, 42010}
		}
		c.Config.Relays = c.Config.Relays[:2]
		call(n, adminKey, syncReq{Op: "setup", Nodes: []syncNode{n}, Profile: &c})
		planned, _, err := registrationPlan(c, n)
		must(err)
		q := syncReq{Op: "refreshNodes", Nodes: planned, Base: 1}
		res := call(n, adminKey, q)
		if !sameNodes(planned, res.Nodes) || res.Current.Version != 1 {
			t.Fatal("registry refresh changed configuration")
		}
		hub.Lock()
		if !hub.allowed(replica.Cert, "mirror") {
			hub.Unlock()
			t.Fatal("replica not approved")
		}
		hub.Unlock()
		q.Base = 2
		if _, err = exchange(ctx, n, adminKey, q); err == nil {
			t.Fatal("accepted stale version")
		}
		c.Config.Relays[1].Control = master.Control
		c.Pins[master.Host] = master.Cert
		c.Config.Relays[0].Disabled = true
		filtered, next, err := registrationPlan(c, master)
		if err != nil || len(filtered) != 1 || code == next {
			t.Fatal("stale plan or disabled node")
		}
		c.Pins[master.Host] = replica.Cert
		if _, _, err = registrationPlan(c, master); err == nil {
			t.Fatal("primary changed")
		}
	})
	invite := call(master, adminKey, syncReq{Op: "invite"})
	phone := t.TempDir()
	m := &manager{ctx: ctx, path: filepath.Join(phone, "client.json")}
	c := cloneConfig(cfg)
	c.Routes[0].Name = "phone"
	c.Interface = "auto"
	c.Web = "127.0.0.1:16400"
	must(m.apply(c, false))
	a := newSyncAgent(m)
	must(a.identity(true))
	pair := syncReq{Op: "pair", Name: "phone", Code: invite.Code, Profile: &profile{Config: sharedConfig(c)}}
	if !call(master, a.cert, pair).Pending {
		t.Fatal("approval missing")
	}
	if _, e = exchange(ctx, master, a.cert, pair); e == nil {
		t.Fatal("replay")
	}
	if _, err := exchange(ctx, master, a.cert, syncReq{Op: "lanDiscover"}); err == nil {
		t.Fatal("pending device saw LAN directory")
	}
	if _, err := exchange(ctx, master, a.cert, syncReq{Op: "lanAllocate"}); err == nil {
		t.Fatal("unapproved address allocation")
	}
	out := call(master, adminKey, syncReq{Op: "pull"})
	if len(out.Devices) != 1 || out.Devices[0].Proposal.Routes[0].Name != "phone" {
		t.Fatal("preview missing")
	}
	id := out.Devices[0].ID
	call(master, adminKey, syncReq{Op: "approve", ID: id, Base: 1, Writer: true})
	out = call(master, a.cert, syncReq{Op: "pull"})
	if out.Current.Version != 2 || out.Current.Profile.Config.Routes[0].Name != "phone" {
		t.Fatal("upload")
	}
	key, err := lan.Key(filepath.Join(phone, "lan.key"))
	must(err)
	card := lanCard{IP: "10.91.1.2", PublicKey: lan.Public(key), Listen: 51821, ID: "spoof", Name: "spoof"}
	call(master, a.cert, syncReq{Op: "lanPublish", Card: card})
	cards := call(master, adminKey, syncReq{Op: "lanDiscover"}).Cards
	if len(cards) != 1 || cards[0].ID != id || cards[0].Name != "phone" || cards[0].PublicKey != card.PublicKey {
		t.Fatal("wrong directory identity")
	}
	call(master, a.cert, syncReq{Op: "lanWithdraw"})
	if len(call(master, adminKey, syncReq{Op: "lanDiscover"}).Cards) != 0 {
		t.Fatal("withdrawal failed")
	}
	t.Run("LANAddress", func(t *testing.T) {
		call(master, a.cert, syncReq{Op: "lanPublish", Card: card})
		if !call(master, a.cert, syncReq{Op: "lanRelease"}).Released || len(call(master, adminKey, syncReq{Op: "lanDiscover"}).Cards) != 0 {
			t.Fatal("manual card retained after release")
		}
		reserve := syncReq{Op: "lanAllocate", ID: "spoof"}
		first := call(master, adminKey, reserve).Address
		second := call(master, a.cert, reserve).Address
		if first == "" || second == "" || first == second || call(master, a.cert, reserve).Address != second {
			t.Fatal("allocation not stable")
		}
		if _, err := exchange(ctx, replica, a.cert, reserve); err == nil {
			t.Fatal("replica allocated an address")
		}
		other := card
		other.IP = first
		if _, err := exchange(ctx, master, a.cert, syncReq{Op: "lanPublish", Card: other}); err == nil {
			t.Fatal("published another member's address")
		}
		h.Lock()
		stored, err := os.ReadFile(h.path)
		h.Unlock()
		must(err)
		var restored registry
		must(json.Unmarshal(stored, &restored))
		if restored.Addresses[id] != second {
			t.Fatal("allocation not persisted")
		}
		if !call(master, adminKey, syncReq{Op: "lanRelease", ID: id}).Released {
			t.Fatal("release refused")
		}
		if call(master, a.cert, reserve).Address != second {
			t.Fatal("release targeted another device")
		}
		other.IP = first
		call(master, a.cert, syncReq{Op: "lanPublish", Card: other})
		if call(master, adminKey, reserve).Address == first {
			t.Fatal("active manual card ignored")
		}
		call(master, a.cert, syncReq{Op: "lanWithdraw"})
	})
	t.Run("ManagedPolicy", func(t *testing.T) {
		pub, err := lan.Key(filepath.Join(admin, "lan.key"))
		must(err)
		enroll := syncReq{Op: "lanEnroll", Card: lanCard{IP: call(master, adminKey, syncReq{Op: "lanAllocate"}).Address, PublicKey: lan.Public(pub)}}
		owner := call(master, adminKey, enroll).LAN
		enroll.Card.IP = call(master, a.cert, syncReq{Op: "lanAllocate"}).Address
		if _, err := exchange(ctx, master, a.cert, enroll); err == nil {
			t.Fatal("duplicate WireGuard identity")
		}
		enroll.Card.PublicKey = card.PublicKey
		member := call(master, a.cert, enroll).LAN
		if len(member.Members) != 1 || member.Self != id || member.Admin {
			t.Fatal("member exposed unrelated devices")
		}
		q := syncReq{Op: "lanGrant", Base: member.Revision, Rule: lanRule{From: owner.Self, To: id, Port: 8000}}
		if _, err := exchange(ctx, master, a.cert, q); err == nil {
			t.Fatal("writer modified permissions")
		}
		grant := call(master, adminKey, q)
		if len(grant.LAN.Rules) != 1 {
			t.Fatal("no grant")
		}
		// An enrolled device needs to renew even if the user has not
		// opted into sharing remote status. Do not start a real listener.
		bg := &manager{}
		bg.lan.cfg = lan.Config{Enabled: true, Managed: true}
		defer bg.setLANPolicy(nil)
		hidden := &syncAgent{m: bg, local: localSync{Nodes: []syncNode{master}}, cert: a.cert, background: true, seq: grant.Sequence}
		refresh := func(want int) {
			t.Helper()
			check, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			delay := hidden.step(check)
			if check.Err() != nil || delay != 0 || bg.lan.policy == nil || len(bg.lan.policy.Rules) != want || time.Until(bg.lan.until) <= 0 {
				t.Fatalf("background authorization missing: delay=%v rules=%d policy=%v", delay, want, bg.lan.policy)
			}
			if hidden.seq != grant.Sequence {
				t.Fatal("background advanced config cursor")
			}
			if _, err := exchange(ctx, master, adminKey, syncReq{Op: "remoteView", ID: id}); err == nil {
				t.Fatal("background disclosed status without opt-in")
			}
		}
		refresh(1)
		// Both devices can come back online after the lease expired
		// without any change to the registry sequence.
		bg.Lock()
		bg.lan.until = time.Now().Add(syncWatchDelay / 2)
		bg.Unlock()
		refresh(1)
		bg.setLANPolicy(nil)
		refresh(1)
		view := call(master, a.cert, syncReq{Op: "watch"}).LAN
		if len(view.Members) != 2 || len(view.Rules) != 1 {
			t.Fatal("watch missing policy")
		}
		q.Op = "lanDeny"
		if _, err := exchange(ctx, master, adminKey, q); err == nil {
			t.Fatal("stale edit accepted")
		}
		q.Base = view.Revision
		denied := call(master, adminKey, q).LAN
		if len(denied.Rules) != 0 {
			t.Fatal("revocation failed")
		}
		refresh(0)
		q.Base = denied.Revision
		q.Op = "lanGrant"
		call(master, adminKey, q)
		call(master, a.cert, syncReq{Op: "lanRelease"})
		// No membership means no policy. Never spin on a missing lease.
		check, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if hidden.step(check) != 0 || check.Err() != nil || bg.lan.policy != nil || hidden.bgHadPolicy || hidden.backgroundSeq == 0 {
			t.Fatal("released device retained a lease or lost its watch cursor")
		}
		wait, stop := context.WithTimeout(ctx, 200*time.Millisecond)
		defer stop()
		hidden.step(wait)
		if wait.Err() == nil {
			t.Fatal("released device repeated an immediate poll")
		}
		if len(call(master, adminKey, syncReq{Op: "lanPolicy"}).LAN.Rules) != 0 {
			t.Fatal("address reused with old grants")
		}
		enroll.Card.IP = call(master, a.cert, syncReq{Op: "lanAllocate"}).Address
		q.Base = call(master, a.cert, enroll).LAN.Revision
		call(master, adminKey, q)
	})
	out = call(master, a.cert, syncReq{Op: "pull"})
	t.Run("RemotePermissions", func(t *testing.T) {
		if _, err := exchange(ctx, master, adminKey, syncReq{Op: "remoteView", ID: id}); err == nil {
			t.Fatal("status visible by default")
		}
		if _, err := exchange(ctx, master, a.cert, syncReq{Op: "remoteAsk", ID: id, Kind: "restart"}); err == nil {
			t.Fatal("writer can issue remote requests")
		}
		watchCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		result := make(chan syncResp, 1)
		go func() {
			res, _ := exchange(watchCtx, master, a.cert, syncReq{Op: "watch", Sequence: out.Sequence, Snapshot: &remoteSnapshot{Level: "diagnostics", Count: 17}})
			result <- res
		}()
		for {
			h.Lock()
			ready := h.remote[id] != nil
			h.Unlock()
			if ready {
				break
			}
			if watchCtx.Err() != nil {
				t.Fatal("no snapshot")
			}
			time.Sleep(time.Millisecond)
		}
		if _, err := exchange(ctx, master, adminKey, syncReq{Op: "remoteAsk", ID: id, Kind: "shell"}); err == nil {
			t.Fatal("unknown request accepted")
		}
		res := call(master, adminKey, syncReq{Op: "remoteAsk", ID: id, Kind: "restart"})
		if res.Snapshot == nil || res.Snapshot.Count != 17 {
			t.Fatal("missing status")
		}
		req := (<-result).Request
		if req == nil || req.Kind != "restart" {
			t.Fatal("request not delivered")
		}
		a.remoteResponse(req)
		if a.status().RemotePending != nil {
			t.Fatal("not opted in")
		}
		a.remote.level = "diagnostics"
		a.remoteResponse(req)
		if a.status().RemotePending == nil {
			t.Fatal("local confirmation not requested")
		}
		if _, err := a.remoteConfirm(ctx, syncAction{Code: req.Nonce}); err != nil {
			t.Fatal(err)
		}
		if _, err := a.remoteConfirm(ctx, syncAction{Code: req.Nonce, Allow: true}); err == nil {
			t.Fatal("replayed confirmation")
		}
		a.remote = remoteControl{}
		h.Lock()
		h.receiveStatus(id, nil, time.Now().Unix())
		h.Unlock()
		if _, err := exchange(ctx, master, adminKey, syncReq{Op: "remoteView", ID: id}); err == nil {
			t.Fatal("data visible after opt-out")
		}
	})
	a.local.Pending = true
	must(a.record(out, "", false))
	t.Run("ResumeWatch", func(t *testing.T) {
		// Wait for a real authenticated long poll, then simulate Android
		// waking on the same network without a config or sequence change.
		a.remote.level = "diagnostics"
		m.agent = a
		m.network = networkID()
		oldGeneration := m.udpGeneration
		watchCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		done := make(chan struct{})
		go func() { defer close(done); a.run(watchCtx) }()
		defer func() {
			stop()
			<-done
			a.remote = remoteControl{}
			a.background = false
			m.agent = nil
			m.network = ""
			h.Lock()
			h.receiveStatus(id, nil, time.Now().Unix())
			h.Unlock()
		}()
		wait := func(previous *remoteSnapshot) *remoteSnapshot {
			t.Helper()
			for watchCtx.Err() == nil {
				h.Lock()
				var snapshot *remoteSnapshot
				if slot := h.remote[id]; slot != nil {
					snapshot = slot.snapshot
				}
				h.Unlock()
				if snapshot != nil && snapshot != previous {
					return snapshot
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatal("no fresh status within 5s")
			return nil
		}
		reader, writer := io.Pipe()
		exited := make(chan struct{})
		go func() { defer close(exited); a.visibilityLoop(reader) }()
		defer func() { writer.Close(); <-exited; reader.Close() }()
		setVisibility := func(value byte) {
			t.Helper()
			if _, err := writer.Write([]byte{value}); err != nil {
				t.Fatal(err)
			}
		}
		before := wait(nil)
		if before.Level != "diagnostics" {
			t.Fatal("missing interactive diagnostics")
		}
		setVisibility(0)
		hidden := wait(before)
		if hidden.Level != "status" {
			t.Fatal("background snapshot should be read-only")
		}
		if _, err := exchange(ctx, master, adminKey, syncReq{Op: "remoteAsk", ID: id, Kind: "speed"}); err == nil {
			t.Fatal("background speed request accepted")
		}
		m.refreshNetwork(ctx, true)
		updated := wait(hidden)
		setVisibility(1)
		resumed := wait(updated)
		if resumed.Level != "diagnostics" {
			t.Fatal("foreground permissions not restored")
		}
		writer.Close()
		if wait(resumed).Level != "status" {
			t.Fatal("lost visibility pipe did not downgrade")
		}
		if m.udpGeneration != oldGeneration {
			t.Fatal("screen wake reset forwarding")
		}
	})
	if _, e = a.action(ctx, syncAction{Action: "rename", Name: "  手机一  "}); e != nil {
		t.Fatal(e)
	}
	if newSyncAgent(m).status().Name != "手机一" {
		t.Fatal("name not persisted")
	}
	for _, q := range []syncReq{{Op: "rename", ID: "other", Name: "bad"}, {Op: "alias", ID: id, Name: "bad"}, {Op: "rename", Name: " "}} {
		if _, err := exchange(ctx, master, a.cert, q); err == nil {
			t.Fatal("unexpected rename", q.Op)
		}
	}
	r := call(master, adminKey, syncReq{Op: "alias", ID: id, Name: "工作手机"})
	if len(r.Devices) != 1 || r.Devices[0].Name != "手机一" || r.Devices[0].Alias != "工作手机" || r.Devices[0].ID != id || !r.Devices[0].Writer || r.Current.Version != 2 {
		t.Fatal("alias changed identity or history")
	}
	call(master, a.cert, syncReq{Op: "pull", deviceReport: deviceReport{LastSync: time.Now().Unix(), WebVersion: "12ab34cd56", RulesVersion: 3}})
	r = call(master, adminKey, syncReq{Op: "alias", ID: id})
	if r.Devices[0].Alias != "" || r.Devices[0].AppVersion == "" || r.Devices[0].CoreVersion == "" || r.Devices[0].LastSync == 0 || r.Devices[0].WebVersion != "12ab34cd56" || r.Devices[0].RulesVersion != 3 {
		t.Fatal("report or clear failed")
	}
	clientCfg, e := identity(phone, "client")
	must(e)
	tryRelay := func() error {
		l := lease{ctx: ctx, node: relay{Host: master.Host, Control: master.Control, Ports: []int{1, 65535}}}
		defer l.release()
		_, e := l.acquire(&client{cfg: clientCfg, dialer: net.Dialer{Timeout: 2 * time.Second}})
		return e
	}
	must(tryRelay())
	if _, e = exchange(ctx, master, a.cert, syncReq{Op: "push", Base: 1, Profile: &p}); e == nil {
		t.Fatal("stale write")
	}
	out = call(master, adminKey, syncReq{Op: "rollback", Base: 2, Version: 1})
	if out.Current.Version != 3 {
		t.Fatal("version")
	}
	out = call(master, a.cert, syncReq{Op: "pull"})
	must(a.record(out, "", false))
	if m.cfg.Web != c.Web || m.cfg.Interface != "auto" || m.cfg.Routes[0].Name != "first" {
		t.Fatal("local fields changed")
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		rh.Lock()
		ver := rh.data.current().Version
		rh.Unlock()
		if ver == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("mirror", ver)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Run("PeerHealth", func(t *testing.T) {
		if _, err := exchange(ctx, master, a.cert, syncReq{Op: "peerHealth"}); err == nil {
			t.Fatal("client impersonated a node")
		}
		if _, err := exchange(ctx, master, h.cert, syncReq{Op: "peerHealth"}); err == nil {
			t.Fatal("self probe accepted")
		}
		pctx, stop := context.WithTimeout(ctx, 4*time.Second)
		defer stop()
		go rh.healthLoop(pctx)
		for {
			res := call(replica, adminKey, syncReq{Op: "pull"})
			if len(res.Health) == 1 && res.Health[0].Success == 1 {
				break
			}
			if pctx.Err() != nil {
				t.Fatalf("replica probe failed: %+v", res.Health)
			}
			time.Sleep(30 * time.Millisecond)
		}
		go h.healthLoop(pctx)
		for {
			res := call(master, a.cert, syncReq{Op: "pull"})
			if len(res.Health) == 2 && res.Health[0].Success == 1 && res.Health[1].Success == 1 {
				break
			}
			if pctx.Err() != nil {
				t.Fatalf("missing directed measurements: %+v", res.Health)
			}
			time.Sleep(30 * time.Millisecond)
		}
	})
	copy := call(replica, a.cert, syncReq{Op: "pull"})
	if copy.Current.Version != 3 {
		t.Fatal("replica")
	}
	if _, e = exchange(ctx, replica, a.cert, syncReq{Op: "push", Base: 3, Profile: &p}); e == nil {
		t.Fatal("writable replica")
	}
	t.Run("ReplicaSetupSequence", func(t *testing.T) {
		// Keep a separate disconnected replica with the real registration.
		rh.Lock()
		stale := &syncHub{path: filepath.Join(t.TempDir(), "hub.json"), self: rh.self, owner: rh.owner, cert: rh.cert, data: rh.data, changed: make(chan struct{}), seen: map[string]int64{}, lastReplica: time.Now()}
		rh.Unlock()
		if !stale.trusted(id) {
			t.Fatal("missing member before setup")
		}
		before := stale.data.Sequence
		_, e := stale.handle(adminKey.Certificate[0], setup)
		must(e)
		if stale.data.Sequence != 0 || stale.trusted(id) || !stale.lastReplica.IsZero() {
			t.Fatal("setup retained old permissions")
		}
		res := call(master, adminKey, syncReq{Op: "revoke", ID: id})
		h.Lock()
		_, reserved := h.data.Addresses[id]
		reserved = reserved || h.data.LANKeys[id] != "" || len(h.data.LANRules) != 0
		h.Unlock()
		if reserved {
			t.Fatal("revoked member kept address")
		}
		if res.Sequence != before+1 {
			t.Fatalf("unexpected sequence %d -> %d", before, res.Sequence)
		}
		pull, stop := context.WithCancel(ctx)
		defer stop()
		go stale.mirrorLoop(pull)
		for deadline := time.Now().Add(3 * time.Second); ; {
			stale.Lock()
			seq, allowed := stale.data.Sequence, stale.trusted(id)
			stale.Unlock()
			if allowed {
				t.Fatal("stale permission revived")
			}
			if seq == res.Sequence {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("missing updated replica")
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	if _, e = exchange(ctx, master, a.cert, syncReq{Op: "pull"}); e == nil {
		t.Fatal("revocation")
	}
	if tryRelay() == nil {
		t.Fatal("revoked device still connected")
	}
	if b, e := os.ReadFile(h.path); e != nil || !json.Valid(b) {
		t.Fatal("hub store")
	}
}

func TestDeviceLabel(t *testing.T) {
	for _, tc := range []struct {
		input     string
		alias, ok bool
	}{
		{"  ", false, false}, {"  ", true, true}, {"我的电脑", false, true}, {"手机\n一", true, false},
		{strings.Repeat("机", 40), false, true}, {strings.Repeat("机", 41), true, false},
	} {
		if _, e := deviceLabel(tc.input, tc.alias); (e == nil) != tc.ok {
			t.Errorf("deviceLabel(%q) error %v", tc.input, e)
		}
	}
}

func TestOwnerNameLocalOnly(t *testing.T) {
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys")
	if e := os.Mkdir(keys, 0700); e != nil {
		t.Fatal(e)
	}
	if e := createIdentity(keys, "client"); e != nil {
		t.Fatal(e)
	}
	m := &manager{path: filepath.Join(dir, "client.json")}
	a := newSyncAgent(m)
	a.local = localSync{Nodes: []syncNode{{Host: "192.0.2.1"}}, Version: 7, Digest: "unchanged", Name: "Mac"}
	a.view.Owner = true
	if _, e := a.action(context.Background(), syncAction{Action: "rename", Name: "家用电脑"}); e != nil {
		t.Fatal(e)
	}
	b := newSyncAgent(m)
	if b.local.Name != "家用电脑" || b.local.Version != 7 || b.local.Digest != "unchanged" || b.status().SystemName == "" {
		t.Fatal("local metadata not preserved")
	}
}

func TestSyncDeviceLocalRouting(t *testing.T) {
	c, err := parseConfig([]byte(`{"mode":"client","web":"127.0.0.1:16380","interface":"wlan0","topologyMinutes":9,"routes":[{"name":"test","disabled":true,"listen":"127.0.0.1:22001","sharedListen":"127.0.0.1:22002","direct":""}],"relays":[{"host":"192.0.2.1","interface":"eth0","control":32000,"ports":[32001,32003]},{"host":"192.0.2.2","interface":"system","control":32000,"ports":[32001,32003]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	shared := sharedConfig(c)
	if err = validProfile(profile{Config: shared}); err != nil {
		t.Fatal(err)
	}
	if shared.Web != "" || shared.TopologyMinutes != 0 || shared.Interface != "" || shared.Relays[0].Interface != "" || shared.Routes[0].Listen != "127.0.0.1:22002" {
		t.Fatal("local settings escaped")
	}
	copy := cloneConfig(shared)
	copy.TopologyMinutes = 6
	if validProfile(profile{Config: copy}) == nil {
		t.Fatal("accepted remote probe interval")
	}
	shared.Relays[0], shared.Relays[1] = shared.Relays[1], shared.Relays[0]
	shared.Routes[0].Listen = "127.0.0.1:22003"
	merged := mergeLocal(shared, c)
	if merged.Interface != "wlan0" || merged.TopologyMinutes != 9 || merged.Relays[0].Interface != "system" || merged.Relays[1].Interface != "eth0" || merged.Routes[0].Listen != c.Routes[0].Listen || merged.Routes[0].SharedListen != "127.0.0.1:22003" {
		t.Fatal("remote change replaced local settings")
	}
	if configDigest(merged) != configDigest(shared) {
		t.Fatal("local override created sync loop")
	}
}

func TestSyncOfflineConflict(t *testing.T) {
	c, err := parseConfig([]byte(`{"mode":"client","web":"127.0.0.1:16380","routes":[{"name":"base","listen":"127.0.0.1:20001","disabled":true,"direct":""}]}`))
	if err != nil {
		t.Fatal(err)
	}
	m := &manager{ctx: context.Background(), path: filepath.Join(t.TempDir(), "client.json"), cfg: cloneConfig(c)}
	a := newSyncAgent(m)
	a.local = localSync{Nodes: []syncNode{{Host: "127.0.0.1", Control: 32000}}, Version: 4, Digest: configDigest(c)}
	m.cfg.Routes[0].Name = "offline"
	r := syncResp{Writer: true, Current: &revision{Version: 4, Profile: profile{Config: sharedConfig(c)}}, Nodes: a.local.Nodes}
	if err = a.record(r, "", true); err != nil || !a.status().Offline || a.status().Conflict || m.cfg.Routes[0].Name != "offline" {
		t.Fatal("unchanged replica discarded offline changes", err)
	}
	r.Current.Version = 3
	if a.record(r, "", true) == nil {
		t.Fatal("accepted stale replica")
	}
	r.Current.Version = 5
	r.Current.Profile.Config.Routes[0].Name = "remote"
	if err = a.record(r, "", false); err != nil || !a.status().Conflict || m.cfg.Routes[0].Name != "offline" || a.local.Version != 4 {
		t.Fatal("conflict not retained", err)
	}
}

func TestLegacyWriterProtection(t *testing.T) {
	cfg := config{Relays: []relay{{Control: 32000, ControlBackup: 31999}}, Routes: []route{{Name: "example"}}}
	d := registry{Nodes: []syncNode{{ControlBackup: 31999}}, History: []revision{{Profile: profile{Config: cfg}}}}
	for _, op := range []string{"push", "pair", "setup", "refreshNodes", "refreshBackups"} {
		q := syncReq{Op: op, Profile: &profile{}}
		if d.checkWriterSchema(q) == nil {
			t.Fatal("missing version", op)
		}
		q.CoreVersion = "1.1.17"
		if d.checkWriterSchema(q) == nil {
			t.Fatal("legacy overwrite", op)
		}
		q.CoreVersion = "1.2.0"
		if err := d.checkWriterSchema(q); err != nil {
			t.Fatal(op, err)
		}
	}
	for _, op := range []string{"pull", "watch", "pair", "rollback", "paths"} {
		if err := d.checkWriterSchema(syncReq{Op: op}); err != nil {
			t.Fatal(op, err)
		}
	}
	d.Devices = map[string]device{"legacy": {Pending: true, Proposal: &config{}}}
	if d.checkWriterSchema(syncReq{Op: "approve", ID: "legacy", ProfileSchema: currentProfileSchema}) == nil {
		t.Fatal("legacy proposal approved after upgrade")
	}
	cfg.Routes[0].Compress = true
	q := syncReq{Op: "push", deviceReport: deviceReport{CoreVersion: "1.2.0"}, Profile: &profile{}}
	if d.checkWriterSchema(q) == nil {
		t.Fatal("compression lost")
	}
	q.ProfileSchema = currentProfileSchema
	if err := d.checkWriterSchema(q); err != nil {
		t.Fatal(err)
	}
	if err := (registry{}).checkWriterSchema(syncReq{Op: "push"}); err != nil {
		t.Fatal(err)
	}
}

func TestSyncReconnectScope(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		reading, paused, command, enabled bool
		cancel, wake                      bool
	}{
		{"watch", true, false, false, true, true, true},
		{"write or backoff", false, false, false, true, false, true},
		{"paused", true, true, false, true, false, false},
		{"interactive", true, false, true, true, false, false},
		{"unpaired", true, false, false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			a := &syncAgent{wake: make(chan struct{}, 1), cancel: cancel, reading: tc.reading, pause: tc.paused, view: syncView{Enabled: tc.enabled}}
			if tc.command {
				a.commands++
			}
			a.reconnect()
			a.reconnect()
			if (ctx.Err() != nil) != tc.cancel || (len(a.wake) == 1) != tc.wake {
				t.Fatalf("canceled=%v wake=%d", ctx.Err(), len(a.wake))
			}
		})
	}
}

func TestStartupVisibility(t *testing.T) {
	for _, signals := range []string{"", "\x01\x00", "\x01\xff", "\x01"} {
		a := &syncAgent{background: true, wake: make(chan struct{}, 1)}
		a.visibilityLoop(strings.NewReader(signals))
		if !a.background {
			t.Fatal("startup pause or pipe loss must leave the core read-only")
		}
	}
}
