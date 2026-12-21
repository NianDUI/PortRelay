//go:build (!darwin && !windows) || ios

package lancheck

import (
	"context"
	"errors"
	"net/netip"
)

func Check(context.Context, []netip.Addr) error {
	return errors.New("本平台不支持桌面路由检查")
}
