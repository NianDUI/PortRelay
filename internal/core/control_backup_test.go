package core

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestBackupConfig(t *testing.T) {
	for _, c := range []struct {
		primary, backup int
		ok              bool
	}{
		{31000, 0, true}, {31000, 31001, true}, {31000, 31000, false}, {31000, 32001, false}, {31000, 33000, false}, {31000, -1, false}, {31000, 65536, false}, {0, 31000, false},
	} {
		ports := fmt.Sprintf(`"control":%d,"controlBackup":%d,"ports":[32001,33000]`, c.primary, c.backup)
		for _, raw := range []string{
			`{"mode":"server","host":"127.0.0.1",` + ports + `,"routes":[{"name":"test","target":"127.0.0.1:40000"}]}`,
			`{"mode":"client","relays":[{"host":"127.0.0.1",` + ports + `}],"routes":[{"name":"test","listen":"127.0.0.1:41000"}]}`,
		} {
			if _, err := parseConfig([]byte(raw)); (err == nil) != c.ok {
				t.Fatalf("%s: %v", raw, err)
			}
		}
	}
}

func TestBackupDeadlineAndIdentity(t *testing.T) {
	const addr = "[::1]:32000"
	for _, kind := range []string{"ok", "timeout", "certificate", "cancel"} {
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		got, err := dialWithBackup(ctx, addr, 31999, 300*time.Millisecond, func(ctx context.Context, a string) (string, error) {
			calls++
			if calls == 1 {
				switch kind {
				case "timeout":
					<-ctx.Done()
					return "", ctx.Err()
				case "certificate":
					return "", &tls.CertificateVerificationError{Err: errors.New("wrong identity")}
				case "cancel":
					cancel()
					return "", ctx.Err()
				}
			}
			return a, ctx.Err()
		})
		cancel()
		switch kind {
		case "timeout":
			if err != nil || got != "[::1]:31999" || calls != 2 {
				t.Fatalf("fallback: %s %v", got, err)
			}
		case "ok":
			if err != nil || calls != 1 || got != addr {
				t.Fatal("primary skipped")
			}
		default:
			if err == nil || calls != 1 {
				t.Fatal("unexpected retry", kind)
			}
		}
	}
}
