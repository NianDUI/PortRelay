package core

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"portrelay/internal/release"
)

// The signed manifest contains the entire compressed page. No paths or files
// from the update are extracted. A damaged cache falls back to the bundled UI.
type webCache struct {
	Manifest []byte
	Disabled bool
}

func decodeWeb(raw []byte) ([]byte, int64, error) {
	m, e := release.Verify(raw)
	if e != nil {
		return nil, 0, e
	}
	if m.WebAPI != release.WebAPI || m.WebVersion <= 0 {
		return nil, 0, fmt.Errorf("页面需要匹配的核心版本")
	}
	gz, e := gzip.NewReader(bytes.NewReader(m.Web))
	if e != nil {
		return nil, 0, e
	}
	defer gz.Close()
	b, e := io.ReadAll(io.LimitReader(gz, 2<<20))
	if e != nil || len(b) >= 2<<20 || !bytes.HasPrefix(b, []byte("<!doctype html>")) {
		return nil, 0, fmt.Errorf("页面内容无效")
	}
	return b, m.WebVersion, nil
}
func (a *syncAgent) readWeb() (webCache, []byte, int64) {
	var cache webCache
	data, e := os.ReadFile(filepath.Join(a.dir, "web-cache.json"))
	if e == nil && json.Unmarshal(data, &cache) == nil {
		if b, v, e := decodeWeb(cache.Manifest); e == nil {
			if cache.Disabled {
				return cache, page, v
			}
			return cache, b, v
		}
	}
	return webCache{}, page, 0
}
func (a *syncAgent) webPage() ([]byte, int64) { _, b, v := a.readWeb(); return b, v }
func pageID(content []byte) string            { return fmt.Sprintf("%x", sha256.Sum256(content))[:10] }
func (a *syncAgent) recordPage(content []byte) {
	a.mu.Lock()
	a.webVersion = pageID(content)
	a.mu.Unlock()
}
func (a *syncAgent) webUpdate(ctx context.Context, reset bool) (map[string]string, error) {
	a.webMu.Lock()
	defer a.webMu.Unlock()
	cache, current, v := a.readWeb()
	file := filepath.Join(a.dir, "web-cache.json")
	if reset {
		cache.Disabled = true
		if err := save(file, cache); err != nil {
			return nil, err
		}
		a.recordPage(page)
		return map[string]string{"changed": "yes"}, nil
	}
	done := a.beginCommand()
	if len(a.local.Nodes) == 0 || a.local.Pending {
		done()
		return nil, fmt.Errorf("尚未配对")
	}
	node := a.local.Nodes[0]
	cert, e := tls.LoadX509KeyPair(filepath.Join(a.dir, "keys/client.crt"), filepath.Join(a.dir, "keys/client.key"))
	done()
	if e != nil {
		return nil, e
	}
	r, e := exchange(ctx, node, cert, syncReq{Op: "build"})
	if e != nil {
		return nil, e
	}
	if e = useRules(a.dir, r.Manifest, false); e == release.ErrOlderBuild {
		source := "内置页面"
		if !bytes.Equal(current, page) {
			source = "在线页面"
		}
		return map[string]string{"rules": fmt.Sprint(runningRules.Load().Version), "source": source, "version": pageID(current)}, nil
	} else if e != nil {
		return nil, e
	}
	next, ver, e := decodeWeb(r.Manifest)
	if e != nil {
		return nil, e
	}
	out := map[string]string{"rules": fmt.Sprint(runningRules.Load().Version)}
	if ver > v {
		if e = save(file, webCache{Manifest: r.Manifest}); e != nil {
			return nil, e
		}
		if !bytes.Equal(next, current) {
			out["changed"] = "yes"
		}
		current = next
		a.recordPage(next)
	}
	out["version"] = pageID(current)
	if bytes.Equal(current, page) {
		out["source"] = "内置页面"
	} else {
		out["source"] = "在线页面"
	}
	return out, nil
}
