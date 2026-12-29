package http

// Assembly tests for T2.9. They deliberately go through NewServer + a real
// httptest listener instead of calling the middleware functions directly: the
// hook wiring, the middleware order (CORS → rate limit → session) and the
// static/SPA catch-all are exactly what this task ships, so they are asserted
// over real HTTP the way Gate G2 curls the built binary.
//
// The only environment knob used is SESSION_SECRET (SignSession/ParseSession
// read it directly). The process-wide rate-limit store is reset around every
// test that consumes it so the later rate_limit_test.go's default-limit
// expectations are not poisoned.

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	stdhttp "net/http"
	"net/http/httptest"
)

const middlewareTestSessionSecret = "middleware-assembly-test-secret"

// newMiddlewareTestServer starts the fully assembled handler on a real
// listener and returns the live database so tests can create session users.
func newMiddlewareTestServer(t *testing.T, cfg Config) (*httptest.Server, *sql.DB) {
	t.Helper()
	t.Setenv("SESSION_SECRET", middlewareTestSessionSecret)
	handle := sessionTestDB(t)
	server := httptest.NewServer(NewServer(cfg, Deps{DB: handle}))
	t.Cleanup(server.Close)
	return server, handle
}

// mwDo performs one request against the assembled handler. headers and cookies
// are optional (nil/empty means none).
func mwDo(t *testing.T, server *httptest.Server, method, path string, headers map[string]string, cookies ...*stdhttp.Cookie) (*stdhttp.Response, []byte) {
	t.Helper()
	req, err := stdhttp.NewRequest(method, server.URL+path, nil)
	if err != nil {
		t.Fatalf("build %s %s request: %v", method, path, err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read %s %s body: %v", method, path, err)
	}
	return resp, body
}

// mwAssertFailure asserts the Node failure-envelope byte contract: status, the
// charset-bearing Content-Type, no trailing newline, success=false and the
// expected code.
func mwAssertFailure(t *testing.T, resp *stdhttp.Response, body []byte, wantStatus int, wantCode string) errorEnvelope {
	t.Helper()
	if resp.StatusCode != wantStatus {
		t.Fatalf("status = %d, want %d (body %q)", resp.StatusCode, wantStatus, body)
	}
	if got := resp.Header.Get("Content-Type"); got != contentTypeEnvelope {
		t.Fatalf("content-type = %q, want %q", got, contentTypeEnvelope)
	}
	if len(body) == 0 {
		t.Fatal("empty response body")
	}
	if bytes.HasSuffix(body, []byte("\n")) {
		t.Fatalf("body ends with newline (Node does not): %q", body)
	}
	var envelope errorEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode error envelope %q: %v", body, err)
	}
	if envelope.Success {
		t.Fatalf("success = true, want false (%q)", body)
	}
	if envelope.Code != wantCode {
		t.Fatalf("code = %q, want %q (%q)", envelope.Code, wantCode, body)
	}
	return envelope
}

// TestMiddlewareSessionGate covers the session hook end to end: no actor on a
// guarded route → 401, a must-change-password actor → 403 (the D-02 gate runs
// before the 501 stub), public routes stay anonymous, and unknown /api paths
// stay 404 instead of being caught by the guard.
func TestMiddlewareSessionGate(t *testing.T) {
	server, handle := newMiddlewareTestServer(t, Config{})

	resp, body := mwDo(t, server, stdhttp.MethodGet, "/api/me", nil)
	envelope := mwAssertFailure(t, resp, body, stdhttp.StatusUnauthorized, string(CodeUnauthorized))
	if envelope.Message != "未登录或会话已过期" {
		t.Fatalf("401 message = %q, want the Node default", envelope.Message)
	}

	// Public endpoints never hit the guard.
	resp, _ = mwDo(t, server, stdhttp.MethodGet, "/api/health", nil)
	if resp.StatusCode != stdhttp.StatusOK {
		t.Fatalf("GET /api/health without a session = %d, want 200", resp.StatusCode)
	}

	// A valid session for a must-change-password user is resolved by the
	// session middleware and rejected by the D-02 gate — before the stub
	// handler, which is what makes this 403 rather than 501.
	user := sessionNewUser(t, handle, "mustchange", true)
	cookie := sessionCookieValue(t, user.ID, time.Now().Add(time.Hour).UnixMilli())
	resp, body = mwDo(t, server, stdhttp.MethodGet, "/api/me", nil, cookie)
	mwAssertFailure(t, resp, body, stdhttp.StatusForbidden, string(CodePasswordChangeRequired))

	// The guard only decorates generated contract routes: an unknown path is
	// still the static handler's 404 envelope, not a 401.
	resp, body = mwDo(t, server, stdhttp.MethodGet, "/api/nope", nil)
	mwAssertFailure(t, resp, body, stdhttp.StatusNotFound, string(CodeNotFound))
	if len(body) != 64 {
		t.Fatalf("GET /api/nope body = %d bytes, want the measured 64 (%q)", len(body), body)
	}
}

// TestMiddlewareStaticAndSPAFallback covers the static hook: "/" serves the
// built index.html, unknown /api paths keep the JSON 404 envelope, and a
// missing file under /assets/ falls back to index.html — the Node quirk.
func TestMiddlewareStaticAndSPAFallback(t *testing.T) {
	if DevStaticFS() == nil {
		missingBuildDependency(t, "apps/web/dist is not built; the static hook has nothing to serve")
	}
	server, _ := newMiddlewareTestServer(t, Config{})

	resp, body := mwDo(t, server, stdhttp.MethodGet, "/", nil)
	if resp.StatusCode != stdhttp.StatusOK {
		t.Fatalf("GET / = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("GET / content-type = %q, want text/html", ct)
	}
	if !bytes.Contains(body, []byte(`id="root"`)) {
		t.Fatalf("GET / body does not look like the SPA index.html: %q", body[:min(len(body), 120)])
	}

	resp, body = mwDo(t, server, stdhttp.MethodGet, "/assets/missing-9f3c.js", nil)
	if resp.StatusCode != stdhttp.StatusOK {
		t.Fatalf("GET /assets/missing-9f3c.js = %d, want the 200 index.html fallback", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("missing asset content-type = %q, want text/html (index.html)", ct)
	}
	if !bytes.Contains(body, []byte(`id="root"`)) {
		t.Fatal("missing asset did not fall back to index.html")
	}
}

// TestMiddlewareCORSPreflight covers the CORS hook: an allow-any preflight is
// answered 204 with the reflected origin, and it never reaches the limiter or
// the session layer (Node answers it in @fastify/cors's onRequest hook).
func TestMiddlewareCORSPreflight(t *testing.T) {
	ResetRateLimits()
	t.Cleanup(ResetRateLimits)
	server, _ := newMiddlewareTestServer(t, Config{})

	const origin = "https://app.example"
	resp, body := mwDo(t, server, stdhttp.MethodOptions, "/api/health", map[string]string{
		"Origin":                         origin,
		"Access-Control-Request-Method":  "GET",
		"Access-Control-Request-Headers": "content-type",
	})
	if resp.StatusCode != stdhttp.StatusNoContent {
		t.Fatalf("preflight status = %d, want 204 (body %q)", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != origin {
		t.Fatalf("access-control-allow-origin = %q, want %q", got, origin)
	}
	if got := resp.Header.Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Fatalf("access-control-allow-credentials = %q, want true", got)
	}
	if got := resp.Header.Get("Access-Control-Allow-Methods"); !strings.Contains(got, "GET") {
		t.Fatalf("access-control-allow-methods = %q, want the Node method list", got)
	}
	if len(body) != 0 {
		t.Fatalf("preflight body = %q, want empty", body)
	}
	if got := DefaultLimiter().BucketCount(); got != 0 {
		t.Fatalf("preflight created %d rate-limit buckets, want 0 (CORS runs first)", got)
	}
}

// TestMiddlewareRateLimit covers the rate-limit hook: the (max+1)th request is
// a 429 RATE_LIMITED with Retry-After, and because CORS is the outermost layer
// the 429 still carries the CORS headers.
func TestMiddlewareRateLimit(t *testing.T) {
	ResetRateLimits()
	t.Cleanup(ResetRateLimits)
	server, _ := newMiddlewareTestServer(t, Config{})

	rule := DefaultLimiter().Config().Default
	if rule.Max <= 0 {
		t.Fatalf("default rate-limit max = %d, want a positive limit", rule.Max)
	}
	const origin = "https://app.example"
	headers := map[string]string{"Origin": origin}
	for i := 0; i < rule.Max; i++ {
		resp, body := mwDo(t, server, stdhttp.MethodGet, "/api/version", headers)
		if resp.StatusCode != stdhttp.StatusOK {
			t.Fatalf("request %d/%d = %d, want 200 (body %q)", i+1, rule.Max, resp.StatusCode, body)
		}
	}

	resp, body := mwDo(t, server, stdhttp.MethodGet, "/api/version", headers)
	envelope := mwAssertFailure(t, resp, body, stdhttp.StatusTooManyRequests, string(CodeRateLimited))
	if envelope.Message != rateLimitedMessage {
		t.Fatalf("429 message = %q, want %q", envelope.Message, rateLimitedMessage)
	}
	if got := resp.Header.Get("Retry-After"); got == "" {
		t.Fatal("429 is missing Retry-After")
	}
	// CORS must have run before the limiter, or a browser cannot read the
	// 429's body/headers.
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != origin {
		t.Fatalf("429 access-control-allow-origin = %q, want %q (CORS must be outermost)", got, origin)
	}

	// A preflight after the bucket is full must still succeed: it is answered
	// before the limiter.
	resp, body = mwDo(t, server, stdhttp.MethodOptions, "/api/version", map[string]string{
		"Origin":                        origin,
		"Access-Control-Request-Method": "GET",
	})
	if resp.StatusCode != stdhttp.StatusNoContent {
		t.Fatalf("preflight after exhaustion = %d, want 204 (body %q)", resp.StatusCode, body)
	}
}

// TestMiddlewareTrustProxy covers Config.TrustProxy: false ignores a forged
// X-Forwarded-For (one shared bucket for every request from the loopback
// client), true derives the bucket from the leftmost XFF hop.
func TestMiddlewareTrustProxy(t *testing.T) {
	t.Run("false_single_bucket", func(t *testing.T) {
		ResetRateLimits()
		t.Cleanup(ResetRateLimits)
		server, _ := newMiddlewareTestServer(t, Config{TrustProxy: false})

		for _, forwarded := range []string{"198.51.100.7", "203.0.113.9", ""} {
			for i := 0; i < 3; i++ {
				headers := map[string]string{}
				if forwarded != "" {
					headers["X-Forwarded-For"] = forwarded
				}
				resp, body := mwDo(t, server, stdhttp.MethodGet, "/api/version", headers)
				if resp.StatusCode != stdhttp.StatusOK {
					t.Fatalf("XFF %q request %d = %d, want 200 (body %q)", forwarded, i+1, resp.StatusCode, body)
				}
			}
		}
		if got := DefaultLimiter().BucketCount(); got != 1 {
			t.Fatalf("TRUST_PROXY=false buckets = %d, want 1 (spoofed XFF must not rotate buckets)", got)
		}
	})

	t.Run("true_buckets_by_xff", func(t *testing.T) {
		ResetRateLimits()
		t.Cleanup(ResetRateLimits)
		server, _ := newMiddlewareTestServer(t, Config{TrustProxy: true})

		for _, forwarded := range []string{"198.51.100.7", "203.0.113.9", ""} {
			for i := 0; i < 2; i++ {
				headers := map[string]string{}
				if forwarded != "" {
					headers["X-Forwarded-For"] = forwarded
				}
				resp, body := mwDo(t, server, stdhttp.MethodGet, "/api/version", headers)
				if resp.StatusCode != stdhttp.StatusOK {
					t.Fatalf("XFF %q request %d = %d, want 200 (body %q)", forwarded, i+1, resp.StatusCode, body)
				}
			}
		}
		if got := DefaultLimiter().BucketCount(); got != 3 {
			t.Fatalf("TRUST_PROXY=true buckets = %d, want 3 (two XFF keys + the socket address)", got)
		}
	})
}

// TestMiddlewareWebSocketPathNotLimited pins the Node rule recorded in
// rate-limit.ts/main.ts: /ws is not in shouldRateLimit, so WebSocket traffic
// never consumes the default bucket. The non-upgrade branch of /ws/client is
// still the JSON 404 envelope.
func TestMiddlewareWebSocketPathNotLimited(t *testing.T) {
	ResetRateLimits()
	t.Cleanup(ResetRateLimits)
	server, _ := newMiddlewareTestServer(t, Config{})

	for i := 0; i < 400; i++ {
		resp, body := mwDo(t, server, stdhttp.MethodGet, "/ws/x", nil)
		if resp.StatusCode != stdhttp.StatusNotFound {
			t.Fatalf("/ws/x request %d = %d, want 404 (body %q)", i+1, resp.StatusCode, body)
		}
	}

	resp, body := mwDo(t, server, stdhttp.MethodGet, "/ws/client", nil)
	mwAssertFailure(t, resp, body, stdhttp.StatusNotFound, string(CodeNotFound))

	resp, body = mwDo(t, server, stdhttp.MethodGet, "/api/version", nil)
	if resp.StatusCode != stdhttp.StatusOK {
		t.Fatalf("GET /api/version after 400 /ws requests = %d, want 200 (body %q)", resp.StatusCode, body)
	}
	if got := DefaultLimiter().BucketCount(); got != 1 {
		t.Fatalf("buckets after /ws traffic = %d, want 1 (only /api/version counts)", got)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
