// Package lan provides an opt-in WireGuard network in user space.
// The kernel routing table and system VPN are never modified.
package lan

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

type Peer struct{ IP, PublicKey, Endpoint string }
type Port struct {
	Peer          string
	Local, Remote uint16
	UDP, Share    bool
}
type Config struct {
	Assist  bool `json:",omitempty"`
	Managed bool `json:",omitempty"`
	Enabled bool
	IP      string
	Listen  uint16
	Peers   []Peer
	Ports   []Port
}
type Network struct {
	ctx       context.Context
	approved  []Port
	child     *Network
	adapter   *serviceInterface
	listeners []io.Closer
	cancel    context.CancelFunc
	dev       *device.Device
	stack     *netstack.Net
	local     netip.Addr
}

func Key(path string) (*ecdh.PrivateKey, error) {
	b, e := os.ReadFile(path)
	if os.IsNotExist(e) {
		k, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return nil, err
		}
		_, err = f.Write(k.Bytes())
		closeErr := f.Close()
		if err != nil {
			return nil, err
		}
		return k, closeErr
	}
	if e != nil {
		return nil, e
	}
	return ecdh.X25519().NewPrivateKey(b)
}
func Public(key *ecdh.PrivateKey) string {
	return base64.StdEncoding.EncodeToString(key.PublicKey().Bytes())
}
func (n *Network) Close() {
	n.cancel()
	for _, l := range n.listeners {
		l.Close()
	}
	n.DetachInterface()
	n.dev.Close()
}
func Start(ctx context.Context, c Config, key *ecdh.PrivateKey) (*Network, error) {
	return StartWithInterface(ctx, c, key, nil)
}

// StartWithInterface preserves loopback mappings. A platform can also supply
// a host adapter after the manager has applied the member policy.
func StartWithInterface(ctx context.Context, c Config, key *ecdh.PrivateKey, open OpenInterface) (*Network, error) {
	if open != nil && !c.Managed {
		return nil, fmt.Errorf("系统虚拟网卡需要受管模式")
	}
	local, e := netip.ParseAddr(c.IP)
	if e != nil || !local.Is4() || !local.IsPrivate() || c.Listen == 0 {
		return nil, fmt.Errorf("需要私有 IPv4 地址和非零监听端口")
	}
	var text strings.Builder
	fmt.Fprintf(&text, "private_key=%x\nlisten_port=%d\n", key.Bytes(), c.Listen)
	seen := map[string]bool{Public(key): true}
	ips := map[string]bool{}
	for _, p := range c.Peers {
		ip, e := netip.ParseAddr(p.IP)
		if e != nil || !ip.IsPrivate() || !ip.Is4() || ip == local || ips[p.IP] {
			return nil, fmt.Errorf("对端虚拟地址无效或重复")
		}
		raw, e := base64.StdEncoding.Strict().DecodeString(p.PublicKey)
		if e != nil || len(raw) != 32 || seen[p.PublicKey] || base64.StdEncoding.EncodeToString(raw) != p.PublicKey {
			return nil, fmt.Errorf("公钥无效或重复")
		}
		pub, e := ecdh.X25519().NewPublicKey(raw)
		if e != nil {
			return nil, e
		}
		if _, e = key.ECDH(pub); e != nil {
			return nil, e
		}
		seen[p.PublicKey] = true
		ips[p.IP] = true
		fmt.Fprintf(&text, "public_key=%x\nallowed_ip=%s/32\n", raw, ip)
		if p.Endpoint != "" {
			ep, e := netip.ParseAddrPort(p.Endpoint)
			if e != nil || ep.Port() == 0 || ep.Addr().IsUnspecified() || ep.Addr().IsMulticast() || ep.Addr().Zone() != "" {
				return nil, fmt.Errorf("对端需要 IP 和端口")
			}
			fmt.Fprintf(&text, "endpoint=%s\n", ep)
			if !c.Assist {
				text.WriteString("persistent_keepalive_interval=25\n")
			}
		}
	}
	// Bind each shared service once. The allowed peer set is immutable
	// for the lifetime of this network instance.
	type service struct {
		port uint16
		udp  bool
	}
	groups := map[service]map[netip.Addr]bool{}
	targets := map[service]uint16{}
	var rules []Port
	for _, r := range c.Ports {
		if !ips[r.Peer] || r.Local == 0 || r.Remote == 0 {
			return nil, fmt.Errorf("请指定已授权设备的虚拟 IP 以及有效端口")
		}
		if r.Share {
			k := service{r.Remote, r.UDP}
			if targets[k] != 0 && targets[k] != r.Local {
				return nil, fmt.Errorf("同一虚拟端口不能共享到不同本机服务")
			}
			if groups[k] == nil {
				groups[k] = map[netip.Addr]bool{}
				targets[k] = r.Local
				rules = append(rules, r)
			}
			groups[k][netip.MustParseAddr(r.Peer)] = true
		} else {
			rules = append(rules, r)
		}
	}
	tun, stack, e := netstack.CreateNetTUN([]netip.Addr{local}, nil, 1280)
	if e != nil {
		return nil, e
	}
	ctx, cancel := context.WithCancel(ctx)
	n := &Network{ctx: ctx, cancel: cancel, dev: device.NewDevice(tun, conn.NewDefaultBind(), device.NewLogger(device.LogLevelSilent, "")), stack: stack, local: local}
	if e = n.dev.IpcSet(text.String()); e == nil {
		e = n.dev.Up()
	}
	if e != nil {
		n.Close()
		return nil, e
	}
	for _, r := range rules {
		if e = n.open(ctx, r, groups[service{r.Remote, r.UDP}], nil); e != nil {
			n.Close()
			return nil, e
		}
	}
	if c.Managed {
		n.approved = rules
	}
	if open != nil {
		if e = n.AttachInterface(open); e != nil {
			n.Close()
			return nil, e
		}
	}
	return n, nil
}
func (n *Network) open(ctx context.Context, r Port, allowedPeers map[netip.Addr]bool, ingress *netstack.Net) error {
	peer := netip.MustParseAddr(r.Peer)
	local := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), r.Local)
	remote := netip.AddrPortFrom(peer, r.Remote)
	listen, target := local, remote
	if ingress != nil {
		listen = remote
	}
	if r.Share {
		listen, target = netip.AddrPortFrom(n.local, r.Remote), local
		ingress = n.stack
	}
	dial := func(proto string) (net.Conn, error) {
		d, stop := context.WithTimeout(ctx, 6*time.Second)
		defer stop()
		if r.Share {
			return (&net.Dialer{}).DialContext(d, proto, target.String())
		}
		return n.stack.DialContext(d, proto, target.String())
	}
	allowed := func(a net.Addr) bool {
		addr, e := netip.ParseAddrPort(a.String())
		if e != nil {
			return false
		}
		if r.Share {
			return allowedPeers[addr.Addr()]
		}
		return ingress == nil || addr.Addr() == n.local
	}
	if r.UDP {
		var socket net.PacketConn
		var e error
		if ingress != nil {
			socket, e = ingress.ListenUDPAddrPort(listen)
		} else {
			socket, e = net.ListenPacket("udp4", listen.String())
		}
		if e != nil {
			return e
		}
		n.listeners = append(n.listeners, socket)
		go forwardUDP(ctx, socket, dial, allowed)
		return nil
	}
	var l net.Listener
	var e error
	if ingress != nil {
		l, e = ingress.ListenTCPAddrPort(listen)
	} else {
		l, e = net.Listen("tcp4", listen.String())
	}
	if e != nil {
		return e
	}
	n.listeners = append(n.listeners, l)
	go func() {
		for {
			a, e := l.Accept()
			if e != nil {
				return
			}
			if !allowed(a.RemoteAddr()) {
				a.Close()
				continue
			}
			go func() {
				defer a.Close()
				b, e := dial("tcp")
				if e != nil {
					return
				}
				defer b.Close()
				stop := context.AfterFunc(ctx, func() { a.Close(); b.Close() })
				defer stop()
				copyHalf := func(dst, src net.Conn) {
					_, err := io.Copy(dst, src)
					if cw, ok := dst.(interface{ CloseWrite() error }); ok && err == nil {
						cw.CloseWrite()
					} else {
						dst.Close()
						src.Close()
					}
				}
				done := make(chan struct{})
				go func() { copyHalf(b, a); close(done) }()
				copyHalf(a, b)
				<-done
			}()
		}
	}()
	return nil
}

func forwardUDP(ctx context.Context, s net.PacketConn, dial func(string) (net.Conn, error), allowed func(net.Addr) bool) {
	var mu sync.Mutex
	peers := map[string]net.Conn{}
	buf := make([]byte, 65536)
	for {
		size, addr, e := s.ReadFrom(buf)
		if e != nil {
			return
		}
		if !allowed(addr) {
			continue
		}
		id := addr.String()
		mu.Lock()
		c := peers[id]
		if c == nil && len(peers) < 128 {
			c, e = dial("udp")
			if e == nil {
				peers[id] = c
				go func() {
					defer func() { mu.Lock(); delete(peers, id); mu.Unlock(); c.Close() }()
					stop := context.AfterFunc(ctx, func() { c.Close() })
					defer stop()
					b := make([]byte, 65536)
					for {
						count, err := c.Read(b)
						if err != nil {
							return
						}
						if _, err = s.WriteTo(b[:count], addr); err != nil {
							return
						}
					}
				}()
			}
		}
		mu.Unlock()
		if c != nil && e == nil {
			c.SetDeadline(time.Now().Add(time.Minute))
			c.Write(buf[:size])
		}
	}
}
