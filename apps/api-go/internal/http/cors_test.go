package http

import (
	"io"
	stdhttp "net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// The expected values in this file are not invented: every one of them was
// captured from the running Node service (apps/api/dist/main.js) with curl -i.
// The raw transcripts are stored in
// docs/qa-evidence/go-migration/t2.7-run.txt, and the reproduction commands are
// documented there as well:
//
//	PORT=3100 DATABASE_URL=file:/tmp/np-baseline.db SESSION_SECRET=x node apps/api/dist/main.js
//	CORS_ORIGINS='https://allowed.example, https://second.example' PORT=3200 node apps/api/dist/main.js
//
// Node reference replies (verbatim, lowercase header names as curl prints them):
//
//	OPTIONS /api/health                                            → 204
//	  vary: Origin, Access-Control-Request-Headers
//	  access-control-allow-origin: <reflected request Origin>
//	  access-control-allow-credentials: true
//	  access-control-allow-methods: GET,HEAD,PUT,PATCH,POST,DELETE
//	  access-control-allow-headers: content-type
//	  content-length: 0
//	  (no access-control-max-age — the maxAge option is null)
//
//	OPTIONS without Access-Control-Request-Headers → 204, same minus
//	  access-control-allow-headers, Vary still lists Access-Control-Request-Headers.
//
//	OPTIONS without Origin (or without Access-Control-Request-Method) → 400
//	  vary: Origin
//	  access-control-allow-credentials: true
//	  content-type: text/plain
//	  content-length: 25
//	  body: Invalid Preflight Request        (25 bytes, no trailing newline)
//	  access-control-allow-origin: <reflected> when an allowed Origin was sent
//
//	GET /api/health → 200, vary: Origin, access-control-allow-credentials: true,
//	  access-control-allow-origin: <reflected> when Origin sent.
//
//	Allowlist mode: a disallowed Origin gets NO access-control-allow-origin, but
//	  still access-control-allow-credentials: true, vary: Origin and a normal
//	  status. Preflight with a disallowed Origin is still 204 with the methods /
//	  headers / credentials trio and no allow-origin header.

// corsTestRecorder bundles a recorder with the handler that counts downstream
// invocations, so tests can prove OPTIONS is terminated by the middleware.
func corsTestRecorder(origins []string) (*httptest.ResponseRecorder, *int32, stdhttp.Handler) {
	var calls int32
	next := stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(stdhttp.StatusOK)
	})
	return httptest.NewRecorder(), &calls, CORSWithOrigins(origins, next)
}

// corsTestPreflight builds the request shape the browser sends for a JSON POST.
func corsTestPreflight(origin string) *stdhttp.Request {
	req := httptest.NewRequest(stdhttp.MethodOptions, "/api/health", nil)
	if origin != "" {
		req.Header.Set(corsHeaderOrigin, origin)
	}
	req.Header.Set(corsHeaderRequestMethod, stdhttp.MethodPost)
	req.Header.Set(corsHeaderRequestHeaders, "content-type")
	return req
}

func corsTestAssertHeader(t *testing.T, header stdhttp.Header, key, want string) {
	t.Helper()
	if got := header.Get(key); got != want {
		t.Errorf("%s = %q, want %q", key, got, want)
	}
}

func corsTestAssertNoHeader(t *testing.T, header stdhttp.Header, key string) {
	t.Helper()
	if got, ok := header[key]; ok {
		t.Errorf("%s must be absent, got %q", key, got)
	}
}

// TestCORSPreflightReflectAnyOrigin pins the CORS_ORIGINS-unset contract
// (origin: true, credentials: true) and, because it goes through a real
// net/http server rather than a ResponseRecorder, the actual wire headers.
func TestCORSPreflightReflectAnyOrigin(t *testing.T) {
	var calls int32
	next := stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		atomic.AddInt32(&calls, 1)
	})
	server := httptest.NewServer(CORSWithOrigins(nil, next))
	defer server.Close()

	req, err := stdhttp.NewRequest(stdhttp.MethodOptions, server.URL+"/api/health", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set(corsHeaderOrigin, "https://app.example")
	req.Header.Set(corsHeaderRequestMethod, stdhttp.MethodPost)
	req.Header.Set(corsHeaderRequestHeaders, "content-type")

	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("preflight request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != stdhttp.StatusNoContent {
		t.Fatalf("status = %d, want %d", resp.StatusCode, stdhttp.StatusNoContent)
	}
	header := resp.Header
	corsTestAssertHeader(t, header, corsHeaderVary, "Origin, Access-Control-Request-Headers")
	corsTestAssertHeader(t, header, corsHeaderAllowOrigin, "https://app.example")
	corsTestAssertHeader(t, header, corsHeaderAllowCredentials, "true")
	corsTestAssertHeader(t, header, corsHeaderAllowMethods, corsAllowMethods)
	corsTestAssertHeader(t, header, corsHeaderAllowHeaders, "content-type")
	// maxAge is null in main.ts, so Node omits the header entirely.
	corsTestAssertNoHeader(t, header, "Access-Control-Max-Age")

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if len(body) != 0 {
		t.Errorf("preflight body = %q, want empty", body)
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Errorf("wrapped handler called %d times for OPTIONS, want 0", got)
	}
	// Deviation, verified on a scratch Go server: net/http strips
	// Content-Length from 204 replies, while Node sends content-length: 0.
	// Browsers and Playwright do not observe this header on a 204.
	if got := header.Get("Content-Length"); got != "" {
		t.Logf("note: Content-Length on 204 = %q (Node sends %q; Go's server normally strips it)", got, "0")
	}
}

// TestCORSPreflightWithoutRequestHeaders verifies the allowedHeaders:null echo
// rule: no request headers ⇒ no allow-headers reply, but Vary still lists
// Access-Control-Request-Headers (measured on Node).
func TestCORSPreflightWithoutRequestHeaders(t *testing.T) {
	recorder, calls, handler := corsTestRecorder(nil)
	req := httptest.NewRequest(stdhttp.MethodOptions, "/api/health", nil)
	req.Header.Set(corsHeaderOrigin, "https://app.example")
	req.Header.Set(corsHeaderRequestMethod, stdhttp.MethodPost)

	handler.ServeHTTP(recorder, req)

	if recorder.Code != stdhttp.StatusNoContent {
		t.Fatalf("status = %d, want %d", recorder.Code, stdhttp.StatusNoContent)
	}
	header := recorder.Result().Header
	corsTestAssertHeader(t, header, corsHeaderVary, "Origin, Access-Control-Request-Headers")
	corsTestAssertHeader(t, header, corsHeaderAllowMethods, corsAllowMethods)
	corsTestAssertNoHeader(t, header, corsHeaderAllowHeaders)
	corsTestAssertNoHeader(t, header, "Access-Control-Max-Age")
	if got := atomic.LoadInt32(calls); got != 0 {
		t.Errorf("wrapped handler called %d times for OPTIONS, want 0", got)
	}
}

// TestCORSPreflightStrictRejectsMissingHeaders pins strictPreflight: an OPTIONS
// request missing Origin or Access-Control-Request-Method is answered 400
// text/plain with the 25-byte body, not the JSON envelope.
func TestCORSPreflightStrictRejectsMissingHeaders(t *testing.T) {
	cases := []struct {
		name   string
		origin string
		method string
	}{
		{name: "missing origin", origin: "", method: stdhttp.MethodPost},
		{name: "missing request method", origin: "https://app.example", method: ""},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			recorder, calls, handler := corsTestRecorder(nil)
			req := httptest.NewRequest(stdhttp.MethodOptions, "/api/health", nil)
			if testCase.origin != "" {
				req.Header.Set(corsHeaderOrigin, testCase.origin)
			}
			if testCase.method != "" {
				req.Header.Set(corsHeaderRequestMethod, testCase.method)
			}

			handler.ServeHTTP(recorder, req)

			if recorder.Code != stdhttp.StatusBadRequest {
				t.Fatalf("status = %d, want %d", recorder.Code, stdhttp.StatusBadRequest)
			}
			header := recorder.Result().Header
			corsTestAssertHeader(t, header, "Content-Type", "text/plain")
			corsTestAssertHeader(t, header, "Content-Length", "25")
			corsTestAssertHeader(t, header, corsHeaderVary, "Origin")
			corsTestAssertHeader(t, header, corsHeaderAllowCredentials, "true")
			if got, want := recorder.Body.String(), invalidPreflightBody; got != want {
				t.Errorf("body = %q, want %q", got, want)
			}
			if got := recorder.Body.Len(); got != 25 {
				t.Errorf("body length = %d, want 25", got)
			}
			// Node echoes the Origin on the strict rejection when it is allowed.
			if testCase.origin != "" {
				corsTestAssertHeader(t, header, corsHeaderAllowOrigin, testCase.origin)
			} else {
				corsTestAssertNoHeader(t, header, corsHeaderAllowOrigin)
			}
			if got := atomic.LoadInt32(calls); got != 0 {
				t.Errorf("wrapped handler called %d times for OPTIONS, want 0", got)
			}
		})
	}
}

// TestCORSAllowlistReflectsAllowedOriginOnly covers the explicit allowlist:
// exact matches are reflected, misses get no allow-origin header at all, and
// neither case errors (the request still reaches the handler).
func TestCORSAllowlistReflectsAllowedOriginOnly(t *testing.T) {
	origins := parseOrigins("https://allowed.example, https://second.example")
	cases := []struct {
		name       string
		origin     string
		wantOrigin string
	}{
		{name: "first entry", origin: "https://allowed.example", wantOrigin: "https://allowed.example"},
		{name: "second entry", origin: "https://second.example", wantOrigin: "https://second.example"},
		{name: "trailing slash is not trimmed", origin: "https://allowed.example/", wantOrigin: ""},
		{name: "case sensitive", origin: "https://ALLOWED.example", wantOrigin: ""},
		{name: "not on the list", origin: "https://evil.example", wantOrigin: ""},
		{name: "no origin header", origin: "", wantOrigin: ""},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var calls int32
			next := stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
				atomic.AddInt32(&calls, 1)
				w.WriteHeader(stdhttp.StatusOK)
			})
			recorder := httptest.NewRecorder()
			req := httptest.NewRequest(stdhttp.MethodGet, "/api/health", nil)
			if testCase.origin != "" {
				req.Header.Set(corsHeaderOrigin, testCase.origin)
			}

			CORSWithOrigins(origins, next).ServeHTTP(recorder, req)

			if recorder.Code != stdhttp.StatusOK {
				t.Fatalf("status = %d, want %d", recorder.Code, stdhttp.StatusOK)
			}
			header := recorder.Result().Header
			corsTestAssertHeader(t, header, corsHeaderVary, "Origin")
			corsTestAssertHeader(t, header, corsHeaderAllowCredentials, "true")
			if testCase.wantOrigin == "" {
				corsTestAssertNoHeader(t, header, corsHeaderAllowOrigin)
			} else {
				corsTestAssertHeader(t, header, corsHeaderAllowOrigin, testCase.wantOrigin)
			}
			if got := atomic.LoadInt32(&calls); got != 1 {
				t.Errorf("wrapped handler called %d times, want 1", got)
			}
		})
	}
}

// TestCORSAllowlistPreflightDisallowedOrigin still answers 204 — the browser
// then rejects the response because allow-origin is missing. Node measured
// exactly this (case A7 in the evidence file).
func TestCORSAllowlistPreflightDisallowedOrigin(t *testing.T) {
	origins := parseOrigins("https://allowed.example")
	recorder, _, handler := corsTestRecorder(origins)
	handler.ServeHTTP(recorder, corsTestPreflight("https://evil.example"))

	if recorder.Code != stdhttp.StatusNoContent {
		t.Fatalf("status = %d, want %d", recorder.Code, stdhttp.StatusNoContent)
	}
	header := recorder.Result().Header
	corsTestAssertNoHeader(t, header, corsHeaderAllowOrigin)
	corsTestAssertHeader(t, header, corsHeaderAllowCredentials, "true")
	corsTestAssertHeader(t, header, corsHeaderAllowMethods, corsAllowMethods)
	corsTestAssertHeader(t, header, corsHeaderAllowHeaders, "content-type")
	corsTestAssertHeader(t, header, corsHeaderVary, "Origin, Access-Control-Request-Headers")
}

// TestCORSCredentialsAlwaysPresent documents the surprising part of
// @fastify/cors: access-control-allow-credentials: true is written even when the
// origin is not allowed and even when the request has no Origin at all.
func TestCORSCredentialsAlwaysPresent(t *testing.T) {
	recorder, _, handler := corsTestRecorder(parseOrigins("https://allowed.example"))
	handler.ServeHTTP(recorder, httptest.NewRequest(stdhttp.MethodGet, "/", nil))

	header := recorder.Result().Header
	corsTestAssertHeader(t, header, corsHeaderAllowCredentials, "true")
	corsTestAssertHeader(t, header, corsHeaderVary, "Origin")
	corsTestAssertNoHeader(t, header, corsHeaderAllowOrigin)
}

// TestCORSWildcardOriginEntry covers CORS_ORIGINS='*': @fastify/cors rewrites
// that into a static origin option, so every reply carries allow-origin: * and
// no Vary: Origin is used. (Inference, not measured: this mode is the plugin's
// documented normalization; the allowlist and reflect modes are measured.)
func TestCORSWildcardOriginEntry(t *testing.T) {
	origin := parseOrigins(" * ")
	if len(origin) != 1 || origin[0] != "*" {
		t.Fatalf("parseOrigins(\" * \") = %#v, want [\"*\"]", origin)
	}

	recorder, _, handler := corsTestRecorder(origin)
	handler.ServeHTTP(recorder, httptest.NewRequest(stdhttp.MethodGet, "/", nil))

	header := recorder.Result().Header
	corsTestAssertHeader(t, header, corsHeaderAllowOrigin, "*")
	corsTestAssertHeader(t, header, corsHeaderAllowCredentials, "true")
	corsTestAssertNoHeader(t, header, corsHeaderVary)
}

// TestCORSAppliesToErrorResponses pins that the middleware runs before the
// handler, so 404/500 envelopes carry the CORS headers too — Node sends them on
// every reply, including the 404 for /api/nope.
func TestCORSAppliesToErrorResponses(t *testing.T) {
	next := stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		WriteError(w, r, NewAPIError(CodeNotFound, ""))
	})
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(stdhttp.MethodGet, "/api/nope", nil)
	req.Header.Set(corsHeaderOrigin, "https://app.example")

	CORSWithOrigins(nil, next).ServeHTTP(recorder, req)

	if recorder.Code != stdhttp.StatusNotFound {
		t.Fatalf("status = %d, want %d", recorder.Code, stdhttp.StatusNotFound)
	}
	header := recorder.Result().Header
	corsTestAssertHeader(t, header, corsHeaderAllowOrigin, "https://app.example")
	corsTestAssertHeader(t, header, corsHeaderAllowCredentials, "true")
	corsTestAssertHeader(t, header, corsHeaderVary, "Origin")
}

// TestCORSNonPreflightOptionsIsRejected pins Node's measured behaviour for an
// OPTIONS request that is not a CORS preflight (no Access-Control-Request-Method):
// strictPreflight answers 400 "Invalid Preflight Request" and the request never
// reaches the wrapped handler. A legitimate OPTIONS route therefore needs its own
// handling in Node too — this is parity, not a Go-only shortcut.
func TestCORSNonPreflightOptionsIsRejected(t *testing.T) {
	var calls int32
	next := stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		atomic.AddInt32(&calls, 1)
	})
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(stdhttp.MethodOptions, "/api/health", nil)
	req.Header.Set(corsHeaderOrigin, "https://app.example")

	CORSWithOrigins(nil, next).ServeHTTP(recorder, req)

	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("wrapped handler called %d times, want 0 (OPTIONS is terminated by the middleware)", got)
	}
	if recorder.Code != stdhttp.StatusBadRequest {
		t.Fatalf("status = %d, want %d", recorder.Code, stdhttp.StatusBadRequest)
	}
	if got := recorder.Body.String(); got != invalidPreflightBody {
		t.Errorf("body = %q, want %q", got, invalidPreflightBody)
	}
	corsTestAssertHeader(t, recorder.Result().Header, corsHeaderAllowOrigin, "https://app.example")
}

// TestCORSMethodPassThrough ensures non-OPTIONS verbs are untouched.
func TestCORSMethodPassThrough(t *testing.T) {
	for _, method := range []string{stdhttp.MethodGet, stdhttp.MethodHead, stdhttp.MethodPost, stdhttp.MethodPut, stdhttp.MethodPatch, stdhttp.MethodDelete} {
		recorder, calls, handler := corsTestRecorder(nil)
		handler.ServeHTTP(recorder, httptest.NewRequest(method, "/api/health", nil))
		if got := atomic.LoadInt32(calls); got != 1 {
			t.Errorf("%s: wrapped handler called %d times, want 1", method, got)
		}
	}
}

// TestCORSParseOrigins pins main.ts:72-75 semantics: split on commas, trim
// spaces, drop empty entries, keep order and duplicates.
func TestCORSParseOrigins(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want []string
	}{
		{name: "empty", raw: "", want: nil},
		{name: "blanks only", raw: " , ,  ", want: nil},
		{name: "single", raw: "https://app.example", want: []string{"https://app.example"}},
		{name: "trimmed list", raw: "https://a.example, https://b.example ,https://c.example", want: []string{"https://a.example", "https://b.example", "https://c.example"}},
		{name: "trailing comma", raw: "https://a.example,", want: []string{"https://a.example"}},
		{name: "duplicates kept", raw: "https://a.example,https://a.example", want: []string{"https://a.example", "https://a.example"}},
		{name: "wildcard", raw: "*", want: []string{"*"}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := parseOrigins(testCase.raw)
			if len(got) != len(testCase.want) {
				t.Fatalf("parseOrigins(%q) = %#v, want %#v", testCase.raw, got, testCase.want)
			}
			for index := range got {
				if got[index] != testCase.want[index] {
					t.Fatalf("parseOrigins(%q) = %#v, want %#v", testCase.raw, got, testCase.want)
				}
			}
		})
	}
}

// TestCORSReadsEnvironment covers the CORS(next) entry point used by cmd/np: it
// reads CORS_ORIGINS at construction, like main.ts reads process.env.
func TestCORSReadsEnvironment(t *testing.T) {
	t.Setenv("CORS_ORIGINS", "https://from-env.example")
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(stdhttp.MethodGet, "/", nil)
	req.Header.Set(corsHeaderOrigin, "https://from-env.example")
	CORS(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {})).ServeHTTP(recorder, req)

	corsTestAssertHeader(t, recorder.Result().Header, corsHeaderAllowOrigin, "https://from-env.example")
}

// TestCORSVaryDoesNotDuplicate makes sure a handler that already wrote Vary:
// Origin does not end up with "Origin, Origin" — Go's ServeContent and the
// static handler may set Vary, and @fastify/cors' vary helper is idempotent.
func TestCORSVaryDoesNotDuplicate(t *testing.T) {
	next := stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		w.Header().Set(corsHeaderVary, "Origin")
	})
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(stdhttp.MethodGet, "/", nil)
	req.Header.Set(corsHeaderOrigin, "https://app.example")

	CORSWithOrigins(nil, next).ServeHTTP(recorder, req)

	if got := recorder.Result().Header.Get(corsHeaderVary); got != "Origin" {
		t.Errorf("Vary = %q, want %q", got, "Origin")
	}
}

// TestCORSVaryPreservesOtherFields pins the append behaviour: existing Vary
// entries are kept and the new field is added once, comma+space separated.
func TestCORSVaryPreservesOtherFields(t *testing.T) {
	header := stdhttp.Header{}
	header.Set(corsHeaderVary, "Accept-Encoding")
	addVary(header, corsHeaderOrigin)
	addVary(header, corsHeaderOrigin)

	if got, want := header.Get(corsHeaderVary), "Accept-Encoding, Origin"; got != want {
		t.Errorf("Vary = %q, want %q", got, want)
	}
}

// TestCORSVaryWildcardUnchanged mirrors @fastify/cors/vary.js: "*" absorbs
// everything.
func TestCORSVaryWildcardUnchanged(t *testing.T) {
	header := stdhttp.Header{}
	header.Set(corsHeaderVary, "*")
	addVary(header, corsHeaderOrigin)
	if got := header.Get(corsHeaderVary); got != "*" {
		t.Errorf("Vary = %q, want %q", got, "*")
	}
}

// TestCORSAllowlistMatchStillCallsHandler covers the positive allowlist path
// end to end: a matching Origin is reflected AND the wrapped handler runs
// exactly once (the middleware never short-circuits ordinary methods).
func TestCORSAllowlistMatchStillCallsHandler(t *testing.T) {
	var calls int32
	next := stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		atomic.AddInt32(&calls, 1)
	})
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(stdhttp.MethodGet, "/", nil)
	req.Header.Set(corsHeaderOrigin, "https://app.example")

	CORSWithOrigins(parseOrigins("https://app.example"), next).ServeHTTP(recorder, req)

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("handler calls = %d, want 1", got)
	}
	if strings.TrimSpace(recorder.Result().Header.Get(corsHeaderAllowOrigin)) != "https://app.example" {
		t.Errorf("ACAO = %q", recorder.Result().Header.Get(corsHeaderAllowOrigin))
	}
}
