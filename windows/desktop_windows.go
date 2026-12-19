//go:build windows && desktop

package winapp

import (
	"bufio"
	"context"
	"errors"
	"portrelay/icons"

	"github.com/energye/systray"
	webview "github.com/jchv/go-webview2"
	"github.com/jchv/go-webview2/webviewloader"
	"golang.org/x/sys/windows"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"portrelay/internal/desktop"
	"strings"
	"sync"
	"time"
)

func wide(s string) *uint16 { p, _ := windows.UTF16PtrFromString(s); return p }
func alert(msg string) {
	windows.MessageBox(0, wide(msg), wide("PortRelay"), windows.MB_OK|windows.MB_ICONERROR)
}
func confirm(msg string) bool {
	v, _ := windows.MessageBox(0, wide(msg), wide("PortRelay"), windows.MB_YESNO|windows.MB_ICONQUESTION|windows.MB_DEFBUTTON2)
	const idYes = 6
	return v == idYes
}
func openShell(path string) {
	if e := windows.ShellExecute(0, wide("open"), wide(path), nil, nil, windows.SW_SHOWNORMAL); e != nil {
		alert(e.Error())
	}
}

// Run handles Windows desktop modes and returns false for core commands.
func Run(address func(string) (string, error), superviseContext func(context.Context, string, chan<- struct{}) error) bool {
	mode := "--desktop"
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	if mode != "--desktop" && mode != "--login" && mode != "--window" {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		alert(err.Error())
		return true
	}
	dir := filepath.Dir(exe)
	path := filepath.Join(dir, "client.json")
	web, err := address(path)
	if err != nil {
		alert(err.Error())
		return true
	}
	ctl, err := desktop.New(web)
	if err != nil {
		alert(err.Error())
		return true
	}
	if mode == "--window" {
		runWindow(dir, ctl.URL(), webviewloader.GetInstalledVersion)
		return true
	}
	event, err := windows.CreateEvent(nil, 0, 0, wide(`Local\PortRelay.Desktop.Activate`))
	if event != 0 {
		defer windows.CloseHandle(event)
	}
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		if mode != "--login" {
			windows.SetEvent(event)
		}
		return true
	}
	if err != nil {
		alert(err.Error())
		return true
	}
	if file, e := os.OpenFile(filepath.Join(dir, "desktop.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); e == nil {
		defer file.Close()
		log.SetOutput(file)
		os.Stderr = file
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- superviseContext(ctx, path, ready); close(done) }()
	select {
	case err := <-done:
		if err != nil {
			alert(err.Error() + "\n请检查 desktop.log")
		}
		return true
	case <-ready:
	}
	win := &desktopWindow{exe: exe, url: ctl.URL()}
	// The tray library logs registration failures without returning them and
	// otherwise waits forever for messages on a desktop with no taskbar.
	tid := windows.GetCurrentThreadId()
	watchdog := time.AfterFunc(15*time.Second, func() {
		log.Print("托盘未就绪，停止本次桌面启动")
		cancel()
		const wmQuit = 0x0012
		windows.NewLazySystemDLL("user32.dll").NewProc("PostThreadMessageW").Call(uintptr(tid), wmQuit, 0, 0)
	})
	defer watchdog.Stop()
	systray.Run(func() {
		if !watchdog.Stop() {
			return
		}
		setupTray(ctl, win, dir)
		// Signal the installer only after both the worker and tray have started.
		if len(os.Args) == 3 && strings.HasPrefix(os.Args[2], `Local\PortRelay.Setup.`) {
			handle, e := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, wide(os.Args[2]))
			if e == nil {
				windows.SetEvent(handle)
				windows.CloseHandle(handle)
			}
		}
		if mode != "--login" {
			win.show()
		}
		go func() {
			for {
				_, e := windows.WaitForSingleObject(event, windows.INFINITE)
				if e != nil || ctx.Err() != nil {
					return
				}
				win.show()
			}
		}()
		go func() {
			if e := <-done; e != nil {
				alert(e.Error())
			}
			systray.Quit()
		}()
	}, func() { cancel(); windows.SetEvent(event); win.stop() })
	cancel()
	<-done
	return true
}

// Closing the child releases the browser runtime while the supervisor keeps running.
type desktopWindow struct {
	sync.Mutex
	exe, url string
	pipe     io.WriteCloser
	stopped  bool
}

func (w *desktopWindow) show() {
	w.Lock()
	defer w.Unlock()
	if w.stopped {
		return
	}
	if w.pipe != nil {
		if _, e := io.WriteString(w.pipe, "show\n"); e == nil {
			return
		}
		w.pipe.Close()
		w.pipe = nil
	}
	cmd := exec.Command(w.exe, "--window")
	cmd.Stderr = os.Stderr
	pipe, e := cmd.StdinPipe()
	if e == nil {
		e = cmd.Start()
	}
	if e != nil {
		if pipe != nil {
			pipe.Close()
		}
		go openShell(w.url)
		return
	}
	w.pipe = pipe
	go func() {
		err := cmd.Wait()
		w.Lock()
		defer w.Unlock()
		if w.pipe == pipe {
			pipe.Close()
			w.pipe = nil
			if err != nil && !w.stopped {
				log.Print(err)
				go openShell(w.url)
			}
		}
	}()
}
func (w *desktopWindow) stop() {
	w.Lock()
	defer w.Unlock()
	w.stopped = true
	if w.pipe != nil {
		w.pipe.Close()
	}
}
func runWindow(dir, url string, installedVersion func() (string, error)) {
	if v, e := installedVersion(); e != nil || v == "" {
		openShell(url)
		return
	}
	view := webview.NewWithOptions(webview.WebViewOptions{AutoFocus: true, DataPath: filepath.Join(dir, "WebView2"), WindowOptions: webview.WindowOptions{Title: "PortRelay", IconId: 1, Width: 1080, Height: 800, Center: true}})
	if view == nil {
		openShell(url)
		return
	}
	defer view.Destroy()
	view.SetSize(400, 480, webview.HintMin)
	view.Navigate(url)
	go func() {
		input := bufio.NewScanner(os.Stdin)
		for input.Scan() {
			if input.Text() == "show" {
				view.Dispatch(func() {
					hwnd := uintptr(view.Window())
					user := windows.NewLazySystemDLL("user32.dll")
					user.NewProc("ShowWindow").Call(hwnd, windows.SW_RESTORE)
					user.NewProc("SetForegroundWindow").Call(hwnd)
				})
			}
		}
		view.Destroy()
	}()
	view.Run()
}

func setupTray(c *desktop.Control, w *desktopWindow, dir string) {
	systray.SetIcon(icons.Tray)
	systray.SetTooltip("PortRelay")
	item := func(title string, fn func()) *systray.MenuItem {
		v := systray.AddMenuItem(title, "")
		v.Click(fn)
		return v
	}
	item("打开 PortRelay", w.show)
	item("在浏览器中打开", func() { go openShell(c.URL()) })
	systray.AddSeparator()
	action := func(key string) {
		go func() {
			var e error
			switch key {
			case "forwarding", "autoStart":
				var state desktop.State
				state, e = c.Status()
				if e == nil {
					next := !state.AutoStart
					if key == "forwarding" {
						next = !state.Forwarding
						if !next && !confirm("关闭转发并断开所有连接？") {
							return
						}
					}
					e = c.Set(key, next)
				}
			case "disconnect", "restart":
				if !confirm(map[string]string{"disconnect": "断开当前所有连接？新连接仍可建立。", "restart": "重启核心并断开当前连接？"}[key]) {
					return
				}
				e = c.Command(key)
			}
			if e != nil {
				alert(e.Error())
			}
		}()
	}
	power := item("启用转发", func() { action("forwarding") })
	login := item("登录时启动", func() { action("autoStart") })
	item("断开所有连接", func() { action("disconnect") })
	item("重启核心", func() { action("restart") })
	systray.AddSeparator()
	item("打开配置目录", func() { go openShell(dir) })
	item("退出 PortRelay", systray.Quit)
	systray.SetOnClick(func(systray.IMenu) { w.show() })
	systray.SetOnRClick(func(menu systray.IMenu) {
		// Read only on demand. Never poll the core while the menu is closed.
		state, e := c.Status()
		for entry, on := range map[*systray.MenuItem]bool{power: state.Forwarding, login: state.AutoStart} {
			if e != nil {
				entry.Disable()
				continue
			}
			entry.Enable()
			if on {
				entry.Check()
			} else {
				entry.Uncheck()
			}
		}
		menu.ShowMenu()
	})
}
