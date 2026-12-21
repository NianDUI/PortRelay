package core

import (
	"fmt"
	"os"
	"os/exec"
	"portrelay/internal/release"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"
)

func deviceLabel(raw string, optional bool) (string, error) {
	name := strings.TrimSpace(raw)
	if (!optional && name == "") || utf8.RuneCountInString(name) > 40 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("名称最多 40 个字符，请勿使用控制字符或空白名称")
	}
	return name, nil
}

func systemDeviceName() string {
	var name string
	switch runtime.GOOS {
	case "android":
		name = os.Getenv("PORTRELAY_MODEL")
	case "darwin":
		if data, e := exec.Command("/usr/sbin/scutil", "--get", "ComputerName").Output(); e == nil {
			name = string(data)
		}
	}
	if strings.TrimSpace(name) == "" && runtime.GOOS != "android" {
		name, _ = os.Hostname()
	}
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		return runtime.GOOS
	}
	return string([]rune(name)[:min(40, utf8.RuneCountInString(name))])
}
func appVersion() string {
	if shell := os.Getenv("PORTRELAY_SHELL"); shell != "" {
		return shell
	}
	return release.Version
}

type deviceReport struct {
	AppVersion, CoreVersion string
	WebVersion              string `json:",omitempty"`
	RulesVersion            int    `json:",omitempty"`
	LastSync                int64
}

func (h *syncHub) deviceList(now int64) []device {
	list := []device{}
	for _, d := range h.data.Devices {
		if d.Pending && d.Until <= now {
			continue
		}
		d.deviceReport = h.reports[d.ID]
		d.BuildLabel = h.builds[d.ID]
		d.Cert = nil
		list = append(list, d)
	}
	return list
}
