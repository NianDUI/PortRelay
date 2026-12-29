package core

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"math"
	"net"
	"time"
)

// An empty session ID is invalid on older exits. They close the probe
// without ever creating a target connection.
const probeVersion = "bond-speed-v1"
const probeDownload = 256 << 10

type exitSpeed struct {
	Unsupported                    bool `json:",omitempty"`
	At                             int64
	Up, Down, RTT, Jitter, Failure float64
	FailedAt                       int64
}

func exitID(cert string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(cert)))
}

func serveExitProbe(c net.Conn) {
	c.SetDeadline(time.Now().Add(15 * time.Second))
	if sendFrame(c, probeVersion) != nil {
		return
	}
	var ping [1]byte
	for i := byte(1); i <= 3; i++ {
		if _, err := io.ReadFull(c, ping[:]); err != nil || ping[0] != i {
			return
		}
		if _, err := c.Write(ping[:]); err != nil {
			return
		}
	}
	block := make([]byte, uploadBlock)
	for range probeDownload / uploadBlock {
		if _, err := c.Write(block); err != nil {
			return
		}
	}
	receiveUpload(c)
}

func receiveUpload(c net.Conn) {
	for i := 1; i <= uploadBlocks; i++ {
		if _, err := io.CopyN(io.Discard, c, uploadBlock); err != nil {
			return
		}
		if _, err := c.Write([]byte{byte(i)}); err != nil {
			return
		}
	}
}

func measureExit(ctx context.Context, c net.Conn) (v exitSpeed) {
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	var reply string
	if sendFrame(c, bondHello{Probe: probeVersion}) != nil || readFrame(c, &reply) != nil || reply != probeVersion {
		v.Unsupported = true
		return
	}
	var b [1]byte
	var prev float64
	for i := byte(1); i <= 3; i++ {
		start := time.Now()
		if _, err := c.Write([]byte{i}); err != nil {
			return
		}
		if _, err := io.ReadFull(c, b[:]); err != nil || b[0] != i {
			return
		}
		ms := time.Since(start).Seconds() * 1000
		v.RTT += ms / 3
		if i > 1 {
			v.Jitter += math.Abs(ms-prev) / 2
		}
		prev = ms
	}
	elapsed := startMeasurement()
	n, err := io.CopyN(io.Discard, c, probeDownload)
	if err != nil {
		return
	}
	v.Down = measuredMbps(n, elapsed())
	v.Up = uploadSample(ctx, c)
	if v.Down > 0 && v.Up > 0 {
		v.At = time.Now().Unix()
	}
	return
}

func (p *pool) probeExit(parent context.Context, cert string) exitSpeed {
	ctx, cancel := context.WithTimeout(parent, 22*time.Second)
	defer cancel()
	roots, err := exitRoots(cert)
	if err != nil || p.client.lease == nil {
		return exitSpeed{}
	}
	cl, err := p.client.lease.bondClient(ctx, p.client)
	if err != nil {
		return exitSpeed{}
	}
	c, err := p.dialTransport(ctx, roots, cl, false)
	if err != nil {
		return exitSpeed{}
	}
	return measureExit(ctx, c)
}

// Called with the meter locked. Keep the last working observation through
// intermittent failures; cold samples cannot override a different network.
func (b *capacity) learnExit(key string, v exitSpeed, now int64) {
	if b.exits == nil {
		b.exits = map[string]exitSpeed{}
	}
	old := b.exits[key]
	if v.Unsupported {
		if old.At == 0 {
			b.exits[key] = v
		}
		return
	}
	if v.At == 0 {
		old.Failure = .75*old.Failure + .25
		old.FailedAt = now
		b.exits[key] = old
		return
	}
	if old.At > 0 && now >= old.At && now-old.At < 7*speedDay {
		v.Up = .65*v.Up + .35*old.Up
		v.Down = .65*v.Down + .35*old.Down
		v.Failure = .75 * old.Failure
	}
	b.exits[key] = v
}

func (v exitSpeed) weight(now int64) float64 {
	if v.At <= 0 || now < v.At || now-v.At >= 7*speedDay || v.Up <= 0 || v.Down <= 0 {
		return 0
	}
	return 1 / (1 + float64(now-v.At)/(7*speedDay))
}
func (v exitSpeed) score() float64 {
	return (1 - v.Failure) / (1 + (v.RTT+2*v.Jitter)/1000)
}
