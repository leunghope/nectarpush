package web

import "time"

// Meta is the build-time identity of one embedded frontend file.
//
// The embed package cannot carry file timestamps: every embedded file reports a
// zero ModTime, so internal/http used to skip ETag/Last-Modified for the embedded
// SPA and re-sent the whole asset on every request (TD-06). The Makefile's `web`
// target therefore runs internal/web/genmeta, which records the size and the
// millisecond mtime of each copied file in embedmeta_gen.go; internal/http reads
// them back through Lookup and emits the same validators the on-disk path and
// Node both emit.
type Meta struct {
	Size int64
	// ModTimeMS is Node's Date.getTime(), i.e. the file timestamp rounded to the
	// nearest millisecond (static.go's staticETag rounds the same way).
	ModTimeMS int64
}

// ModTime is the file mtime as a time.Time for http.ServeContent.
func (m Meta) ModTime() time.Time { return time.UnixMilli(m.ModTimeMS) }

// embeddedMeta is filled by the generated embedmeta_gen.go (gitignored: it is a
// build artifact of the copied dist). An empty table is valid — a binary built
// without `make web` embeds the .gitkeep placeholder only and keeps serving the
// on-disk bridge, so no validators are claimed.
var embeddedMeta = map[string]Meta{}

// Lookup returns the recorded metadata for an embedded file name (a path
// relative to dist, e.g. "index.html" or "assets/index-abc.js").
func Lookup(name string) (Meta, bool) {
	meta, ok := embeddedMeta[name]
	return meta, ok
}

// Recorded reports how many files the generated table describes. A binary built
// without `make web` records zero and claims no validators.
func Recorded() int { return len(embeddedMeta) }
