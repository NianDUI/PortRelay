//go:build darwin && !ios

// PortRelayLAN is an interactive, one-shot helper. It only configures its
// newly allocated utun. It never runs a user-supplied program or script.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type plan struct {
	Local netip.Addr
	Peers []netip.Addr
	Error string
}

func (p plan) validate() error {
	if p.Error != "" {
		return errors.New("核心未就绪，请先检查受管访问授权及当前网卡状态")
	}
	if len(p.Peers) < 1 || len(p.Peers) > 253 {
		return errors.New("无效对端数量")
	}
	seen := map[netip.Addr]bool{}
	for _, ip := range append([]netip.Addr{p.Local}, p.Peers...) {
		if !netip.MustParsePrefix("10.91.1.0/24").Contains(ip) || ip.As4()[3] == 0 || ip.As4()[3] == 255 || seen[ip] {
			return errors.New("虚拟地址超出分配范围或重复")
		}
		seen[ip] = true
	}
	return nil
}

type runner func(string, ...string) (string, error)

func system(path string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, path, args...)
	c.Env = []string{"LC_ALL=C", "PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	c.Dir = "/"
	b, err := c.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s %v: %w", path, args, err)
	}
	return string(b), nil
}
func checkRoute(run runner, ip netip.Addr) error {
	out, e := run("/sbin/route", "-n", "get", ip.String())
	if e != nil {
		return e
	}
	fields := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok {
			fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	iface := fields["interface"]
	if fields["destination"] != "default" || iface == "" || strings.HasPrefix(iface, "utun") || strings.HasPrefix(iface, "ppp") || strings.HasPrefix(iface, "ipsec") || strings.HasPrefix(iface, "tun") {
		return fmt.Errorf("%s 已有专用路由或 VPN（%s），保留原网络", ip, iface)
	}
	return nil
}
func preflight(run runner, p plan) error {
	if err := p.validate(); err != nil {
		return err
	}
	for _, ip := range append([]netip.Addr{p.Local}, p.Peers...) {
		if e := checkRoute(run, ip); e != nil {
			return e
		}
	}
	return nil
}

func configure(run runner, p plan, dev string) error {
	unit, e := strconv.ParseUint(strings.TrimPrefix(dev, "utun"), 10, 32)
	if e != nil || dev != "utun"+strconv.FormatUint(unit, 10) {
		return errors.New("无效 utun 设备")
	}
	if err := preflight(run, p); err != nil {
		return err
	}
	local := p.Local.String()
	if _, e = run("/sbin/ifconfig", dev, "inet", local, local, "netmask", "255.255.255.255", "mtu", "1280", "up"); e != nil {
		return e
	}
	for _, ip := range p.Peers {
		if _, e = run("/sbin/route", "-n", "add", "-host", ip.String(), "-interface", dev); e != nil {
			return e
		}
	}
	return nil
}

// No persistent routes. Closing the last descriptor destroys the interface
// and the kernel removes routes attached to it, including partial setups.
func create() (int, string, error) {
	fd, e := unix.Socket(unix.AF_SYSTEM, unix.SOCK_DGRAM, 2)
	if e != nil {
		return -1, "", e
	}
	unix.CloseOnExec(fd)
	ctl := new(unix.CtlInfo)
	copy(ctl.Name[:], "com.apple.net.utun_control")
	if e = unix.IoctlCtlInfo(fd, ctl); e == nil {
		e = unix.Connect(fd, &unix.SockaddrCtl{ID: ctl.Id})
	}
	if e == nil {
		var name string
		name, e = unix.GetsockoptString(fd, 2, 2)
		if e == nil {
			return fd, name, nil
		}
	}
	unix.Close(fd)
	return -1, "", e
}

var installerBuild string

func run() error {
	if len(os.Args) == 2 && os.Args[1] == "--check" {
		fmt.Println("只读检查虚拟网段的首个地址")
		return checkRoute(system, netip.MustParseAddr("10.91.1.1"))
	}
	exe, err := os.Executable()
	if installerBuild != "signed" || err != nil || exe != "/Library/PrivilegedHelperTools/local.portrelay.lan" {
		return errors.New("仅限已安装的系统组件")
	}
	id := os.Getenv("SUDO_UID")
	uid, e := strconv.ParseUint(id, 10, 32)
	if e != nil || uid == 0 || os.Geteuid() != 0 || len(os.Args) != 1 {
		return errors.New("请从普通用户终端使用 sudo 启动 PortRelayLAN")
	}
	u, e := user.LookupId(id)
	if e != nil {
		return e
	}
	path := filepath.Join(u.HomeDir, "Library", "Application Support", "PortRelay", "lan-utun.sock")
	c, e := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if e != nil {
		return e
	}
	defer c.Close()
	raw, e := c.SyscallConn()
	if e != nil {
		return e
	}
	trusted := false
	if raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		trusted = err == nil && cred.Uid == uint32(uid)
	}) != nil || !trusted {
		return errors.New("核心用户不匹配")
	}
	c.SetDeadline(time.Now().Add(85 * time.Second))
	var p plan
	if err := json.NewDecoder(io.LimitReader(c, 8192)).Decode(&p); err != nil {
		return err
	}
	if err := preflight(system, p); err != nil {
		return err
	}
	tty, e := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if e != nil {
		return e
	}
	defer tty.Close()
	fmt.Fprintf(tty, "本机 %s，以下对端各添加一条临时 /32 路由 %v。其他本机应用也可访问授权服务。\n输入 YES 连接，其他输入取消：", p.Local, p.Peers)
	answer, e := bufio.NewReader(io.LimitReader(tty, 16)).ReadString('\n')
	if e != nil || strings.TrimSpace(answer) != "YES" {
		return errors.New("已取消")
	}
	if _, e = c.Write([]byte{2}); e != nil {
		return errors.New("确认超时，请重新连接")
	}
	var confirm [1]byte
	if _, e = io.ReadFull(c, confirm[:]); e != nil || confirm[0] != 2 {
		return errors.New("授权已变更或超时，请重新连接")
	}
	fd, name, e := create()
	if e != nil {
		return e
	}
	defer func() {
		if fd >= 0 {
			unix.Close(fd)
		}
	}()
	if err := configure(system, p, name); err != nil {
		return err
	}
	if _, _, err := c.WriteMsgUnix([]byte{1}, unix.UnixRights(fd), nil); err != nil {
		return err
	}
	unix.Close(fd)
	fd = -1
	var ack [1]byte
	if _, e = io.ReadFull(c, ack[:]); e != nil || ack[0] != 1 {
		return errors.New("网卡未接入，请核对权限是否已变更")
	}
	fmt.Fprintf(tty, "已连接 %s。可关闭终端，使用 PortRelay 中的「断开系统网卡」结束连接。\n", name)
	return nil
}
func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
