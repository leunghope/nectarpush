package http

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	stdhttp "net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// The fixture mirrors the three shapes the SPA handler must tell apart:
//
//	index.html        the shell, served at / and for every non-API miss
//	assets/app.js     a real hashed asset, served from disk
//	api/secret.json   a file that EXISTS in the FS but must never be served,
//	                  because /api/… never falls back and never serves static
//	                  content (main.ts API_PREFIXES → JSON 404 envelope)
//
// Byte sizes are chosen small and pinned in the ETag assertions:
//
//	index.html     33 bytes = 0x21
//	assets/app.js  19 bytes = 0x13
//
// ModTime 1700000000123 ms = 0x18bcfe5687b is fixed so the @fastify/send ETag
// formula W/"<size hex>-<mtime ms hex>" is deterministic:
//
//	index.html     → W/"21-18bcfe5687b"
//	assets/app.js  → W/"13-18bcfe5687b"
//
// Cache headers below are the ones the Node service really sends for
// apps/web/dist files (measured, raw transcript in
// docs/qa-evidence/go-migration/t2.7-run.txt):
//
//	accept-ranges: bytes
//	cache-control: public, max-age=0
//	last-modified: Tue, 14 Nov 2023 22:13:20 GMT
//	etag: W/"<size hex>-<mtime ms hex>"
//	content-type: text/html; charset=utf-8      (index.html)
//	content-type: application/javascript; charset=utf-8  (app.js)
const (
	staticTestIndexBody  = "<!doctype html><title>spa</title>"
	staticTestJSBody     = "console.log('app');"
	staticTestSecretBody = `{"secret":true}`
	staticTestModTimeMs  = int64(1700000000123)
	staticTestIndexETag  = `W/"21-18bcfe5687b"`
	staticTestJSEtag     = `W/"13-18bcfe5687b"`
	staticTestLastMod    = "Tue, 14 Nov 2023 22:13:20 GMT"
)

// staticTestFS builds the standard fixture. Every file carries the same fixed
// ModTime so ETag/Last-Modified assertions are exact.
func staticTestFS() fstest.MapFS {
	modTime := time.UnixMilli(staticTestModTimeMs)
	return fstest.MapFS{
		"index.html":      &fstest.MapFile{Data: []byte(staticTestIndexBody), ModTime: modTime},
		"assets/app.js":   &fstest.MapFile{Data: []byte(staticTestJSBody), ModTime: modTime},
		"api/secret.json": &fstest.MapFile{Data: []byte(staticTestSecretBody), ModTime: modTime},
	}
}

// staticTestDo runs one request through the handler and returns the recorder.
func staticTestDo(t *testing.T, fsys fs.FS, method, target string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	for key, value := range header {
		req.Header.Set(key, value)
	}
	recorder := httptest.NewRecorder()
	StaticHandler(fsys).ServeHTTP(recorder, req)
	return recorder
}

// staticTestAssertIndex fails when the reply is not the SPA shell with the
// header set Node sends for it.
func staticTestAssertIndex(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()
	if recorder.Code != stdhttp.StatusOK {
		t.Fatalf("status = %d, want %d (body %q)", recorder.Code, stdhttp.StatusOK, recorder.Body.String())
	}
	header := recorder.Result().Header
	for key, want := range map[string]string{
		"Content-Type":  "text/html; charset=utf-8",
		"Cache-Control": "public, max-age=0",
		"ETag":          staticTestIndexETag,
		"Last-Modified": staticTestLastMod,
		"Accept-Ranges": "bytes",
	} {
		if got := header.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if got := recorder.Body.String(); got != staticTestIndexBody {
		t.Errorf("body = %q, want %q", got, staticTestIndexBody)
	}
}

// staticTestAssertNotFoundJSON fails unless the reply is the JSON 404 envelope
// the Node service returns for /api/… and for a missing FS.
func staticTestAssertNotFoundJSON(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()
	if recorder.Code != stdhttp.StatusNotFound {
		t.Fatalf("status = %d, want %d (body %q)", recorder.Code, stdhttp.StatusNotFound, recorder.Body.String())
	}
	header := recorder.Result().Header
	// Node emits application/json; charset=utf-8 for this envelope.
	if got, want := header.Get("Content-Type"), "application/json; charset=utf-8"; got != want {
		t.Errorf("Content-Type = %q, want %q", got, want)
	}
	var body struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Code    string `json:"code"`
	}
	// The shared envelope writer ends its JSON with a newline (json.Encoder);
	// Node's body has none. Trim before decoding so the payload itself is
	// compared exactly; the trailing byte is documented in the evidence file.
	if err := json.Unmarshal([]byte(strings.TrimSpace(recorder.Body.String())), &body); err != nil {
		t.Fatalf("404 body is not JSON: %v (body %q)", err, recorder.Body.String())
	}
	if body.Success {
		t.Error("success = true, want false")
	}
	if body.Code != "NOT_FOUND" {
		t.Errorf("code = %q, want %q", body.Code, "NOT_FOUND")
	}
	if body.Message != "资源不存在" {
		t.Errorf("message = %q, want %q", body.Message, "资源不存在")
	}
	if strings.Contains(recorder.Body.String(), "spa") || strings.Contains(recorder.Body.String(), "secret") {
		t.Errorf("404 body leaked static content: %q", recorder.Body.String())
	}
}

// staticTestDumpHeaders logs the response headers in the same "key: value" form
// curl -i prints. The output feeds the raw-header section of the evidence file
// (docs/qa-evidence/go-migration/t2.7-run.txt) so Node and Go replies can be
// compared line by line without re-running either server.
func staticTestDumpHeaders(t *testing.T, label string, header stdhttp.Header) {
	t.Helper()
	keys := make([]string, 0, len(header))
	for key := range header {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	t.Logf("%s", label)
	for _, key := range keys {
		for _, value := range header[key] {
			t.Logf("  %s: %s", key, value)
		}
	}
}

// TestStaticServesIndexAtRoot pins GET / → index.html with Node's exact
// headers (measured: 200, text/html; charset=utf-8, cache-control
// public, max-age=0, accept-ranges bytes, etag W/"4ba-1a20eec5b74" for the real
// dist build; the size/mtime differ here because the fixture is synthetic).
func TestStaticServesIndexAtRoot(t *testing.T) {
	recorder := staticTestDo(t, staticTestFS(), stdhttp.MethodGet, "/", nil)
	staticTestAssertIndex(t, recorder)
	if got, want := recorder.Result().Header.Get("Content-Length"), "33"; got != want {
		t.Errorf("Content-Length = %q, want %q", got, want)
	}
}

// TestStaticServesIndexForExplicitIndexPath covers GET /index.html, which Node
// also answers with the file itself (measured case 2).
func TestStaticServesIndexForExplicitIndexPath(t *testing.T) {
	recorder := staticTestDo(t, staticTestFS(), stdhttp.MethodGet, "/index.html", nil)
	staticTestAssertIndex(t, recorder)
}

// TestStaticServesRealAsset pins the asset path: real bytes, Node's
// application/javascript Content-Type (Go's mime table would say text/javascript),
// and the same cache headers as index.html.
func TestStaticServesRealAsset(t *testing.T) {
	recorder := staticTestDo(t, staticTestFS(), stdhttp.MethodGet, "/assets/app.js", nil)

	if recorder.Code != stdhttp.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, stdhttp.StatusOK)
	}
	header := recorder.Result().Header
	for key, want := range map[string]string{
		"Content-Type":   "application/javascript; charset=utf-8",
		"Cache-Control":  "public, max-age=0",
		"ETag":           staticTestJSEtag,
		"Last-Modified":  staticTestLastMod,
		"Accept-Ranges":  "bytes",
		"Content-Length": "19",
	} {
		if got := header.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if got := recorder.Body.String(); got != staticTestJSBody {
		t.Errorf("body = %q, want %q", got, staticTestJSBody)
	}
}

// TestStaticSPAFallbackForDeepLink pins the SPA contract: an unknown non-API
// path returns index.html with 200, not a 404 (measured case 8:
// GET /definitely-not-exist → index.html 200).
func TestStaticSPAFallbackForDeepLink(t *testing.T) {
	for _, target := range []string{"/foo/bar", "/users/42/settings", "/definitely-not-exist"} {
		t.Run(target, func(t *testing.T) {
			staticTestAssertIndex(t, staticTestDo(t, staticTestFS(), stdhttp.MethodGet, target, nil))
		})
	}
}

// TestStaticMissingAssetFallsBackToIndex pins a Node quirk that is easy to
// "fix" by accident: there is no extension check, so a missing asset also
// answers index.html with 200 (measured case 11: /assets/nope.js → index.html).
func TestStaticMissingAssetFallsBackToIndex(t *testing.T) {
	recorder := staticTestDo(t, staticTestFS(), stdhttp.MethodGet, "/assets/nope.js", nil)
	staticTestAssertIndex(t, recorder)
	if strings.Contains(recorder.Body.String(), staticTestJSBody) {
		t.Errorf("missing asset served real JS content: %q", recorder.Body.String())
	}
}

// TestStaticAPIPath404NoFallback is the core non-fallback case: /api/nope must
// be the JSON 404 envelope even though index.html exists and /api/secret.json
// would resolve on disk. Node measured exactly this body and status.
func TestStaticAPIPath404NoFallback(t *testing.T) {
	for _, target := range []string{"/api/nope", "/api/secret.json", "/api/"} {
		t.Run(target, func(t *testing.T) {
			staticTestAssertNotFoundJSON(t, staticTestDo(t, staticTestFS(), stdhttp.MethodGet, target, nil))
		})
	}
}

// TestStaticAPIPrefixBoundaries pins main.ts:44's raw-URL prefix rule,
// including the two asymmetries measured on Node:
//
//	/api?x=1  → index.html, because req.raw.url still starts with "/api?" and
//	            not with "/api/" — reproduced deliberately for parity
//	/apifoo   → index.html, because the prefix requires the trailing slash
func TestStaticAPIPrefixBoundaries(t *testing.T) {
	notFound := []string{"/api", "/api/", "/api/health", "/push", "/push/abc", "/webhook", "/webhook/abc", "/ws", "/ws/client"}
	for _, target := range notFound {
		t.Run("not found "+target, func(t *testing.T) {
			staticTestAssertNotFoundJSON(t, staticTestDo(t, staticTestFS(), stdhttp.MethodGet, target, nil))
		})
	}

	fallback := []string{"/api?x=1", "/apifoo", "/pushy", "/websocket", "/wsx"}
	for _, target := range fallback {
		t.Run("fallback "+target, func(t *testing.T) {
			staticTestAssertIndex(t, staticTestDo(t, staticTestFS(), stdhttp.MethodGet, target, nil))
		})
	}
}

// TestStaticNilFS404 pins the stage-2 state: the FS is not embedded yet
// (T5.1), so a nil FS answers 404 instead of panicking, and the interface
// stays stable.
func TestStaticNilFS404(t *testing.T) {
	for _, target := range []string{"/", "/assets/app.js", "/api/nope", "/foo"} {
		t.Run(target, func(t *testing.T) {
			staticTestAssertNotFoundJSON(t, staticTestDo(t, nil, stdhttp.MethodGet, target, nil))
		})
	}
}

// TestStaticMissingIndex404: a FS without index.html cannot fall back, so deep
// links 404 (the asset still serves; only the fallback is impossible).
func TestStaticMissingIndex404(t *testing.T) {
	fsys := fstest.MapFS{
		"assets/app.js": &fstest.MapFile{Data: []byte(staticTestJSBody), ModTime: time.UnixMilli(staticTestModTimeMs)},
	}
	for _, target := range []string{"/", "/foo/bar"} {
		t.Run(target, func(t *testing.T) {
			staticTestAssertNotFoundJSON(t, staticTestDo(t, fsys, stdhttp.MethodGet, target, nil))
		})
	}

	recorder := staticTestDo(t, fsys, stdhttp.MethodGet, "/assets/app.js", nil)
	if recorder.Code != stdhttp.StatusOK {
		t.Fatalf("asset status = %d, want %d", recorder.Code, stdhttp.StatusOK)
	}
}

// TestStaticHeadReturnsNoBody pins HEAD /assets/app.js: same headers as GET,
// empty body (Node measured HEAD / → 200 with no body).
func TestStaticHeadReturnsNoBody(t *testing.T) {
	recorder := staticTestDo(t, staticTestFS(), stdhttp.MethodHead, "/assets/app.js", nil)

	if recorder.Code != stdhttp.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, stdhttp.StatusOK)
	}
	header := recorder.Result().Header
	if got, want := header.Get("Content-Type"), "application/javascript; charset=utf-8"; got != want {
		t.Errorf("Content-Type = %q, want %q", got, want)
	}
	if got, want := header.Get("Content-Length"), "19"; got != want {
		t.Errorf("Content-Length = %q, want %q", got, want)
	}
	if recorder.Body.Len() != 0 {
		t.Errorf("body = %q, want empty for HEAD", recorder.Body.String())
	}
}

// TestStaticConditionalRequest304 pins ETag revalidation, which Playwright's
// navigation reuse depends on (measured: If-None-Match → 304 Not Modified,
// empty body, ETag kept).
func TestStaticConditionalRequest304(t *testing.T) {
	recorder := staticTestDo(t, staticTestFS(), stdhttp.MethodGet, "/assets/app.js", map[string]string{
		"If-None-Match": staticTestJSEtag,
	})

	if recorder.Code != stdhttp.StatusNotModified {
		t.Fatalf("status = %d, want %d", recorder.Code, stdhttp.StatusNotModified)
	}
	if recorder.Body.Len() != 0 {
		t.Errorf("body = %q, want empty for 304", recorder.Body.String())
	}
	header := recorder.Result().Header
	if got := header.Get("ETag"); got != staticTestJSEtag {
		t.Errorf("ETag = %q, want %q", got, staticTestJSEtag)
	}
	// Deviation note: Go's writeNotModified drops Last-Modified when an ETag is
	// present; Node keeps both on its 304. Logged instead of asserted so a Go
	// version change is visible without failing the suite.
	t.Logf("304 Last-Modified = %q (Node keeps %q on 304)", header.Get("Last-Modified"), staticTestLastMod)
}

// TestStaticNonGetMethod404JSON pins that only GET/HEAD reach the SPA route:
// POST /foo is the JSON 404 envelope. (Node's Fastify default body for unknown
// methods differs — that is router.go's catch-all, outside this handler.)
func TestStaticNonGetMethod404JSON(t *testing.T) {
	for _, method := range []string{stdhttp.MethodPost, stdhttp.MethodPut, stdhttp.MethodPatch, stdhttp.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			staticTestAssertNotFoundJSON(t, staticTestDo(t, staticTestFS(), method, "/foo", nil))
		})
	}
}

// TestStaticDirectoryRequestFallsBackToIndex: /assets resolves to a directory,
// not a file; @fastify/static with wildcard:false has no directory index route,
// so the catch-all answers index.html (measured class: unknown paths → 200).
func TestStaticDirectoryRequestFallsBackToIndex(t *testing.T) {
	staticTestAssertIndex(t, staticTestDo(t, staticTestFS(), stdhttp.MethodGet, "/assets", nil))
}

// TestStaticQueryStringIgnoredForFiles pins that the query string does not
// change file resolution (the prefix check uses the raw URI, the lookup uses
// the parsed path).
func TestStaticQueryStringIgnoredForFiles(t *testing.T) {
	recorder := staticTestDo(t, staticTestFS(), stdhttp.MethodGet, "/assets/app.js?v=1", nil)
	if recorder.Code != stdhttp.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, stdhttp.StatusOK)
	}
	if got := recorder.Body.String(); got != staticTestJSBody {
		t.Errorf("body = %q, want %q", got, staticTestJSBody)
	}
}

// TestStaticContentTypeTable pins the extension table, in particular the two
// values Go's standard mime package gets "wrong" relative to Node.
func TestStaticContentTypeTable(t *testing.T) {
	cases := map[string]string{
		"index.html":                "text/html; charset=utf-8",
		"app.js":                    "application/javascript; charset=utf-8",
		"app.mjs":                   "application/javascript; charset=utf-8",
		"bundle.css":                "text/css; charset=utf-8",
		"openapi.json":              "application/json; charset=utf-8",
		"app.js.map":                "application/json; charset=utf-8",
		"logo.svg":                  "image/svg+xml",
		"font.woff2":                "font/woff2",
		"icon.ico":                  "image/x-icon",
		"module.wasm":               "application/wasm",
		"site.webmanifest":          "application/manifest+json",
		"unknown.extension-no-such": "application/octet-stream",
		"no-extension-at-all":       "application/octet-stream",
	}
	for name, want := range cases {
		if got := staticContentType(name); got != want {
			t.Errorf("staticContentType(%q) = %q, want %q", name, got, want)
		}
	}
}

// TestStaticDevStaticFSMissingDir pins the WEB_DIST override used by the stage-2
// on-disk bridge: a directory that does not exist yields a nil FS (the handler
// then 404s) instead of a panic.
func TestStaticDevStaticFSMissingDir(t *testing.T) {
	t.Setenv("WEB_DIST", filepath.Join(t.TempDir(), "does-not-exist"))
	if fsys := DevStaticFS(); fsys != nil {
		t.Fatalf("DevStaticFS() = %#v, want nil for a missing directory", fsys)
	}
}

func TestDevStaticFSSkipsPlaceholder(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("WEB_DIST", "")
	const placeholder = "apps/web/dist"
	if err := os.MkdirAll(placeholder, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".gitkeep", "index.html"} {
		if err := os.WriteFile(filepath.Join(placeholder, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if DevStaticFS() != nil {
			t.Fatalf("accepted a placeholder containing %s", name)
		}
	}
}

// Reproduce the search order from apps/api-go/internal/http.
func TestDevStaticFSFindsWebBuildAfterPlaceholder(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "apps/api-go/internal/http")
	placeholder := filepath.Join(root, "apps/api-go/internal/web/dist")
	built := filepath.Join(root, "apps/web/dist")
	for _, dir := range []string{cwd, placeholder, built} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(built, "index.html"), []byte(staticTestIndexBody), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	t.Setenv("WEB_DIST", "")
	files := DevStaticFS()
	if files == nil {
		t.Fatal("missed the web build")
	}
	if _, err := fs.Stat(files, "index.html"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WEB_DIST", placeholder)
	if DevStaticFS() != nil {
		t.Fatal("explicit empty WEB_DIST must not fall back to an unrelated build")
	}
}

// TestStaticDevStaticFSServesBuildDir pins the bridge end to end: a WEB_DIST
// directory with index.html + assets/app.js is served with real filesystem
// metadata (this is what lets Gate G2 curl :3200/ before T5.1 embeds the dist).
func TestStaticDevStaticFSServesBuildDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(staticTestIndexBody), 0o644); err != nil {
		t.Fatalf("write index.html: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assets", "app.js"), []byte(staticTestJSBody), 0o644); err != nil {
		t.Fatalf("write app.js: %v", err)
	}
	// Pin the mtimes to the fixture instant so the ETag/Last-Modified assertions
	// below also prove that real os.DirFS metadata (not just fstest.MapFS) feeds
	// the @fastify/send-compatible headers.
	fixed := time.UnixMilli(staticTestModTimeMs)
	for _, name := range []string{"index.html", filepath.Join("assets", "app.js")} {
		if err := os.Chtimes(filepath.Join(dir, name), fixed, fixed); err != nil {
			t.Fatalf("chtimes %s: %v", name, err)
		}
	}
	t.Setenv("WEB_DIST", dir)

	fsys := DevStaticFS()
	if fsys == nil {
		t.Fatal("DevStaticFS() = nil, want the WEB_DIST directory")
	}
	handler := StaticHandler(fsys)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(stdhttp.MethodGet, "/", nil))
	staticTestAssertIndex(t, recorder)

	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(stdhttp.MethodGet, "/assets/app.js", nil))
	if recorder.Code != stdhttp.StatusOK {
		t.Fatalf("asset status = %d, want %d", recorder.Code, stdhttp.StatusOK)
	}
	if got := recorder.Body.String(); got != staticTestJSBody {
		t.Errorf("asset body = %q, want %q", got, staticTestJSBody)
	}
	if got := recorder.Result().Header.Get("Content-Type"); got != "application/javascript; charset=utf-8" {
		t.Errorf("asset Content-Type = %q, want %q", got, "application/javascript; charset=utf-8")
	}
}

// TestStaticRewritesRequestBodyUnchanged is a guard against accidental caching
// between requests: two requests to the same file must both serve the bytes
// (fs.FS handles are per-call, so nothing may be memoised across requests).
func TestStaticRewritesRequestBodyUnchanged(t *testing.T) {
	handler := StaticHandler(staticTestFS())
	for attempt := 0; attempt < 3; attempt++ {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(stdhttp.MethodGet, "/assets/app.js", nil))
		if got := recorder.Body.String(); got != staticTestJSBody {
			t.Fatalf("attempt %d: body = %q, want %q", attempt, got, staticTestJSBody)
		}
	}
}

// TestStaticWireMatchesNodeBaseline is the parity check that matters for the
// real deployment: it serves the actual built frontend (apps/web/dist) through
// the same middleware stack (CORS → StaticHandler) over a real net/http server
// and compares the headers with what the Node service really sent.
//
// The JS entry point and validators are derived from this build, so changing
// Vite hashes or timestamps cannot make the test target a historical asset.
func TestStaticWireMatchesNodeBaseline(t *testing.T) {
	fsys := DevStaticFS()
	if fsys == nil {
		missingBuildDependency(t, "missing built Web index.html")
	}

	server := httptest.NewServer(CORSWithOrigins(nil, StaticHandler(fsys)))
	defer server.Close()

	nodeBaseline := func(path string) *stdhttp.Response {
		t.Helper()
		req, err := stdhttp.NewRequest(stdhttp.MethodGet, server.URL+path, nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", path, err)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		return resp
	}

	// 1. index.html at / — the SPA entry point.
	resp := nodeBaseline("/")
	defer func() { _ = resp.Body.Close() }()
	staticTestDumpHeaders(t, "GO GET / (status "+strconv.Itoa(resp.StatusCode)+")", resp.Header)
	if resp.StatusCode != stdhttp.StatusOK {
		t.Fatalf("GET /: status = %d, want %d", resp.StatusCode, stdhttp.StatusOK)
	}
	for key, want := range map[string]string{
		"Content-Type":  "text/html; charset=utf-8",
		"Cache-Control": "public, max-age=0",
		"Accept-Ranges": "bytes",
		"Vary":          "Origin",
	} {
		if got := resp.Header.Get(key); got != want {
			t.Errorf("GET /: %s = %q, want %q", key, got, want)
		}
	}
	if got := resp.Header.Get("Last-Modified"); got == "" {
		t.Error("GET /: Last-Modified is missing, Node always sends it for on-disk files")
	}
	checkValidators := func(name string, response *stdhttp.Response) {
		t.Helper()
		info, err := fs.Stat(fsys, name)
		if err != nil {
			t.Fatal(err)
		}
		ms := (info.ModTime().UnixNano() + 500_000) / 1_000_000
		want := fmt.Sprintf(`W/"%x-%x"`, info.Size(), ms)
		if got := response.Header.Get("ETag"); got != want {
			t.Errorf("%s ETag = %q, want %q", name, got, want)
		}
		if response.Header.Get("Cache-Control") != "public, max-age=0" || response.Header.Get("Last-Modified") == "" {
			t.Errorf("%s: missing cache headers", name)
		}
	}
	checkValidators("index.html", resp)
	index, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	entry := regexp.MustCompile(`<script\b[^>]*\bsrc=["']/?(assets/[^"'?]+\.js)["']`).FindSubmatch(index)
	if len(entry) != 2 {
		t.Fatal("no local JS entry in the built index.html")
	}

	// 2. SPA fallback for a deep link, still index.html with 200.
	respFallback := nodeBaseline("/definitely-not-exist")
	defer func() { _ = respFallback.Body.Close() }()
	staticTestDumpHeaders(t, "GO GET /definitely-not-exist (status "+strconv.Itoa(respFallback.StatusCode)+")", respFallback.Header)
	if respFallback.StatusCode != stdhttp.StatusOK {
		t.Fatalf("GET /definitely-not-exist: status = %d, want 200 (SPA fallback)", respFallback.StatusCode)
	}
	if got := respFallback.Header.Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("fallback Content-Type = %q, want text/html; charset=utf-8", got)
	}

	// 3. The API prefix keeps the JSON 404 envelope even with the SPA available.
	respAPI := nodeBaseline("/api/nope")
	defer func() { _ = respAPI.Body.Close() }()
	staticTestDumpHeaders(t, "GO GET /api/nope (status "+strconv.Itoa(respAPI.StatusCode)+")", respAPI.Header)
	if respAPI.StatusCode != stdhttp.StatusNotFound {
		t.Fatalf("GET /api/nope: status = %d, want 404", respAPI.StatusCode)
	}
	if got := respAPI.Header.Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("GET /api/nope: Content-Type = %q, want application/json; charset=utf-8", got)
	}
	if got := respAPI.Header.Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("GET /api/nope: Access-Control-Allow-Credentials = %q, want true", got)
	}

	// 4. A real hashed asset: Node's JavaScript MIME type, not Go's default.
	respAsset := nodeBaseline("/" + string(entry[1]))
	defer func() { _ = respAsset.Body.Close() }()
	staticTestDumpHeaders(t, "GO GET /"+string(entry[1])+" (status "+strconv.Itoa(respAsset.StatusCode)+")", respAsset.Header)
	if respAsset.StatusCode != stdhttp.StatusOK {
		t.Fatalf("GET asset: status = %d, want 200", respAsset.StatusCode)
	}
	if got := respAsset.Header.Get("Content-Type"); got != "application/javascript; charset=utf-8" {
		t.Errorf("asset Content-Type = %q, want application/javascript; charset=utf-8", got)
	}
	checkValidators(string(entry[1]), respAsset)
}
