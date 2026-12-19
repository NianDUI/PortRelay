package winlan

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func HelperPath() (string, error) {
	root, e := windows.KnownFolderPath(windows.FOLDERID_ProgramFilesX64, 0)
	if e != nil {
		return "", e
	}
	return filepath.Join(root, "PortRelay LAN", "PortRelayLAN.exe"), nil
}

func pipeName(pid uint32) string { return fmt.Sprintf(`\\.\pipe\PortRelay.LAN.v1.%d`, pid) }
func Listen() (net.Listener, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	return winio.ListenPipe(pipeName(uint32(os.Getpid())), &winio.PipeConfig{
		SecurityDescriptor: "D:P(A;;GA;;;" + user.User.Sid.String() + ")",
		InputBufferSize:    64 * 1024, OutputBufferSize: 64 * 1024,
	})
}
func Connect(pid uint32) (net.Conn, error) {
	timeout := 3 * time.Second
	c, e := winio.DialPipe(pipeName(pid), &timeout)
	if e != nil {
		return nil, e
	}
	if e = checkPeer(c, pid, false); e != nil {
		c.Close()
		return nil, e
	}
	return c, nil
}

func CheckHelper(c net.Conn) error { return checkPeer(c, 0, true) }

// go-winio rejects remote callers and opens the client side at anonymous
// impersonation level. Verify the OS-reported peer before any protocol data.
func checkPeer(c net.Conn, want uint32, client bool) error {
	file, ok := c.(interface{ Fd() uintptr })
	if !ok {
		return errors.New("管道句柄不可用")
	}
	var pid uint32
	get := windows.GetNamedPipeServerProcessId
	if client {
		get = windows.GetNamedPipeClientProcessId
	}
	if err := get(windows.Handle(file.Fd()), &pid); err != nil {
		return err
	}
	if pid == 0 || (!client && pid != want) {
		return errors.New("核心进程已变化")
	}
	process, e := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if e != nil {
		return e
	}
	defer windows.CloseHandle(process)
	var t windows.Token
	if e = windows.OpenProcessToken(process, windows.TOKEN_QUERY, &t); e != nil {
		return e
	}
	defer t.Close()
	caller, e := t.GetTokenUser()
	if e != nil {
		return e
	}
	local, e := windows.GetCurrentProcessToken().GetTokenUser()
	if e != nil {
		return e
	}
	if !caller.User.Sid.Equals(local.User.Sid) || (client && !t.IsElevated()) {
		return errors.New("仅允许同一用户的管理员组件连接")
	}
	return nil
}
