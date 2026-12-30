package core

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"sync"
	"time"
)

// Both endpoints run the same bounded sliding window in each direction.
// Only the session loop changes the window or decides where bytes are sent.
const bondRoute = "portrelay-bond-v1"
const bondBlock = 16384
const bondWindow = 96
const bondAckGroup = 8

// A surviving lane can carry a full outbound data window while acknowledging
// the entire opposite window, including the delivery barrier's extra blocks.
const bondQueueSize = bondWindow + (bondWindow + bondAckGroup - 1)
const bondAck = ^uint32(0)

type bondHello struct {
	Coordinate bool    `json:"coordinate,omitempty"`
	Egress     float64 `json:"egress,omitempty"`
	dedicated  bool
	Probe      string `json:"probe,omitempty"`
	Packed     bool   `json:"deflate1,omitempty"`

	Role            bulkRole `json:"role,omitempty"`
	Stable          string
	Reserve         int
	ID, Route, Host string
	Bulk            bool
	Prefer          string
	Join            bool
	Mbps            float64
}
type bondLane struct {
	node        *exitEgress
	hint        float64
	epoch       int64
	ready       time.Time
	uploadAck   time.Time
	windowBytes int
	sampleStart time.Time
	sampleBytes int
	credit      float64
	reduceAfter time.Time
	packed      bool
	reported    time.Time
	timing      bondQuality
	role        bulkRole
	progress    time.Time
	reserve     float64
	ackBytes    int64
	lastAck     time.Time
	net.Conn
	host            string
	meter           *capacity
	out             chan chunk
	done            chan struct{}
	flushed         chan struct{}
	inFlight        int
	rtt             time.Duration
	rate            float64
	sent            int
	share, finish   float64
	retryAfter      time.Time
	measuredUpload  bool
	preferred, bulk bool
}
type bondEvent struct {
	lane *bondLane
	chunk
	ack, failed bool
	early       bool
}
type pendingBlock struct {
	original *bondLane
	chunk
	lane *bondLane
	at   time.Time
}
type bondSession struct {
	hop    func(acked int, busy time.Duration, failure error)
	demand chan int
	ctx    context.Context
	cancel context.CancelFunc
	joins  chan *bondLane
	events chan bondEvent
	local  net.Conn
	f      *flow
}

func newBond(ctx context.Context, local net.Conn, f *flow) *bondSession {
	ctx, cancel := context.WithCancel(ctx)
	return &bondSession{demand: make(chan int, 1), ctx: ctx, cancel: cancel, joins: make(chan *bondLane), events: make(chan bondEvent, 32), local: local, f: f}
}
func newLane(conn net.Conn, h bondHello, m *capacity) *bondLane {
	rate := h.Mbps
	if rate <= 0 || rate > 100000 {
		rate = 4
	}
	reserve := 0.
	if h.Host == h.Stable && h.Host != h.Prefer && h.Reserve > 0 && h.Reserve < 100 {
		reserve = float64(h.Reserve) / 100
	}
	if h.Packed {
		conn = &packedConn{Conn: conn, meter: m}
	}
	return &bondLane{packed: h.Packed, role: h.Role, reserve: reserve, share: h.Mbps, bulk: h.Bulk, preferred: h.Prefer == h.Host, Conn: conn, host: h.Host, meter: m, out: make(chan chunk, bondQueueSize), done: make(chan struct{}), flushed: make(chan struct{}), rtt: 300 * time.Millisecond, rate: rate * 125000}
}
func (s *bondSession) emit(e bondEvent) {
	select {
	case s.events <- e:
	case <-s.ctx.Done():
	case <-e.lane.done:
	}
}
func (s *bondSession) readLane(l *bondLane) {
	defer s.emit(bondEvent{lane: l, failed: true})
	var hdr [12]byte
	for {
		if _, err := io.ReadFull(l, hdr[:]); err != nil {
			return
		}
		e := bondEvent{lane: l}
		e.seq = binary.BigEndian.Uint64(hdr[:])
		n := binary.BigEndian.Uint32(hdr[8:])
		if n == bondAck {
			e.ack = true
		} else {
			if n > bondBlock {
				return
			}
			e.data = make([]byte, n)
			if _, err := io.ReadFull(l, e.data); err != nil {
				return
			}
		}
		s.emit(e)
	}
}
func (s *bondSession) writeLane(l *bondLane) {
	defer s.emit(bondEvent{lane: l, failed: true})
	defer close(l.flushed)
	for {
		select {
		case <-l.done:
			return
		case c, ok := <-l.out:
			if !ok {
				return
			}
			b := c.packet(nil)
			if c.data == nil {
				binary.BigEndian.PutUint32(b[8:], bondAck)
			}
			l.SetWriteDeadline(time.Now().Add(6 * time.Second))
			if _, err := l.Write(b); err != nil {
				return
			}
		}
	}
}
func (s *bondSession) input(out chan<- chunk) {
	var seq uint64
	buf := make([]byte, bondBlock)
	for {
		n, err := s.local.Read(buf)
		if n > 0 {
			select {
			case out <- chunk{seq, append([]byte(nil), buf[:n]...)}:
			case <-s.ctx.Done():
				return
			}
			seq++
		}
		if err != nil {
			if err != io.EOF {
				s.cancel()
				return
			}
			select {
			case out <- chunk{seq, []byte{}}:
			case <-s.ctx.Done():
			}
			return
		}
	}
}

// Approximate arrival time using the observed ACK delay and queued bytes.
// Probe new paths and distribute backlog without waiting on the slowest one.
func bestLane(lanes map[string]*bondLane, n int) *bondLane {
	if len(lanes) > 1 {
		for _, l := range lanes {
			if l.bulk && (n >= 2048 || l.role.tier() != 1) {
				return bulkLane(lanes, n)
			}
		}
	}
	var best *bondLane
	var cost float64
	for _, l := range lanes {
		if laneFull(l) {
			continue
		}
		v := l.rtt.Seconds()/2 + float64(l.inFlight+n)/l.rate
		if l.node != nil && len(lanes) > 1 {
			v /= l.direction(time.Now(), false)
		}
		if l.sent == 0 {
			v = 0
		}
		if best == nil || v < cost {
			best, cost = l, v
		}
	}
	return best
}

// A delivery barrier can wait behind a missing block on a different lane.
// Give a progressing lane time to drain, but bound a permanently missing ACK.
func (p *pendingBlock) expired(now time.Time) bool {
	l := p.lane
	if l == nil {
		return false
	}
	limit := min(12*time.Second, max(4*time.Second, 4*l.rtt))
	age := now.Sub(p.at)
	return age > limit && (now.Sub(l.progress) > limit || age > 2*limit)
}

func (s *bondSession) run(first *bondLane) {
	lanes := map[string]*bondLane{}
	pending := map[uint64]*pendingBlock{}
	waiting := map[uint64]bondEvent{}
	var base, next, expected uint64
	var sentFin, gotFin bool
	var lastUpload *bondLane
	var drain func()
	if s.f != nil {
		if stream, ok := first.transport().(*pooledStream); ok {
			drain = stream.drain
		}
	}
	var send policy
	if s.f != nil && s.f.route != nil {
		send = s.f.route.Policy
	}
	lo, hi := send.uploadRange()
	adaptive := send.Upload == "adaptive" && send.Mode != "off" && send.Traffic != "small"
	send.UploadPaths = lo
	var trial uploadTrial
	primaryOnly := adaptive && lo == 1 && hi > 1
	var confirmed [bondWindow]int
	var emptySince, nextHelper, nextExpand time.Time
	input := make(chan chunk, 2)
	go s.input(input)
	// Backend backpressure must never stall ACK processing in the reverse direction.
	deliver := make(chan bondEvent)
	completed := make(chan error)
	go func() {
		for {
			select {
			case <-s.ctx.Done():
				return
			case item := <-deliver:
				var err error
				if len(item.data) == 0 {
					if cw, ok := s.local.(interface{ CloseWrite() error }); ok {
						err = cw.CloseWrite()
					}
				} else {
					_, err = s.local.Write(item.data)
				}
				select {
				case completed <- err:
				case <-s.ctx.Done():
					return
				}
			}
		}
	}()
	writing := false
	attach := func(l *bondLane) {
		if lanes[l.host] != nil || len(lanes) >= 8 {
			close(l.done)
			l.Close()
			return
		}
		for _, peer := range lanes {
			peer.finish = 0
			if !adaptive {
				peer.ackBytes = 0
			}
			peer.lastAck = time.Time{}
		}
		if l.packed && s.f != nil {
			s.f.mu.Lock()
			s.f.packed = true
			s.f.mu.Unlock()
			l.Conn.(*packedConn).saved = &s.f.saved
		}
		lanes[l.host] = l
		if s.f != nil {
			s.f.pathUpdate(l.host, 0, 0, true)
		}
		go s.readLane(l)
		go s.writeLane(l)
	}
	drop := func(l *bondLane) {
		delete(lanes, l.host)
		if primaryOnly && (trial.helper == l || lastUpload == l) {
			trial = uploadTrial{pending: trial.pending, hold: time.Now().Add(quietPeriod)}
			send.UploadPaths = lo
		}
		if lastUpload == l {
			lastUpload = nil
		}
		close(l.done)
		go l.Close()
		if s.f != nil {
			s.f.pathUpdate(l.host, 0, 0, false)
		}
		for _, p := range pending {
			if p.lane == l {
				p.lane = nil
			}
		}
		if len(lanes) == 0 {
			emptySince = time.Now()
		}
	}
	ack := func(l *bondLane, seq uint64) {
		if lanes[l.host] != l {
			return
		}
		select {
		case l.out <- chunk{seq: seq}:
		default:
			drop(l)
		}
	}
	attach(first)
	defer func() {
		s.cancel()
		for _, l := range lanes {
			drop(l)
		}
	}()
	stop := context.AfterFunc(s.ctx, func() { s.local.Close() })
	defer stop()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		var wake <-chan time.Time
		for i := base; i < next; i++ {
			p := pending[i]
			if p == nil || p.lane != nil {
				continue
			}
			var l *bondLane
			if s.f != nil && s.f.route != nil {
				var probe *uploadTrial
				if primaryOnly && trial.baseline > 0 && p.original == nil {
					probe = &trial
				}
				l = uploadLane(lanes, len(p.data), send, time.Now(), lastUpload, probe)
			} else {
				l = bestLane(lanes, len(p.data))
				if s.hop != nil && p.original != nil && l == p.original && len(lanes) > 1 && time.Now().Before(l.retryAfter) {
					l = nil
				}
			}
			// A lost delivery barrier can hold all surviving lanes' ACKs.
			// Permit just the oldest retransmission past the byte window.
			// Keep queue space for ACKs and never block the session loop.
			if l == nil && i == base && !p.at.IsZero() {
				for _, peer := range lanes {
					if (p.original == nil || !time.Now().Before(peer.retryAfter)) && len(peer.out) < bondWindow && (l == nil || peer.rtt < l.rtt) {
						l = peer
					}
				}
			}
			if l == nil {
				var earliest time.Time
				for _, peer := range lanes {
					if !peer.ready.IsZero() && (earliest.IsZero() || peer.ready.Before(earliest)) {
						earliest = peer.ready
					}
				}
				if !earliest.IsZero() {
					if !time.Now().Before(earliest) {
						for _, peer := range lanes {
							if !peer.ready.After(earliest) {
								peer.ready = time.Time{}
							}
						}
					}
					if timer == nil {
						timer = time.NewTimer(time.Until(earliest))
					} else {
						timer.Reset(time.Until(earliest))
					}
					wake = timer.C
				}
				break
			}
			p.at = time.Now()
			testingHelper := primaryOnly && trial.baseline > 0 && lastUpload != nil && lastUpload.tier(p.at) < 4 && !l.preferred && !p.at.Before(lastUpload.retryAfter)
			if !testingHelper && (s.hop != nil || s.f != nil) && len(p.data) > 0 && (!adaptive || !lastUpload.keepUpload(l, p.at)) {
				lastUpload = l
			}
			p.lane = l
			l.sent++
			if l.node != nil && len(p.data) > 0 {
				l.pace(p.at, len(p.data))
			}
			if l.inFlight == 0 {
				l.progress = p.at
				if hi > lo && (l.sampleStart.IsZero() || p.at.Sub(l.uploadAck) > time.Second) {
					l.sampleStart, l.sampleBytes = p.at, 0
				}
			}
			l.inFlight += len(p.data)
			l.out <- p.chunk
		}
		var ready chan bondEvent
		if _, ok := waiting[expected]; ok && !writing && !gotFin {
			ready = deliver
		}
		var feed <-chan chunk
		if next-base < bondWindow && !sentFin {
			feed = input
		}
		select {
		case <-s.ctx.Done():
			return
		case <-wake:
		case ready <- waiting[expected]:
			writing = true
		case err := <-completed:
			if err != nil {
				return
			}
			writing = false
			item := waiting[expected]
			if len(item.data) == 0 {
				gotFin = true
			}
			if s.f != nil {
				if !item.lane.packed {
					item.lane.meter.add(time.Now().Unix(), len(item.data), false)
				}
				s.f.pathUpdate(item.lane.host, 0, len(item.data), lanes[item.lane.host] == item.lane)
			}
			if !item.early {
				ack(item.lane, expected)
			}
			delete(waiting, expected)
			expected++
		case l := <-s.joins:
			attach(l)
		case c := <-feed:
			trial.pending += len(c.data)
			pending[c.seq] = &pendingBlock{chunk: c}
			next++
			sentFin = len(c.data) == 0
		case now := <-tick.C:
			if drain != nil && max(s.f.upload.Load(), s.f.download.Load()) >= 512<<10 {
				drain()
				drain = nil
			}
			if s.hop != nil && len(lanes) < 2 && !now.Before(nextHelper) {
				demand := 0
				stalled := lastUpload != nil && lastUpload.inFlight > 0 && now.Sub(lastUpload.progress) >= max(uploadStall, 3*lastUpload.rtt)
				if len(lanes) == 0 || stalled {
					demand = 1
				} else if trial.pending >= 4*bondBlock && !now.Before(nextExpand) {
					demand = 2
				}
				if demand != 0 {
					select {
					case s.demand <- demand:
						nextExpand = now.Add(2500 * time.Millisecond)
						if demand == 1 {
							nextHelper = nextExpand
						}
					default:
					}
				}
			}
			if hi > lo {
				old := send.UploadPaths
				pressure := next-base >= bondWindow/2 || len(input) == cap(input) || lastUpload != nil && laneFull(lastUpload)
				active := 0
				for _, lane := range lanes {
					if now.Before(lane.retryAfter) || lane.tier(now) == 4 {
						continue
					}
					if primaryOnly {
						if lane.windowBytes >= 2*bondBlock && !lane.uploadAck.Before(trial.start) {
							active++
						}
					} else if !trial.waiting || lane.uploadAck.After(trial.start) {
						active++
					}
				}
				pressure = pressure || trial.pending >= 4*bondBlock
				if primaryOnly {
					previous := trial.start
					send.UploadPaths = trial.primaryStep(now, old, hi, active, pressure)
					if previous != trial.start {
						for _, lane := range lanes {
							lane.windowBytes = 0
							if send.UploadPaths != old {
								lane.finish = 0
							}
						}
					}
				} else {
					send.UploadPaths = trial.step(now, old, lo, hi, active, pressure)
				}
				if old != send.UploadPaths {
					s.f.laneChanged(fmt.Sprintf("自动上传路径上限 %d → %d", old, send.UploadPaths))
				}
			}
			requested := send.UploadPaths
			if primaryOnly {
				requested = trial.demand(send.UploadPaths, hi)
			}
			if send.Upload == "adaptive" && (requested > 1 || adaptive && len(lanes) > 1) && next > base {
				select {
				case s.demand <- requested:
				default:
				}
			}
			if (s.f != nil || s.hop != nil) && len(lanes) > 1 {
				if head := pending[base]; head != nil {
					stalled := head.lane
					if head.retryHead(lanes, now) && s.f != nil {
						count := 0
						if adaptive {
							count = trial.isolate(pending, base, next, stalled, now)
							send.UploadPaths = lo
							if stalled == lastUpload {
								lastUpload = nil
							}
						}
						if s.f.route != nil && s.f.route.stats != nil {
							m := s.f.route.stats
							m.Lock()
							m.bondQualityLocked(stalled.host, now.Unix()).retryAfter = stalled.retryAfter
							m.Unlock()
							s.f.laneChanged(stalled.host + " 上传无进展，重发首个未确认块")
						}
						if count > 0 {
							s.f.laneChanged(fmt.Sprintf("%s 上传降权 15 秒，迁移 %d 个未确认块", stalled.host, count))
						}
					}
				}
			}
			if len(lanes) == 0 && now.Sub(emptySince) > 12*time.Second {
				return
			}
			for _, p := range pending {
				if p.lane != nil && len(lanes) == 1 && s.f != nil && now.Sub(p.lane.progress) >= uploadStall && p.lane.tier(now) == 4 {
					select {
					case s.f.boost <- struct{}{}:
					default:
					}
				}
				if p.expired(now) {
					if s.hop != nil && p.lane == first && first.inFlight > 0 && !sentFin && !gotFin {
						s.hop(0, 0, fmt.Errorf("确认超时，待确认 %d 字节，上次进展距今 %v", first.inFlight, now.Sub(first.progress).Round(time.Millisecond)))
					}
					if s.f != nil && s.f.route != nil && s.f.route.stats != nil {
						m := s.f.route.stats
						m.Lock()
						m.bondQualityLocked(p.lane.host, now.Unix()).retryAfter = now.Add(15 * time.Second)
						m.Unlock()
					}
					drop(p.lane)
				}
			}
		case e := <-s.events:
			l := e.lane
			if lanes[l.host] != l {
				continue
			}
			if e.failed {
				if s.hop != nil && l == first && !sentFin && !gotFin && l.inFlight > 0 {
					s.hop(0, 0, fmt.Errorf("主线路中断，待确认 %d 字节", l.inFlight))
				}
				drop(l)
				continue
			}
			if e.ack {
				p := pending[e.seq]
				if p == nil || p.lane != l && p.original != l {
					continue
				}
				// A barrier ACK can arrive on either copy. Return credit exactly
				// once to the current sender, never sample ambiguous retransmission RTTs.
				if p.original == nil {
					elapsed := max(time.Since(p.at), time.Millisecond)
					l.rtt = (7*l.rtt + elapsed) / 8
					if len(p.data) > 0 && time.Since(l.reported) >= 500*time.Millisecond {
						l.reported = time.Now()
						l.timing.observeRTT(l.reported.Unix(), elapsed.Seconds()*1000)
						if s.f != nil && s.f.route != nil && s.f.route.stats != nil {
							stats := s.f.route.stats
							stats.Lock()
							stats.bondQualityLocked(l.host, l.reported.Unix()).observeRTT(l.reported.Unix(), elapsed.Seconds()*1000)
							stats.Unlock()
						}
					}
					if len(p.data) > 1024 {
						l.rate = .85*l.rate + .15*float64(l.inFlight)/elapsed.Seconds()
					}
				}
				if l.node != nil {
					l.node.record(time.Now(), len(p.data), false)
				}
				trial.pending -= len(p.data)
				if hi > lo {
					if primaryOnly {
						confirmed[e.seq%bondWindow] = len(p.data)
					} else {
						trial.bytes += len(p.data)
					}
					if p.original == nil && len(p.data) > 0 {
						l.uploadAck = time.Now()
						if primaryOnly {
							l.windowBytes += len(p.data)
						}
						l.observeUpload(s.f.route.stats, l.uploadAck, len(p.data))
					}
				}
				if s.hop != nil && l == first && len(p.data) > 0 && p.original == nil {
					s.hop(len(p.data), time.Since(l.progress), nil)
				}
				l.progress = time.Now()
				if p.original == nil {
					l.adjustCredit(l.progress, len(p.data))
				}
				if p.lane != nil {
					p.lane.inFlight -= len(p.data)
				}
				if len(p.data) >= 2048 {
					l.ackBytes += int64(len(p.data))
					l.lastAck = time.Now()
				}
				if s.f != nil {
					if !l.packed {
						l.meter.add(time.Now().Unix(), len(p.data), true)
					}
					s.f.pathUpdate(l.host, len(p.data), 0, true)
				}
				delete(pending, e.seq)
				for base < next && pending[base] == nil {
					if primaryOnly {
						n := confirmed[base%bondWindow]
						trial.bytes += n
						trial.delivered += int64(n)
						confirmed[base%bondWindow] = 0
					}
					base++
				}
			} else {
				// Release path credit as soon as a block is buffered. Hold one ACK
				// in each group until delivery so a stalled local writer still
				// backpressures the sender. The oldest outstanding sequence is at
				// most seven blocks ahead of expected. FIN always waits for delivery.
				if e.seq >= expected+bondWindow+bondAckGroup-1 {
					return
				}
				if e.seq >= expected {
					if _, duplicate := waiting[e.seq]; l.node != nil && !duplicate {
						l.node.record(time.Now(), len(e.data), true)
					}
					if e.seq%bondAckGroup != 0 && len(e.data) > 0 {
						e.early = true
						ack(l, e.seq)
					}
					waiting[e.seq] = e
				} else {
					ack(l, e.seq)
				}
			}
		}
		if sentFin && gotFin && base == next {
			// Flush final ACK before closing the underlying TLS streams.
			for _, l := range lanes {
				close(l.out)
			}
			for _, l := range lanes {
				select {
				case <-l.flushed:
				case <-s.ctx.Done():
					return
				}
			}
			return
		}
	}
}

var exitSessions sync.Map
var errSessionEnded = errors.New("聚合会话已结束")

func serveBondStream(conn net.Conn, owner string, targets map[string]string) {
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	var h bondHello
	if readFrame(conn, &h) != nil {
		return
	}
	if h.Probe == probeVersion && h.ID == "" && h.Route == "" {
		serveExitProbe(conn)
		return
	}
	if len(h.ID) != 64 || len(h.Host) > 255 || h.Host == "" || targets[h.Route] == "" {
		return
	}

	key := struct{ owner, id, route string }{owner, h.ID, h.Route}
	lane := newLane(conn, h, nil)
	if h.Coordinate {
		release := bindEgress(lane, owner, h)
		defer release()
	}
	var ack any = true
	if h.Packed {
		ack = "deflate1"
	}
	if h.Join {
		v, ok := exitSessions.Load(key)
		if !ok {
			sendFrame(conn, false)
			return
		}
		s := v.(*bondSession)
		if sendFrame(conn, ack) != nil {
			return
		}
		conn.SetDeadline(time.Time{})
		select {
		case s.joins <- lane:
		case <-s.ctx.Done():
			return
		}
		select {
		case <-lane.done:
		case <-s.ctx.Done():
		}
		return
	}
	backend, err := net.DialTimeout("tcp", targets[h.Route], timeout)
	if err != nil {
		return
	}
	defer backend.Close()
	s := newBond(context.Background(), backend, nil)
	defer s.cancel()
	if _, loaded := exitSessions.LoadOrStore(key, s); loaded {
		return
	}
	defer exitSessions.Delete(key)
	if sendFrame(conn, ack) != nil {
		return
	}
	conn.SetDeadline(time.Time{})
	s.run(lane)
}
func exitRoots(cert string) (*x509.CertPool, error) {
	der, err := base64.StdEncoding.DecodeString(cert)
	if err != nil {
		return nil, err
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(c)
	return roots, nil
}

type pathView struct {
	Host             string `json:"host"`
	Active           bool   `json:"active"`
	Up, Down         int64
	UpRate, DownRate int64
	prevUp, prevDown int64
	at               time.Time
}

func (f *flow) pathUpdate(host string, up, down int, active bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.paths == nil {
		f.paths = map[string]*pathView{}
	}
	v := f.paths[host]
	if v == nil {
		v = &pathView{Host: host, at: time.Now()}
		f.paths[host] = v
	}
	v.Active = active
	v.Up += int64(up)
	v.Down += int64(down)
}
func (f *flow) pathViews(now time.Time) []pathView {
	var out []pathView
	for _, v := range f.paths {
		if dt := now.Sub(v.at).Seconds(); dt >= .45 {
			v.UpRate = int64(float64(v.Up-v.prevUp) / dt)
			v.DownRate = int64(float64(v.Down-v.prevDown) / dt)
			v.prevUp, v.prevDown, v.at = v.Up, v.Down, now
		}
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out
}

// A warm connection is authenticated at both hops but has no target socket.
// Keep at most one per route and relay, only on demand.
type warmLane struct {
	transport bondTransport
	sync.Mutex
	conn    net.Conn
	filling chan struct{}
	started time.Time
	until   time.Time
	failed  time.Time
}

func (p *pool) dialTransport(ctx context.Context, roots *x509.CertPool, cl *client, multiplex bool) (*tls.Conn, error) {
	outer, err := cl.connect(ctx, int(cl.current.Load()), bondRoute)
	if err != nil {
		if l := p.client.lease; l != nil && ctx.Err() == nil {
			if _, targetFailure := err.(targetError); !targetFailure {
				l.Lock()
				if l.selected == cl {
					l.release()
				}
				l.Unlock()
			}
		}
		return nil, err
	}
	cfg := cl.cfg.Clone()
	cfg.RootCAs = roots
	cfg.NextProtos = nil
	if multiplex {
		cfg.NextProtos = []string{bondMuxProtocol}
	}
	inner := tls.Client(outer, cfg)
	if err = inner.HandshakeContext(ctx); err != nil {
		outer.Close()
		return nil, err
	}
	return inner, nil
}
func (w *warmLane) discard(c net.Conn) {
	w.Lock()
	defer w.Unlock()
	if w.conn == c {
		w.conn = nil
		go c.Close()
	}
}
func (p *pool) warmBond(roots *x509.CertPool, w *warmLane) {
	w.Lock()
	lease := p.client.lease
	if w.transport.ready() || w.conn != nil || w.filling != nil || lease == nil || lease.ctx.Err() != nil || time.Since(w.started) < 4*time.Second || time.Since(w.failed) < 30*time.Second {
		w.Unlock()
		return
	}
	w.started = time.Now()
	ready := make(chan struct{})
	w.filling = ready
	w.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(lease.ctx, 8*time.Second)
		defer cancel()
		c, err := p.openBond(ctx, roots, w)
		w.Lock()
		defer w.Unlock()
		w.filling = nil
		defer close(ready)
		if err != nil {
			return
		}
		if lease.ctx.Err() != nil {
			go c.Close()
			return
		}
		w.conn = c
		w.until = time.Now().Add(10 * time.Second)
		go func() {
			timer := time.NewTimer(10 * time.Second)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-lease.ctx.Done():
			}
			w.discard(c)
		}()
	}()
}

// Transfer a prepared connection exactly once. If a handshake is already in
// flight, wait for its result instead of opening a competing connection.
func (w *warmLane) take(ctx context.Context) (net.Conn, error) {
	w.Lock()
	if ready := w.filling; ready != nil {
		w.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ready:
		}
		w.Lock()
	}
	defer w.Unlock()
	c := w.conn
	w.conn = nil
	if c != nil && time.Now().After(w.until) {
		go c.Close()
		c = nil
	}
	return c, nil
}
func (p *pool) dialBond(ctx context.Context, roots *x509.CertPool, h bondHello) (*bondLane, error) {
	ctx, cancel := context.WithTimeout(ctx, 9*time.Second)
	defer cancel()
	w := &p.warm
	if h.dedicated {
		w = &p.bulkWarm
	}
	c, err := w.take(ctx)
	if err != nil {
		return nil, err
	}
	if c == nil {
		c, err = p.openBond(ctx, roots, w)
		if err != nil {
			return nil, err
		}
	}
	if stream, ok := c.(*pooledStream); ok && h.dedicated {
		stream.drain = nil
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	h.Role = p.BulkRole
	h.Host = p.Host
	// Optional hints are ignored by older exits.
	u := p.usage(time.Now().Unix())
	if p.Mode == "off" {
		h.Coordinate = false
	}
	if h.Coordinate {
		h.Egress = u.Egress.Total
	}
	h.Mbps = max(0, u.Limit-u.Down) * max(0, 1-u.Penalty*runningRules.Load().FailureWeight)
	if h.Role.tier() != 1 {
		h.Bulk = true
	}
	deadline, _ := ctx.Deadline()
	c.SetDeadline(deadline)
	var ok bool
	if err = sendFrame(c, h); err == nil {
		var reply json.RawMessage
		err = readFrame(c, &reply)
		if err == nil {
			switch string(reply) {
			case "true":
				ok = true
				h.Packed = false
			case "false":
			case `"deflate1"`:
				ok = h.Packed
			default:
				err = errors.New("无效的聚合出口响应")
			}
		}
	}
	if h.Join && err == nil && !ok {
		c.Close()
		return nil, errSessionEnded
	}
	if err != nil || !ok || !stop() {
		c.Close()
		return nil, fmt.Errorf("聚合出口握手失败: %v", err)
	}
	c.SetDeadline(time.Time{})
	lane := newLane(c, h, p.meter)
	lane.hint = h.Egress
	return lane, nil
}
func (r *routeState) bond(ctx context.Context, local net.Conn, ordered []*pool, large bool) bool {
	f := currentFlow(ctx)
	if f == nil {
		return false
	}
	roots, err := exitRoots(r.Policy.ExitCert)
	if err != nil {
		return false
	}
	var id [32]byte
	if _, err = rand.Read(id[:]); err != nil {
		return false
	}
	h := bondHello{dedicated: large || r.stats.uploadUntil.Load() > time.Now().Unix(), Packed: r.Compress, Bulk: r.Policy.Large == "bandwidth" || r.Policy.LargeNode != "" && r.Policy.LargeNode != "auto", Prefer: r.Policy.LargeNode, ID: hex.EncodeToString(id[:]), Route: r.ServerRoute}
	h.Coordinate = r.Policy.Mode == "learn" && r.Policy.Upload == "adaptive" && r.Policy.Traffic != "small"
	if h.Route == "" {
		h.Route = r.Name
	}
	var peers []*pool
	for _, p := range ordered {
		if p.Type == "tcp" || p.client.lease == nil {
			continue
		}
		p.warm.Lock()
		recent := time.Since(p.warm.failed) < 30*time.Second
		p.warm.Unlock()
		if !recent {
			peers = append(peers, p)
		}
	}
	if len(peers) == 0 {
		return false
	}
	primary := peers[0]
	n := r.Policy.Paths
	if n == 0 {
		n = 3
	}
	// Prepare only the selected candidates, concurrently with the primary.
	// The exit does not open the destination until it receives a session ID.
	candidates := r.bondCandidates(primary, peers, n)
	if r.Policy.Small == "stable" || r.Policy.SmallNode != "" && r.Policy.SmallNode != "auto" {
		stable := r.stablePeer(candidates)
		h.Stable = stable.Host
		h.Reserve = defaults.overlay(stable.tuning).Reserve
	}
	if r.Policy.Mode != "off" && r.Policy.Traffic != "small" {
		if !h.dedicated && r.Policy.Upload == "adaptive" {
			primary.warmBond(roots, &primary.bulkWarm)
		}
		for _, p := range candidates[1:] {
			if p.BulkRole != roleBackup {
				p.warmBond(roots, &p.bulkWarm)
			}
		}
	}
	start := time.Now()
	first, err := r.openMeasuredLane(ctx, primary, roots, h)
	trace(ctx, primary.Host+" 聚合出口"+muxNote(first), start, err)
	if err != nil {
		if ctx.Err() != nil {
			return true
		}
		primary.warm.Lock()
		primary.warm.failed = time.Now()
		primary.warm.Unlock()
		return false
	}
	label := "聚合 " + first.host
	finish := r.stats.begin(label)
	defer finish()
	f.mu.Lock()
	boost := make(chan struct{}, 1)
	if r.Policy.Traffic != "small" {
		f.boost = boost
	}
	f.node = primary
	f.class.last = time.Now()
	f.confirmEntry()
	f.connected = time.Now().UnixMilli()
	f.transport = "TCP/TLS"
	f.label.Store(label)
	f.peer = first.RemoteAddr().String()
	f.mu.Unlock()
	s := newBond(ctx, counted{true, nil, f, local, r.stats}, f)
	h.Join = true
	h.dedicated = true
	go s.managePaths(ctx, roots, h, first, candidates, boost, large, peers...)
	s.run(first)
	if r.Policy.Traffic != "small" && r.Policy.Mode != "off" && max(f.download.Load(), f.upload.Load()) >= 256<<10 && ctx.Err() == nil {
		for _, p := range candidates {
			if p.BulkRole != roleBackup {
				p.warmBond(roots, &p.bulkWarm)
			}
		}
	}
	return true
}

func (l *bondLane) transport() net.Conn {
	if pc, ok := l.Conn.(*packedConn); ok {
		return pc.Conn
	}
	return l.Conn
}
func muxNote(l *bondLane) string {
	if l != nil {
		if c, ok := l.transport().(*pooledStream); ok {
			if c.reused {
				return " · 复用"
			}
			return " · 新通道"
		}
	}
	return ""
}
