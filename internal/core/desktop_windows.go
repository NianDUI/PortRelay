//go:build windows && desktop

package core

import (
	"fmt"
	"portrelay/windows"
)

func init() {
	desktopMain = func() bool { return winapp.Run(desktopAddress, superviseContext) }
}

func desktopAddress(path string) (string, error) {
	cfg, err := load(path)
	if err != nil {
		return "", err
	}
	if cfg.Mode != "client" {
		return "", fmt.Errorf("桌面程序只支持客户端配置")
	}
	return cfg.Web, nil
}
