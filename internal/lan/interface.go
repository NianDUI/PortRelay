package lan

import (
	"context"
	"fmt"
	"net/netip"
	"sync"

	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

// OpenInterface receives only approved destination hosts. Platform adapters
// own their host routes and must remove them on Close.
type OpenInterface func(local netip.Addr, peers []netip.Addr, mtu int) (tun.Device, error)

const interfaceMTU = 1280
const packetOffset = 16 // space for Darwin's AF header and Linux virtio headers

// The OS reaches a restricted service stack. It never receives raw packets
// decrypted from a remote device or shares wildcard kernel listeners with it.
type serviceInterface struct {
	host, services         tun.Device
	local                  netip.Addr
	destinations           map[netip.Addr]bool
	stop                   sync.Once
	readerDone, writerDone chan struct{}
}

// Called under the manager lock. The factory receives only the effective
// outbound rules; detaching does not close ordinary loopback mappings.
func (n *Network) AttachInterface(open OpenInterface) error {
	if open == nil || n.child != nil || len(n.approved) == 0 {
		return fmt.Errorf("需要有效的受管访问权限，且只能连接一个系统网卡")
	}
	ctx, cancel := context.WithCancel(n.ctx)
	child := &Network{ctx: ctx, cancel: cancel, local: n.local, stack: n.stack}
	n.child = child
	if err := child.attach(ctx, n.approved, open); err != nil {
		n.DetachInterface()
		return err
	}
	return nil
}
func (n *Network) DetachInterface() {
	if child := n.child; child != nil {
		n.child = nil
		child.cancel()
		for _, l := range child.listeners {
			l.Close()
		}
		if child.adapter != nil {
			child.adapter.close()
		}
	}
}
func (n *Network) InterfaceDone() <-chan struct{} {
	if n.child == nil || n.child.adapter == nil {
		return nil
	}
	return n.child.adapter.readerDone
}
func (n *Network) attach(ctx context.Context, rules []Port, open OpenInterface) error {
	var peers []netip.Addr
	addresses := make(map[netip.Addr]bool)
	type endpoint struct {
		addr netip.AddrPort
		udp  bool
	}
	seen := map[endpoint]bool{}
	var outbound []Port
	for _, r := range rules {
		if r.Share {
			continue
		}
		addr := netip.MustParseAddr(r.Peer)
		if !addresses[addr] {
			peers = append(peers, addr)
			addresses[addr] = true
		}
		id := endpoint{netip.AddrPortFrom(addr, r.Remote), r.UDP}
		if !seen[id] {
			outbound = append(outbound, r)
			seen[id] = true
		}
	}
	if len(peers) == 0 {
		return fmt.Errorf("没有授权访问的对端虚拟端口")
	}
	services, stack, err := netstack.CreateNetTUN(peers, nil, interfaceMTU)
	if err != nil {
		return err
	}
	for _, r := range outbound {
		if err = n.open(ctx, r, nil, stack); err != nil {
			services.Close()
			return err
		}
	}
	dev, err := open(n.local, peers, interfaceMTU)
	if err != nil {
		services.Close()
		return err
	}
	if dev == nil || dev.BatchSize() < 1 || dev.BatchSize() > 256 {
		if dev != nil {
			dev.Close()
		}
		services.Close()
		return fmt.Errorf("无效的系统虚拟网卡")
	}
	s := &serviceInterface{host: dev, services: services, local: n.local, destinations: addresses, readerDone: make(chan struct{}), writerDone: make(chan struct{})}
	n.adapter = s
	go s.inbound()
	go s.outbound()
	return nil
}

func (s *serviceInterface) accepts(packet []byte) bool {
	if len(packet) < 20 || packet[0]>>4 != 4 || (packet[9] != 6 && packet[9] != 17) {
		return false
	}
	src := netip.AddrFrom4([4]byte(packet[12:16]))
	dst := netip.AddrFrom4([4]byte(packet[16:20]))
	return src == s.local && s.destinations[dst]
}

func (s *serviceInterface) inbound() {
	defer close(s.readerDone)
	batch := s.host.BatchSize()
	bufs := make([][]byte, batch)
	sizes := make([]int, batch)
	for i := range bufs {
		bufs[i] = make([]byte, packetOffset+interfaceMTU)
	}
	for {
		count, err := s.host.Read(bufs, sizes, packetOffset)
		if err != nil || count < 0 || count > batch {
			return
		}
		for i := 0; i < count; i++ {
			if sizes[i] <= 0 || sizes[i] > interfaceMTU {
				continue
			}
			b := bufs[i][:packetOffset+sizes[i]]
			if s.accepts(b[packetOffset:]) {
				if _, err = s.services.Write([][]byte{b}, packetOffset); err != nil {
					return
				}
			}
		}
	}
}

func (s *serviceInterface) outbound() {
	defer close(s.writerDone)
	buf := make([]byte, packetOffset+interfaceMTU)
	sizes := make([]int, 1)
	for {
		_, err := s.services.Read([][]byte{buf}, sizes, packetOffset)
		if err != nil {
			return
		}
		// Keep draining the service stack while the host device shuts down.
		// Closing the service stack before the reader stops could race injection.
		if sizes[0] > 0 && sizes[0] <= interfaceMTU {
			_, _ = s.host.Write([][]byte{buf[:packetOffset+sizes[0]]}, packetOffset)
		}
	}
}
func (s *serviceInterface) close() {
	s.stop.Do(func() {
		s.host.Close()
		<-s.readerDone
		s.services.Close()
		<-s.writerDone
	})
}
