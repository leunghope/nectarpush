package http

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"mime"
	stdhttp "net/http"
	"os"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/web"
)

// This file reproduces the static/SPA half of the Node service:
//
//	await app.register(fastifyStatic, { root: WEB_DIST, prefix: '/', wildcard: false })
//	// plus SpaFastifyAdapter's catch-all GET route (apps/api/src/main.ts:30-48):
//	instance.get('/*', (req, reply) => {
//	  const url = req.raw?.url || req.url || '/'
//	  if (API_PREFIXES.some((p) => url === p.slice(0, -1) || url.startsWith(p))) {
//	    return reply.code(404).send({ success: false, message: '资源不存在', code: 'NOT_FOUND' })
//	  }
//	  return reply.sendFile('index.html')
//	})
//
// Measured behaviour (Node on :3100, raw transcripts in
// docs/qa-evidence/go-migration/t2.7-run.txt):
//
//   - GET /            → index.html, 200 text/html; charset=utf-8,
//     Cache-Control: public, max-age=0, Accept-Ranges: bytes,
//     Last-Modified + ETag W/"<size hex>-<mtime ms hex>".
//   - GET /assets/x.js → the real file, 200 application/javascript; charset=utf-8
//     (Node's mime lookup, not Go's text/javascript) with the same cache headers.
//   - GET /anything    → index.html with the index.html cache headers. There is
//     NO extension check: /definitely-not-exist.js and even a missing
//     /assets/nope.js also answer index.html with 200 (measured cases 9, 11).
//   - /api, /api/…, /push, /push/…, /webhook, /webhook/…, /ws, /ws/… never fall
//     back: they answer the JSON 404 envelope. The comparison uses the raw
//     request URI *including the query string* (main.ts:44 uses req.raw.url), so
//     the Node service really answers GET /api?x=1 with index.html; that quirk
//     is reproduced deliberately and pinned by a test.
//   - HEAD is served like GET without a body (Fastify exposes HEAD for every
//     GET route); other methods are not part of the SPA catch-all.
//
// The FS is injected (fs.FS) because stage 5 / T5.1 replaces the on-disk dist
// directory with a go:embed FS. Passing nil keeps the handler shape but answers
// the JSON 404 envelope for every request, so wiring can land before the embed
// exists.

// staticCacheControl is what @fastify/static emits with its default options
// (cacheControl: true, maxAge: 0). Node sends this for index.html, the SPA
// fallback and every asset — the "long cache" wording in the stage-2 task card
// is not what main.ts actually configures (no maxAge is passed), so parity wins.
const staticCacheControl = "public, max-age=0"

// apiPrefixes is apps/api/src/main.ts:28 (API_PREFIXES) verbatim.
var apiPrefixes = []string{"/api/", "/push/", "/webhook/", "/ws/"}

// staticContentTypes maps the extensions the built frontend actually ships (and
// the usual neighbours) to the exact Content-Type @fastify/send/mime emits.
// Go's mime table disagrees for .js (text/javascript vs Node's
// application/javascript), which Playwright/browser assertions can observe.
var staticContentTypes = map[string]string{
	".html":        "text/html; charset=utf-8",
	".htm":         "text/html; charset=utf-8",
	".css":         "text/css; charset=utf-8",
	".js":          "application/javascript; charset=utf-8",
	".mjs":         "application/javascript; charset=utf-8",
	".cjs":         "application/javascript; charset=utf-8",
	".json":        "application/json; charset=utf-8",
	".map":         "application/json; charset=utf-8",
	".txt":         "text/plain; charset=utf-8",
	".xml":         "application/xml; charset=utf-8",
	".svg":         "image/svg+xml",
	".png":         "image/png",
	".jpg":         "image/jpeg",
	".jpeg":        "image/jpeg",
	".gif":         "image/gif",
	".webp":        "image/webp",
	".ico":         "image/x-icon",
	".woff":        "font/woff",
	".woff2":       "font/woff2",
	".ttf":         "font/ttf",
	".otf":         "font/otf",
	".wasm":        "application/wasm",
	".webmanifest": "application/manifest+json",
}

// StaticHandler serves the built frontend from fsys and installs the SPA
// fallback. Wire it as the lowest-precedence GET/HEAD route (Go 1.22+ pattern
// "GET /"), after the contract routes; it reproduces both @fastify/static and
// the catch-all GET route of SpaFastifyAdapter.
//
// A nil fsys is valid: every request then answers the JSON 404 envelope, which
// is the stage-2 behaviour until T5.1 injects the real go:embed FS.
func StaticHandler(fsys fs.FS) stdhttp.Handler {
	return stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		// Only GET/HEAD reach the SPA route in Node (Fastify's catch-all is a
		// GET route, which also answers HEAD). Anything else keeps the package's
		// JSON 404 envelope; Node's Fastify default body for unknown methods is
		// different, but that path is router.go's catch-all, not the SPA's.
		if r.Method != stdhttp.MethodGet && r.Method != stdhttp.MethodHead {
			writeStaticNotFound(w, r)
			return
		}
		if fsys == nil {
			writeStaticNotFound(w, r)
			return
		}
		// Deliberately the raw request URI (query included): Node compares
		// req.raw.url in main.ts:44, so /api?x=1 falls back to index.html there.
		if isAPIPath(r.URL.RequestURI()) {
			writeStaticNotFound(w, r)
			return
		}

		// The static plugin resolves files against the decoded path (query
		// stripped), so file lookup uses r.URL.Path while the prefix check
		// above stays on the raw URI — same split as Node.
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == "" {
			serveStaticIndex(w, r, fsys)
			return
		}
		if file, info, ok := openStaticFile(fsys, name); ok {
			serveStaticFile(w, r, name, file, info)
			return
		}
		serveStaticIndex(w, r, fsys)
	})
}

// staticHandler is the Config-bound wiring helper for router.go's @hook: static
// marker. It prefers the go:embed FS (T5.1) so the shipped binary serves the SPA
// from any working directory; a checkout that has not run `make web` embeds no
// index.html, and then the handler keeps resolving the frontend from WEB_DIST /
// apps/web/dist at call time (stage-2 bridge, not at init, so tests and
// deployments can still move the directory).
//
// Wiring note for T2.9: StaticHandler also renders the JSON 404 envelope for API
// prefixes and for non-GET/HEAD methods, so the SPA handler can replace the
// existing `mux.HandleFunc("/", handleNotFound)` catch-all instead of being
// mounted beside it — registering "/" twice panics in Go 1.22+ ServeMux.
func (s *Server) staticHandler() stdhttp.Handler {
	if embedded := web.FS(); embedded != nil {
		return StaticHandler(embedded)
	}
	return StaticHandler(DevStaticFS())
}

// DevStaticFS returns the on-disk built frontend (apps/web/dist) as an fs.FS,
// or nil when it is absent. It is the stage-2 bridge for the Go service and
// stays as the fallback for checkouts that have not run `make web` (no embedded
// frontend, see web.FS): Node serves from that directory, so local runs and the
// Gate G2 curl checks can exercise real files and real Last-Modified/ETag
// headers.
//
// The directory is resolved from WEB_DIST when set, otherwise from the usual
// working directories: the repo root ("apps/web/dist"), apps/api-go
// ("../web/dist"), and the package directory used by `go test`
// ("../../../web/dist" from apps/api-go/internal/http).
func DevStaticFS() fs.FS {
	candidates := []string{"apps/web/dist", "../web/dist", "../../web/dist", "../../../web/dist"}
	if dir := os.Getenv("WEB_DIST"); dir != "" {
		candidates = []string{dir}
	}
	for _, dir := range candidates {
		// A clean checkout also has internal/web/dist/.gitkeep. From this
		// package that directory precedes the actual frontend build.
		files := os.DirFS(dir)
		if info, err := fs.Stat(files, "index.html"); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			return files
		}
	}
	return nil
}

// isAPIPath reports whether the raw request URI belongs to the API surface
// (main.ts:28,44): exact match on the prefix without its slash (/api) or a
// prefix match on the slash-terminated form (/api/…). /apifoo is therefore NOT
// an API path — measured case 20 really returns index.html.
func isAPIPath(uri string) bool {
	for _, prefix := range apiPrefixes {
		if uri == strings.TrimSuffix(prefix, "/") || strings.HasPrefix(uri, prefix) {
			return true
		}
	}
	return false
}

// serveStaticIndex renders index.html for the root request and for every
// non-API path the file system does not resolve (SPA deep links).
func serveStaticIndex(w stdhttp.ResponseWriter, r *stdhttp.Request, fsys fs.FS) {
	file, info, ok := openStaticFile(fsys, "index.html")
	if !ok {
		writeStaticNotFound(w, r)
		return
	}
	serveStaticFile(w, r, "index.html", file, info)
}

// openStaticFile opens name and reports whether it is a regular file. Errors and
// directories are "not found" for the SPA: Node's wildcard:false static routes
// only exist for files, and everything else falls through to the catch-all.
func openStaticFile(fsys fs.FS, name string) (fs.File, fs.FileInfo, bool) {
	file, err := fsys.Open(name)
	if err != nil {
		return nil, nil, false
	}
	info, err := file.Stat()
	if err != nil || info.IsDir() {
		_ = file.Close()
		return nil, nil, false
	}
	return file, info, true
}

// staticETag renders the weak validator @fastify/send emits:
// W/"<size hex>-<mtime ms hex>". The mtime is Node's Date.getTime() value, i.e.
// the file timestamp rounded to the nearest millisecond — not truncated. The
// difference is visible on files written by tools that keep nanosecond mtimes
// (the Vite build output really does: …659.5063 ms → Node …660).
func staticETag(info fs.FileInfo) string {
	return staticETagFor(info.Size(), info.ModTime())
}

// staticETagFor renders the same weak validator from an explicit size and mtime.
// The embedded frontend has no fs.FileInfo mtime (go:embed drops it), so
// serveStaticFile feeds it the build-time value from internal/web/metadata.
func staticETagFor(size int64, modTime time.Time) string {
	const nanosecondsPerMillisecond = int64(time.Millisecond)
	// Round half away from zero, matching Date.getTime() for the post-1970
	// timestamps a checked-out working tree can contain.
	ms := modTime.UnixNano() / nanosecondsPerMillisecond
	if remainder := modTime.UnixNano() % nanosecondsPerMillisecond; remainder >= nanosecondsPerMillisecond/2 || remainder <= -nanosecondsPerMillisecond/2 {
		if remainder > 0 {
			ms++
		} else {
			ms--
		}
	}
	return fmt.Sprintf(`W/"%x-%x"`, size, ms)
}

// serveStaticFile writes file with the headers @fastify/static emits for it.
func serveStaticFile(w stdhttp.ResponseWriter, r *stdhttp.Request, name string, file fs.File, info fs.FileInfo) {
	defer func() { _ = file.Close() }()

	header := w.Header()
	header.Set("Cache-Control", staticCacheControl)
	if contentType := staticContentType(info.Name()); contentType != "" {
		header.Set("Content-Type", contentType)
	}
	// @fastify/send computes ETag as W/"<size in hex>-<mtime ms in hex>", where
	// the mtime is JavaScript's Date.getTime(): integer milliseconds obtained by
	// ROUNDING a sub-millisecond file timestamp. Measured on the real dist build:
	// mtimeMs 1795546700659.5063 → Node ETag ...-1a20eec5b74 (…660), while
	// UnixMilli() alone truncates to …659. Go's ServeContent never invents an
	// ETag, so set the Node-compatible one; it also lets ServeContent answer
	// conditional requests (If-None-Match / If-Modified-Since) with 304 like Node.
	//
	// go:embed zeroes ModTime (T5.1), which used to mean no validator at all: the
	// hashed asset was re-sent in full on every request (TD-06). The Makefile's
	// `web` target now records the size and millisecond mtime of each copied file
	// (internal/web/genmeta), and that table stands in for the missing timestamp,
	// so embedded files answer the same validators as on-disk ones. When the table
	// has no entry (binary built without `make web`) the old behaviour stands: no
	// ETag/Last-Modified is claimed rather than inventing one.
	modTime := info.ModTime()
	if modTime.IsZero() {
		if meta, ok := web.Lookup(name); ok {
			modTime = meta.ModTime()
			header.Set("ETag", staticETagFor(meta.Size, modTime))
		}
	} else {
		header.Set("ETag", staticETag(info))
	}

	content, ok := file.(io.ReadSeeker)
	if !ok {
		// fs.FS only guarantees sequential reads; ServeContent needs random
		// access for Range requests, so buffer the (small, frontend) file.
		data, err := io.ReadAll(file)
		if err != nil {
			writeStaticNotFound(w, r)
			return
		}
		content = bytes.NewReader(data)
	}
	stdhttp.ServeContent(w, r, info.Name(), modTime, content)
}

// staticContentType returns the Node-compatible Content-Type for name, falling
// back to the platform mime table and finally to the octet-stream default that
// @fastify/send uses for unknown extensions.
func staticContentType(name string) string {
	ext := strings.ToLower(pathExt(name))
	if contentType, ok := staticContentTypes[ext]; ok {
		return contentType
	}
	if contentType := mime.TypeByExtension(ext); contentType != "" {
		return contentType
	}
	return "application/octet-stream"
}

// pathExt is filepath.Ext without importing path/filepath into the request path:
// static names always use forward slashes (io/fs contract).
func pathExt(name string) string {
	if index := strings.LastIndexByte(name, '/'); index >= 0 {
		name = name[index+1:]
	}
	if index := strings.LastIndexByte(name, '.'); index >= 0 && index > 0 {
		return name[index:]
	}
	return ""
}

// writeStaticNotFound renders the JSON 404 envelope measured on the Node
// service for API prefixes and for a nil/missing FS:
// {"success":false,"message":"资源不存在","code":"NOT_FOUND"} (Content-Type
// application/json; charset=utf-8). Written through the T2.5 envelope writer so
// every 404 in the Go service stays identical.
func writeStaticNotFound(w stdhttp.ResponseWriter, r *stdhttp.Request) {
	WriteError(w, r, NewAPIError(CodeNotFound, ""))
}
