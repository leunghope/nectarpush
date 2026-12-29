// Package web embeds the built frontend (apps/web/dist) into the API binary so
// a single `np` executable can serve the SPA without a sidecar directory
// (stage 5 / T5.1).
//
// `go:embed` can only embed files inside the module, so the Makefile's `web`
// target copies apps/web/dist into internal/web/dist before `go build` runs.
// That copy is gitignored; the tracked dist/.gitkeep keeps the embed pattern
// valid on a clean checkout (embedding an empty directory would fail to
// compile), and Available reports false until a real build is present so the
// server falls back to the on-disk bridge instead of serving nothing.
package web

import (
	"embed"
	"io/fs"
)

// distRoot is the in-module directory the `web` Makefile target fills with the
// Vite build output.
const distRoot = "dist"

// The `all:` prefix is required: without it the embed package skips files whose
// name starts with "." or "_", so a checkout carrying only dist/.gitkeep fails
// the build with "pattern dist: cannot embed directory dist: contains no
// embeddable files" (reproduced while wiring T5.1). With the prefix the
// placeholder is embedded and FS stays honest: Available still keys off
// index.html.
//
//go:embed all:dist
var embedded embed.FS

// FS returns the embedded frontend rooted at dist (so "index.html" and
// "assets/..." resolve directly), or nil when the binary carries no built
// frontend. A nil FS tells internal/http to keep using the on-disk WEB_DIST
// bridge (stage-2 behaviour).
func FS() fs.FS {
	if !Available() {
		return nil
	}
	sub, err := fs.Sub(embedded, distRoot)
	if err != nil {
		return nil
	}
	return sub
}

// Available reports whether the binary embeds a usable frontend. dist/index.html
// is the marker: the .gitkeep-only checkout that never ran `make web` must keep
// serving from apps/web/dist on disk rather than answering the JSON 404 for
// every request.
func Available() bool {
	info, err := fs.Stat(embedded, distRoot+"/index.html")
	return err == nil && !info.IsDir()
}
