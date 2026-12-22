package core

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"portrelay/internal/release"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// The app/service owns the supervisor. Workers communicate only through inherited pipes.
var worker = os.Getenv("PORTRELAY_WORKER") == "1"
var drain = make(chan struct{})
var business sync.WaitGroup

func notifySupervisor(s string) {
	if worker {
		fmt.Println(s)
	}
}
func workerControl() {
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		switch scanner.Text() {
		case "drain":
			close(drain)
		case "stop":
			os.Exit(0)
		}
	}
	os.Exit(0)
}
func drainWorker() {
	notifySupervisor("released")
	business.Wait()
}

type coreRecord struct {
	Active, Previous []byte
	Max              int
	Status           string
}

func coreDir(path string) string {
	dir := filepath.Dir(path)
	if runtime.GOOS == "linux" {
		dir = filepath.Join(dir, "state")
	}
	return filepath.Join(dir, "cores")
}
func coreState(dir string) (r coreRecord) {
	b, _ := os.ReadFile(filepath.Join(dir, "current.json"))
	if json.Unmarshal(b, &r) != nil {
		return coreRecord{}
	}
	return
}
func corePath(dir string, id int) string {
	name := "core-" + strconv.Itoa(id)
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(dir, name)
}
func checkedCore(dir string, raw []byte) (string, int, error) {
	if len(raw) == 0 {
		p, e := os.Executable()
		return p, release.CoreBuild, e
	}
	m, e := release.Verify(raw)
	if e != nil {
		return "", 0, e
	}
	item, ok := m.Cores[release.Platform]
	if !ok || m.CoreAPI != release.CoreAPI || m.CoreBuild <= release.CoreBuild {
		return "", 0, fmt.Errorf("核心版本或平台不兼容")
	}
	path := corePath(dir, m.CoreBuild)
	got, e := release.Inspect(path)
	if e != nil || got != item {
		return "", 0, fmt.Errorf("核心签名或文件校验失败")
	}
	return path, m.CoreBuild, nil
}

type process struct {
	cmd    *exec.Cmd
	input  io.WriteCloser
	events chan string
	exited chan struct{}
	err    error
}

func launch(bin, path string) (*process, error) {
	cmd := exec.Command(bin, path)
	cmd.Env = append(os.Environ(), "PORTRELAY_WORKER=1", "PORTRELAY_MANAGED=1", "PORTRELAY_SHELL="+release.Version)
	cmd.Stderr = os.Stderr
	input, e := cmd.StdinPipe()
	if e != nil {
		return nil, e
	}
	output, e := cmd.StdoutPipe()
	if e != nil {
		input.Close()
		return nil, e
	}
	p := &process{cmd: cmd, input: input, events: make(chan string, 16), exited: make(chan struct{})}
	if e = cmd.Start(); e != nil {
		input.Close()
		output.Close()
		return nil, e
	}
	go func() {
		scanner := bufio.NewScanner(output)
		for scanner.Scan() {
			select {
			case p.events <- scanner.Text():
			default:
			}
		}
		p.err = cmd.Wait()
		close(p.exited)
	}()
	return p, nil
}
func (p *process) stop() {
	select {
	case <-p.exited:
		return
	default:
	}
	p.input.Close()
	select {
	case <-p.exited:
	case <-time.After(2 * time.Second):
		p.cmd.Process.Kill()
		<-p.exited
	}
}
func (p *process) wait(event string) error {
	timer := time.NewTimer(12 * time.Second)
	defer timer.Stop()
	for {
		select {
		case line := <-p.events:
			if line == event {
				return nil
			}
		case <-p.exited:
			if event == "released" {
				return nil
			}
			return fmt.Errorf("核心提前退出 %v", p.err)
		case <-timer.C:
			return fmt.Errorf("核心等待 %s 超时", event)
		}
	}
}
func supervise(path string) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return superviseContext(ctx, path, nil)
}

func (r *coreRecord) adoptBuiltin() bool {
	changed := false
	if release.BuiltInCovers(r.Previous) {
		r.Previous = nil
		changed = true
	}
	// Older supervisors also persisted the failure text on a normal upgrade.
	// Retire that status only after a newer bundled build supersedes it.
	legacy := len(r.Active) == 0 && r.Max > 0 && r.Max < release.CoreBuild && r.Status == "启动失败，已恢复内置核心"
	if legacy || release.BuiltInCovers(r.Active) {
		r.Active = nil
		r.Status = "已使用新版应用内置核心"
		changed = true
	}
	return changed
}

func superviseContext(ctx context.Context, path string, ready chan<- struct{}) error {
	updates := coreSignals()
	dir := coreDir(path)
	file := filepath.Join(dir, "current.json")
	state := coreState(dir)
	var active *process
	var retired []*process
	defer func() {
		if active != nil {
			active.stop()
		}
		for _, p := range retired {
			p.stop()
		}
	}()
	start := func(raw []byte) error {
		bin, _, e := checkedCore(dir, raw)
		if e != nil {
			return e
		}
		p, e := launch(bin, path)
		if e != nil {
			return e
		}
		if e = p.wait("ready"); e != nil {
			p.stop()
			return e
		}
		active = p
		return nil
	}
	adopted := state.adoptBuiltin()
	if e := start(state.Active); e != nil {
		if len(state.Active) == 0 {
			return e
		}
		log.Print(e)
		state.Active = nil
		state.Previous = nil
		state.Status = "启动失败，已恢复内置核心"
		if e = start(nil); e != nil {
			return e
		}
		adopted = true
	}
	if adopted {
		if e := save(file, state); e != nil {
			return e
		}
	}
	report := func() {
		if runtime.GOOS != "linux" {
			return
		}
		if e := os.MkdirAll(dir, 0700); e != nil {
			log.Print(e)
			return
		}
		_, id, e := checkedCore(dir, state.Active)
		if e != nil {
			log.Print(e)
			return
		}
		if e = save(filepath.Join(dir, "running.json"), struct{ Build, PID int }{id, active.cmd.Process.Pid}); e != nil {
			log.Print(e)
		}
	}
	report()
	if ready != nil {
		close(ready)
	}
	for {
		var action string
		select {
		case <-ctx.Done():
			return nil
		case <-active.exited:
			if active.cmd.ProcessState.ExitCode() == 75 {
				if e := start(state.Active); e != nil {
					return e
				}
				continue
			}
			return active.err
		case action = <-active.events:
		case action = <-updates:
		}
		if action == "disconnect" {
			for _, p := range retired {
				p.stop()
			}
			retired = nil
			continue
		}
		if action != "upgrade" && action != "rollback" {
			continue
		}
		next := state.Previous
		if action == "upgrade" {
			var e error
			next, e = os.ReadFile(filepath.Join(dir, "pending.json"))
			if e != nil {
				log.Print(e)
				continue
			}
		} else if len(state.Active) == 0 && len(next) == 0 {
			continue
		}
		_, id, e := checkedCore(dir, next)
		if e != nil || action == "upgrade" && id <= max(state.Max, release.CoreBuild) {
			log.Printf("拒绝核心切换 %v", e)
			continue
		}
		keep := retired[:0]
		for _, p := range retired {
			select {
			case <-p.exited:
			default:
				keep = append(keep, p)
			}
		}
		retired = keep
		if _, e = io.WriteString(active.input, "drain\n"); e != nil {
			return e
		}
		if e = active.wait("released"); e != nil {
			return e
		}
		retired = append(retired, active)
		active = nil
		if e = start(next); e == nil {
			select {
			case <-active.exited:
				e = fmt.Errorf("新核心健康检查失败")
			case <-time.After(1500 * time.Millisecond):
			}
		}
		if e != nil {
			log.Print(e)
			state.Status = "更新失败，已自动回滚"
			if e = start(state.Active); e != nil {
				return e
			}
		} else {
			state.Previous, state.Active = state.Active, next
			state.Max = max(state.Max, id)
			state.Status = "核心切换成功"
		}
		if e = save(file, state); e != nil {
			log.Print(e)
		}
		report()
	}
}
