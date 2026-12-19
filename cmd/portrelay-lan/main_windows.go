//go:build windows && amd64

// The administrator starts this component explicitly in a console. It cannot
// install or elevate itself and accepts only a local PortRelay process ID.
package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
	"portrelay/internal/winlan"
)

const dllHash = "e5da8447dc2c320edc0fc52fa01885c103de8c118481f683643cacc3220dafce"

// Keep the verified file open without sharing writes/deletes for the lifetime
// of the process. Do not search the current directory, PATH or user profile.
func verifiedDLL() (*os.File, error) {
	exe, e := os.Executable()
	if e != nil {
		return nil, e
	}
	path := filepath.Join(filepath.Dir(exe), "wintun.dll")
	name, e := windows.UTF16PtrFromString(path)
	if e != nil {
		return nil, e
	}
	h, e := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if e != nil {
		return nil, e
	}
	file := os.NewFile(uintptr(h), path)
	hash := sha256.New()
	n, e := io.Copy(hash, io.LimitReader(file, 427553))
	if e != nil || n != 427552 || fmt.Sprintf("%x", hash.Sum(nil)) != dllHash {
		file.Close()
		return nil, errors.New("Wintun 组件校验失败")
	}
	return file, nil
}

func checkRoutes(p winlan.Plan) error {
	peers, e := p.Peers()
	if e != nil {
		return e
	}
	addresses := append(peers, p.Local)
	table, e := winipcfg.GetIPForwardTable2(windows.AF_INET)
	if e != nil {
		return e
	}
	for _, row := range table {
		prefix := row.DestinationPrefix.Prefix()
		if !prefix.IsValid() {
			return errors.New("无效的系统路由")
		}
		if prefix.Bits() == 0 {
			nic, err := row.InterfaceLUID.Interface()
			if err != nil {
				return err
			}
			if nic.Type == winipcfg.IfTypeTunnel || nic.Type == winipcfg.IfTypePPP || nic.Type == winipcfg.IfTypePropVirtual {
				return errors.New("已有虚拟默认路由，保留现有 VPN")
			}
			continue
		}
		for _, ip := range addresses {
			if prefix.Contains(ip) {
				return fmt.Errorf("地址 %s 与路由 %s 冲突", ip, prefix)
			}
		}
	}
	ips, e := winipcfg.GetUnicastIPAddressTable(windows.AF_INET)
	if e != nil {
		return e
	}
	for _, row := range ips {
		for _, ip := range addresses {
			if row.Address.Addr() == ip {
				return fmt.Errorf("地址 %s 已在使用", ip)
			}
		}
	}
	return nil
}

func openAdapter(p winlan.Plan) (tun.Device, error) {
	if err := checkRoutes(p); err != nil {
		return nil, err
	}
	var tag [8]byte
	rand.Read(tag[:])
	name := fmt.Sprintf("PortRelay-%x", tag)
	d, e := tun.CreateTUN(name, winlan.MTU)
	if e != nil {
		return nil, e
	}
	// Wintun owns this fresh, random adapter. Closing its creator removes the
	// adapter including all transient IP Helper entries on partial failures.
	ok := false
	defer func() {
		if !ok {
			d.Close()
		}
	}()
	id := winipcfg.LUID(d.(*tun.NativeTun).LUID())
	if id == 0 {
		return nil, errors.New("无法获取新网卡")
	}
	row, e := id.IPInterface(windows.AF_INET)
	for i := 0; e != nil && i < 40; i++ {
		time.Sleep(50 * time.Millisecond)
		row, e = id.IPInterface(windows.AF_INET)
	}
	if e != nil {
		return nil, e
	}
	row.NLMTU = winlan.MTU
	row.SitePrefixLength = 0
	row.ForwardingEnabled = false
	row.WeakHostSend = false
	row.WeakHostReceive = false
	if e = row.Set(); e != nil {
		return nil, e
	}
	if e = checkRoutes(p); e != nil {
		return nil, e
	}
	if e = id.AddIPAddress(netip.PrefixFrom(p.Local, 32)); e != nil {
		return nil, e
	}
	peers, _ := p.Peers()
	for _, peer := range peers {
		if e = id.AddRoute(netip.PrefixFrom(peer, 32), netip.IPv4Unspecified(), 0); e != nil {
			return nil, e
		}
	}
	ok = true
	return d, nil
}

func step(c net.Conn, b byte) error {
	if _, e := c.Write([]byte{b}); e != nil {
		return e
	}
	var ack [1]byte
	if _, e := io.ReadFull(c, ack[:]); e != nil || ack[0] != b {
		return errors.New("授权已变更或确认超时")
	}
	return nil
}
func run() error {
	path, e := winlan.HelperPath()
	if e != nil {
		return e
	}
	exe, e := os.Executable()
	if e != nil || !strings.EqualFold(exe, path) || !windows.GetCurrentProcessToken().IsElevated() {
		return errors.New("请在管理员终端运行 Program Files 中已安装的 PortRelay LAN 组件")
	}
	if len(os.Args) != 2 {
		return errors.New("请指定 PortRelay 核心进程号")
	}
	pid, e := strconv.ParseUint(os.Args[1], 10, 32)
	if e != nil || pid == 0 {
		return errors.New("进程号无效")
	}
	dll, e := verifiedDLL()
	if e != nil {
		return e
	}
	defer dll.Close()
	c, e := winlan.Connect(uint32(pid))
	if e != nil {
		return e
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(85 * time.Second))
	var p winlan.Plan
	if e = json.NewDecoder(io.LimitReader(c, 64<<10)).Decode(&p); e != nil {
		return errors.New("请先启用受管网络并检查授权")
	}
	if e = checkRoutes(p); e != nil {
		return e
	}
	fmt.Printf("本机 %s，将创建临时网卡，以下对端按 /32 路由，其他本机应用也能访问授权服务。\n", p.Local)
	for _, s := range p.Services {
		proto := "TCP"
		if s.UDP {
			proto = "UDP"
		}
		fmt.Printf("%s %s:%d\n", proto, s.Peer, s.Port)
	}
	tty, e := os.Open("CONIN$")
	if e != nil {
		return e
	}
	defer tty.Close()
	fmt.Print("输入 YES 连接，其他输入取消：")
	answer, e := bufio.NewReader(io.LimitReader(tty, 16)).ReadString('\n')
	if e != nil || strings.TrimSpace(answer) != "YES" {
		return errors.New("已取消")
	}
	if e = step(c, 2); e != nil {
		return e
	}
	dev, e := openAdapter(p)
	if e != nil {
		return e
	}
	if e = step(c, 1); e != nil {
		dev.Close()
		return e
	}
	c.SetDeadline(time.Time{})
	fmt.Println("系统网卡已连接。保留本窗口，在 PortRelay 中断开或关闭窗口结束连接。")
	e = winlan.Bridge(dev, winlan.NewDevice(c), p)
	if errors.Is(e, io.EOF) || errors.Is(e, windows.ERROR_BROKEN_PIPE) {
		return nil
	}
	return e
}
func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
