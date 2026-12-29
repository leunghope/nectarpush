package http

import (
	"io/fs"
	stdhttp "net/http"
	"net/http/httptest"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/web"
)

// TestStaticEmbeddedAssetsCarryValidators pins TD-06: the go:embed frontend has
// no file mtimes, so before internal/web/genmeta ran the served SPA answered no
// ETag/Last-Modified and every navigation re-downloaded the hashed 517KB bundle
// with a full 200. The build-time metadata table restores the validators the
// on-disk path (and Node) always had, and conditional requests must answer 304.
//
// Skipped when the binary embeds no frontend (`make web` never ran) — that state
// is legitimate and keeps the stage-2 on-disk bridge.
func TestStaticEmbeddedAssetsCarryValidators(t *testing.T) {
	if !web.Available() {
		missingBuildDependency(t, "no embedded frontend; run make web to populate internal/web/dist")
	}
	if web.Recorded() == 0 {
		missingBuildDependency(t, "internal/web/embedmeta_gen.go is empty; run make web")
	}
	if _, ok := web.Lookup("index.html"); !ok {
		// A populated table without index.html means the generator ran over the
		// wrong directory — that is a regression, not an unbuilt checkout.
		t.Fatal("embedded metadata is populated but has no entry for index.html")
	}

	fsys := web.FS()
	handler := StaticHandler(fsys)

	// 1. index.html at / carries both validators.
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(stdhttp.MethodGet, "/", nil))
	if recorder.Code != stdhttp.StatusOK {
		t.Fatalf("GET /: status = %d, want 200", recorder.Code)
	}
	header := recorder.Result().Header
	etag := header.Get("ETag")
	if etag == "" {
		t.Fatal("GET /: ETag is empty for an embedded file (TD-06 regression)")
	}
	if header.Get("Last-Modified") == "" {
		t.Fatal("GET /: Last-Modified is empty for an embedded file")
	}
	if meta, _ := web.Lookup("index.html"); etag != staticETagFor(meta.Size, meta.ModTime()) {
		t.Fatalf("GET /: ETag = %q, want %q built from the generated metadata",
			etag, staticETagFor(meta.Size, meta.ModTime()))
	}

	// 2. A hashed asset answers 304 to a request that carries its ETag, which is
	// what makes the embedded binary behave like Node's @fastify/static.
	assets, err := fs.Glob(fsys, "assets/*.js")
	if err != nil || len(assets) == 0 {
		t.Fatalf("no built JS asset to revalidate (err=%v)", err)
	}
	asset := assets[0]
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(stdhttp.MethodGet, "/"+asset, nil))
	if recorder.Code != stdhttp.StatusOK {
		t.Fatalf("GET /%s: status = %d, want 200", asset, recorder.Code)
	}
	assetETag := recorder.Result().Header.Get("ETag")
	if assetETag == "" {
		t.Fatalf("GET /%s: ETag is empty (TD-06 regression)", asset)
	}

	conditional := httptest.NewRequest(stdhttp.MethodGet, "/"+asset, nil)
	conditional.Header.Set("If-None-Match", assetETag)
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, conditional)
	if recorder.Code != stdhttp.StatusNotModified {
		t.Fatalf("GET /%s with If-None-Match: status = %d, want 304", asset, recorder.Code)
	}
	if body := recorder.Body.String(); body != "" {
		t.Errorf("304 body = %q, want empty", body)
	}
}
