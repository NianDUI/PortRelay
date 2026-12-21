package core

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

func TestBuildTimeoutRetry(t *testing.T) {
	double := fmt.Errorf("primary: %w, backup: %w", errors.New("refused"), context.DeadlineExceeded)
	for _, tc := range []struct {
		name          string
		first, second error
		cancel        bool
		want          int
	}{
		{"success", nil, nil, false, 1},
		{"main and backup", double, nil, false, 2},
		{"read timeout", os.ErrDeadlineExceeded, nil, false, 2},
		{"still unavailable", double, double, false, 2},
		{"cancelled", double, nil, true, 1},
		{"denied", errors.New("未授权"), nil, false, 1},
		{"certificate", fmt.Errorf("%w: %w", context.DeadlineExceeded, &tls.CertificateVerificationError{Err: errors.New("invalid")}), nil, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			r, err := queryBuild(ctx, func(c context.Context) (syncResp, error) {
				calls++
				if calls == 1 {
					if tc.cancel {
						cancel()
					}
					if tc.first != nil {
						return syncResp{}, tc.first
					}
				} else {
					deadline, ok := c.Deadline()
					if !ok || time.Until(deadline) > 12*time.Second {
						t.Fatal("unbounded retry")
					}
					if tc.second != nil {
						return syncResp{}, tc.second
					}
				}
				return syncResp{BuildLabel: "ok"}, nil
			})
			wantErr := tc.first
			if tc.want == 2 {
				wantErr = tc.second
			}
			if calls != tc.want || err != wantErr || (err == nil && r.BuildLabel != "ok") {
				t.Fatal(calls, r.BuildLabel, err)
			}
		})
	}
}

func TestRecentReplicaBuilds(t *testing.T) {
	h := new(syncHub)
	h.data.Nodes = []syncNode{{Cert: []byte("primary")}, {Cert: []byte("current")}}
	id := fingerprint(h.data.Nodes[1].Cert)
	h.mirrorBuilds = map[string]mirrorBuild{id: {buildLabel, 200}, fingerprint([]byte("old")): {buildLabel, 200}}
	if got := h.recentBuilds(380); len(got) != 1 || got[id].Label != buildLabel {
		t.Fatal(got)
	}
	if len(h.recentBuilds(381))+len(h.recentBuilds(199)) != 0 {
		t.Fatal("stale or future report")
	}
	if validBuildLabel("linux-amd64 1.2.13\nspoof") || validBuildLabel("fake 1.2.13") || !validBuildLabel("linux-arm64 1.2.13") {
		t.Fatal("invalid version filter")
	}
}

func TestTimeoutBuildLine(t *testing.T) {
	n := syncNode{Host: "node", Cert: []byte("one")}
	reports := map[string]mirrorBuild{fingerprint(n.Cert): {Label: "linux-amd64 1.2.13"}}
	if line := timeoutBuildLine(n, reports); line != "node · linux-amd64 1.2.13 · 查询超时，主节点近 3 分钟内收到上报" {
		t.Fatal(line)
	}
	n.Cert = []byte("replacement")
	if line := timeoutBuildLine(n, reports); line != "node · 不可用 · 版本查询超时" {
		t.Fatal(line)
	}
}

func TestBuildRetryStalledRead(t *testing.T) {
	client, server := bondPair(t)
	defer server.Close()
	defer client.Close()
	_, err := retryBuild(t.Context(), 20*time.Millisecond, func(ctx context.Context) (syncResp, error) {
		stop := context.AfterFunc(ctx, func() { client.Close() })
		defer stop()
		var b [1]byte
		_, err := client.Read(b[:])
		return syncResp{}, err
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}
