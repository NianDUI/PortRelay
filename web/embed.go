// Package web assembles the same management page for embedded and signed builds.
package web

import (
	_ "embed"
	"strings"
)

//go:embed index.html
var template string

//go:embed live.html
var liveHTML string

//go:embed live.js
var liveJS string

//go:embed live.css
var liveCSS string

func Page() []byte {
	return []byte(strings.NewReplacer("<!--LIVE-->", liveHTML, "/*LIVE_JS*/", liveJS, "/*LIVE_CSS*/", liveCSS).Replace(template))
}
