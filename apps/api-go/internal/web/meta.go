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

// BuildInfo records the provenance of the embedded frontend written by
// internal/web/genmeta. The zero value means the binary was built without
// `make web` and claims no embedded build provenance.
type BuildInfo struct {
	// WebDigest is the SHA-256 over the sorted payload file list (path, size,
	// content hash) actually copied into internal/web/dist.
	WebDigest string
	// Files is the number of non-placeholder files in the embedded payload.
	Files int
	// BuildID is the unique identifier written by `pnpm --filter web build`.
	BuildID string
	// Round is the optional build round label supplied via NP_BUILD_ROUND.
	Round string
	// StartedAtMS and FinishedAtMS are the Web build window from the manifest.
	StartedAtMS  int64
	FinishedAtMS int64
	// EmbeddedAtMS is when genmeta copied/recorded the payload.
	EmbeddedAtMS int64
	// ManifestDigest is the digest recorded in .np-build-manifest.json.
	ManifestDigest string
}

// embeddedBuildInfo is populated by the generated embedmeta_gen.go.
var embeddedBuildInfo BuildInfo

// Build returns the recorded embedded frontend provenance, or the zero value
// for a binary built without `make web`.
func Build() BuildInfo { return embeddedBuildInfo }
