package http

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	stdhttp "net/http"
)

// The expected values below are transcribed by hand from
// apps/api/src/common/rate-limit.ts (and the preHandler in
// apps/api/src/main.ts:95-108). They are intentionally literals, not references
// to the Go constants: a commit that edits both sides must still disagree with
// the Node source, so the only way to make these pass is to keep the Go table
// faithful.

// rlClock is an injectable clock so window expiry is tested in microseconds
// instead of sleeping for 20 minutes.
type rlClock struct {
	mu sync.Mutex
	at time.Time
}

func newRLClock() *rlClock {
	return &rlClock{at: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
}

func (c *rlClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *rlClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// rlAllowedHandler answers 200 with the body "ok" and counts invocations.
type rlAllowedHandler struct {
	calls atomic.Int64
}

func (h *rlAllowedHandler) ServeHTTP(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
	h.calls.Add(1)
	w.WriteHeader(stdhttp.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

// rlRequest builds a request the way a real client would arrive.
func rlRequest(t *testing.T, method, target, remoteAddr string, headers map[string][]string) *stdhttp.Request {
	t.Helper()
	r := httptest.NewRequest(method, target, nil)
	if remoteAddr != "" {
		r.RemoteAddr = remoteAddr
	} else {
		r.RemoteAddr = ""
	}
	for name, values := range headers {
		for _, value := range values {
			r.Header.Add(name, value)
		}
	}
	return r
}

// rlServe performs one request through the limiter's middleware.
func rlServe(t *testing.T, l *Limiter, next stdhttp.Handler, method, target, remoteAddr string, headers map[string][]string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	l.Middleware(next).ServeHTTP(rec, rlRequest(t, method, target, remoteAddr, headers))
	return rec
}

// TestRateLimitBucketsMatchNode asserts the path→class→(max, window) table is
// identical to apps/api/src/common/rate-limit.ts:14-55.
func TestRateLimitBucketsMatchNode(t *testing.T) {
	cfg := RateLimitDefaults()

	t.Log("Node (apps/api/src/common/rate-limit.ts) vs Go (rate_limit.go)")
	t.Logf("%-38s %-12s %-6s %-8s %s", "PATH", "CLASS", "MAX", "WINDOW", "LIMITED")
	cases := []struct {
		path    string
		class   RateLimitClass
		max     int
		window  time.Duration
		limited bool
	}{
		// Default bucket: 300 / 60s (rate-limit.ts:25-26).
		{"/api/messages", RateLimitClassDefault, 300, 60 * time.Second, true},
		{"/api", RateLimitClassDefault, 300, 60 * time.Second, true},
		{"/api/", RateLimitClassDefault, 300, 60 * time.Second, true},
		{"/api/me", RateLimitClassDefault, 300, 60 * time.Second, true},
		// Critical bucket: /api/auth/ prefix only (rate-limit.ts:53).
		{"/api/auth/login", RateLimitClassCritical, 20, 20 * time.Minute, true},
		{"/api/auth/register", RateLimitClassCritical, 20, 20 * time.Minute, true},
		{"/api/auth/password-reset", RateLimitClassCritical, 20, 20 * time.Minute, true},
		{"/api/auth/request-password-reset", RateLimitClassCritical, 20, 20 * time.Minute, true},
		{"/api/auth/send-verification-code", RateLimitClassCritical, 20, 20 * time.Minute, true},
		// '/api/auth' has no trailing slash → NOT critical (startsWith('/api/auth/')).
		{"/api/auth", RateLimitClassDefault, 300, 60 * time.Second, true},
		{"/api/authz/login", RateLimitClassDefault, 300, 60 * time.Second, true},
		// Push bucket: /push and /webhook prefixes, 60 / 3min (rate-limit.ts:14-15).
		{"/push", RateLimitClassPush, 60, 3 * time.Minute, true},
		{"/push/channel", RateLimitClassPush, 60, 3 * time.Minute, true},
		{"/webhook", RateLimitClassPush, 60, 3 * time.Minute, true},
		{"/webhook/token-abc", RateLimitClassPush, 60, 3 * time.Minute, true},
		// Not rate limited at all (rate-limit.ts:42-46). /ws is deliberately absent:
		// it is not a limiter prefix in Node (main.ts:21 is the SPA 404 list).
		{"/", RateLimitClassDefault, 0, 0, false},
		{"/index.html", RateLimitClassDefault, 0, 0, false},
		{"/assets/index-abc123.js", RateLimitClassDefault, 0, 0, false},
		{"/favicon.ico", RateLimitClassDefault, 0, 0, false},
		{"/ws", RateLimitClassDefault, 0, 0, false},
		{"/ws/client", RateLimitClassDefault, 0, 0, false},
		{"/ws/", RateLimitClassDefault, 0, 0, false},
		{"/pushy", RateLimitClassDefault, 0, 0, false},
		{"/webhooks/token", RateLimitClassDefault, 0, 0, false},
		{"/apiary", RateLimitClassDefault, 0, 0, false},
		{"/apiary/x", RateLimitClassDefault, 0, 0, false},
		{"", RateLimitClassDefault, 0, 0, false},
	}

	for _, tc := range cases {
		max, window := cfg.BucketForPath(tc.path)
		limited := ShouldRateLimit(tc.path)
		class := ""
		if tc.limited {
			class = string(RateLimitClassOf(tc.path))
			if got := RateLimitClassOf(tc.path); got != tc.class {
				t.Errorf("RateLimitClassOf(%q) = %q, want %q", tc.path, got, tc.class)
			}
		}
		if limited != tc.limited || max != tc.max || window != tc.window {
			t.Errorf("BucketForPath(%q) = (%d, %s) limited=%v, want (%d, %s) limited=%v",
				tc.path, max, window, limited, tc.max, tc.window, tc.limited)
		}
		t.Logf("%-38s %-12s %-6d %-8s %v", tc.path, class, max, window, limited)
	}

	// emailToOthers is not path-derived (rate-limit.ts:34,57-67 +
	// push.service.ts:103): 10 / 3min, keyed by sender user.
	rule := cfg.RuleForClass(RateLimitClassEmailToOthers)
	if rule.Max != 10 || rule.Window != 3*time.Minute {
		t.Errorf("emailToOthers bucket = (%d, %s), want (10, 3m)", rule.Max, rule.Window)
	}
	// Node's ternary chain falls through to the default bucket for unknown classes.
	if got := cfg.RuleForClass(RateLimitClass("bogus")); got.Max != 300 || got.Window != time.Minute {
		t.Errorf("unknown class bucket = (%d, %s), want the default (300, 1m)", got.Max, got.Window)
	}
}

// TestRateLimitNodeConstants pins the exported constants to the Node literals so
// the evidence table can quote the Go side without re-deriving it.
func TestRateLimitNodeConstants(t *testing.T) {
	cases := []struct {
		name  string
		got   time.Duration
		want  time.Duration
		gotN  int
		wantN int
	}{
		{"push", PushWindow, 180 * time.Second, PushLimit, 60},
		{"critical", CriticalWindow, 20 * 60 * time.Second, CriticalLimit, 20},
		{"default", DefaultWindow, 60 * time.Second, DefaultLimit, 300},
		{"emailToOthers", EmailOthersWindow, 3 * 60 * time.Second, EmailOthersLimit, 10},
	}
	for _, tc := range cases {
		if tc.got != tc.want || tc.gotN != tc.wantN {
			t.Errorf("%s = %d/%s, want %d/%s", tc.name, tc.gotN, tc.got, tc.wantN, tc.want)
		}
	}

	// main.ts:105 sends exactly this text. errors.go has the same sentence as the
	// code's default message; both sides must agree or the frontend shows a
	// different sentence than Node.
	if rateLimitedMessage != DefaultMessage(CodeRateLimited) {
		t.Errorf("rateLimitedMessage = %q, DefaultMessage = %q", rateLimitedMessage, DefaultMessage(CodeRateLimited))
	}
	if got := StatusFor(CodeRateLimited); got != stdhttp.StatusTooManyRequests {
		t.Errorf("StatusFor(RATE_LIMITED) = %d, want 429", got)
	}
}

// TestRateLimitDefaultBucket exercises the 300/60s window and its reset.
func TestRateLimitDefaultBucket(t *testing.T) {
	clock := newRLClock()
	l := NewLimiterWithClock(RateLimitDefaults(), clock.Now)
	handler := &rlAllowedHandler{}
	const remote = "192.0.2.10:4000"

	for i := 1; i <= 300; i++ {
		rec := rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages", remote, nil)
		if rec.Code != stdhttp.StatusOK {
			t.Fatalf("request %d: status %d, want 200 (limit is 300)", i, rec.Code)
		}
	}
	rec := rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages", remote, nil)
	if rec.Code != stdhttp.StatusTooManyRequests {
		t.Fatalf("request 301: status %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "60" {
		t.Errorf("Retry-After = %q, want 60", got)
	}

	// 50s into the window the bucket is still live; ceil(10s) = 10.
	clock.Advance(50 * time.Second)
	rec = rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages", remote, nil)
	if rec.Code != stdhttp.StatusTooManyRequests {
		t.Fatalf("at +50s: status %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "10" {
		t.Fatalf("at +50s: Retry-After %q, want 10", got)
	}

	// Exactly at resetAt the window is over (Node: resetAt <= now starts anew).
	clock.Advance(10 * time.Second)
	for i := 1; i <= 300; i++ {
		if rec = rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages", remote, nil); rec.Code != stdhttp.StatusOK {
			t.Fatalf("new window request %d: status %d, want 200", i, rec.Code)
		}
	}
	if rec = rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages", remote, nil); rec.Code != stdhttp.StatusTooManyRequests {
		t.Fatalf("new window request 301: status %d, want 429", rec.Code)
	}
	if got := handler.calls.Load(); got != 600 {
		t.Errorf("handler calls = %d, want 600 (limited requests must not reach the handler)", got)
	}
}

// TestRateLimitPushBucket covers 60/3min for /push and /webhook.
func TestRateLimitPushBucket(t *testing.T) {
	for _, path := range []string{"/push", "/push/channel-a", "/webhook", "/webhook/token"} {
		clock := newRLClock()
		l := NewLimiterWithClock(RateLimitDefaults(), clock.Now)
		handler := &rlAllowedHandler{}
		for i := 1; i <= 60; i++ {
			if rec := rlServe(t, l, handler, stdhttp.MethodPost, path, "192.0.2.20:1", nil); rec.Code != stdhttp.StatusOK {
				t.Fatalf("%s request %d: status %d, want 200", path, i, rec.Code)
			}
		}
		rec := rlServe(t, l, handler, stdhttp.MethodPost, path, "192.0.2.20:1", nil)
		if rec.Code != stdhttp.StatusTooManyRequests {
			t.Fatalf("%s request 61: status %d, want 429", path, rec.Code)
		}
		if got := rec.Header().Get("Retry-After"); got != "180" {
			t.Errorf("%s request 61: Retry-After %q, want 180", path, got)
		}
	}
}

// TestRateLimitCriticalBucket covers 20/20min for /api/auth/*. This mirrors
// apps/api/test/proxy.int.spec.ts (LIMIT = 20, the 21st attempt is 429).
func TestRateLimitCriticalBucket(t *testing.T) {
	clock := newRLClock()
	l := NewLimiterWithClock(RateLimitDefaults(), clock.Now)
	handler := &rlAllowedHandler{}
	// The query string does not affect classification: Fastify's req.url keeps it,
	// and startsWith('/api/auth/') still matches.
	path := "/api/auth/login?next=/"

	for i := 1; i <= 20; i++ {
		if rec := rlServe(t, l, handler, stdhttp.MethodPost, path, "192.0.2.30:1", nil); rec.Code != stdhttp.StatusOK {
			t.Fatalf("request %d: status %d, want 200", i, rec.Code)
		}
	}
	rec := rlServe(t, l, handler, stdhttp.MethodPost, path, "192.0.2.30:1", nil)
	if rec.Code != stdhttp.StatusTooManyRequests {
		t.Fatalf("request 21: status %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "1200" {
		t.Errorf("Retry-After = %q, want 1200 (20 minutes)", got)
	}
}

// TestRateLimitEmailToOthersBucket covers the D-08 per-sender bucket: 10/3min,
// keyed by user id, independent of the IP-keyed push bucket.
func TestRateLimitEmailToOthersBucket(t *testing.T) {
	clock := newRLClock()
	l := NewLimiterWithClock(RateLimitDefaults(), clock.Now)

	// The push service consumes emailToOthers directly
	// (push.service.ts:103), not via the path classification.
	for i := 1; i <= 10; i++ {
		if retry, limited := l.Consume(RateLimitClassEmailToOthers, "user:1"); limited || retry != 0 {
			t.Fatalf("send %d: limited=%v retry=%d, want allowed", i, limited, retry)
		}
	}
	retry, limited := l.Consume(RateLimitClassEmailToOthers, "user:1")
	if !limited || retry != 180 {
		t.Fatalf("send 11: limited=%v retry=%d, want limited with retry 180", limited, retry)
	}

	// Another sender has its own bucket.
	if _, limited = l.Consume(RateLimitClassEmailToOthers, "user:2"); limited {
		t.Fatal("user:2 was limited by user:1's bucket; the bucket must be keyed by sender")
	}

	// Same key string under a different class is a different bucket (Node:
	// `${cls}:${key}`), so the 10/3min sender bucket cannot exhaust the 60/3min
	// push bucket or the 300/60s default bucket.
	if _, limited = l.Consume(RateLimitClassPush, "user:1"); limited {
		t.Fatal("push bucket for the same key was limited by the emailToOthers bucket")
	}
	if n := l.BucketCount(); n != 3 {
		t.Errorf("bucket count = %d, want 3 (emailToOthers:user:1, emailToOthers:user:2, push:user:1)", n)
	}

	// Paths never select emailToOthers, no matter what they look like.
	for _, path := range []string{"/push", "/api/push", "/api/messages"} {
		if got := RateLimitClassOf(path); got == RateLimitClassEmailToOthers {
			t.Fatalf("RateLimitClassOf(%q) = emailToOthers; that bucket is service-driven only", path)
		}
	}

	// End-to-end shape of the Node flow: the same /push request passes the IP
	// bucket (60/3min) and then the sender bucket (10/3min). After 10 sends the
	// sender bucket blocks while the IP bucket still has room.
	ipBudget := 0
	for i := 0; i < 10; i++ {
		if _, limited = l.Consume(RateLimitClassPush, "203.0.113.5"); limited {
			t.Fatalf("push IP request %d: limited, want allowed (push bucket is 60)", i+1)
		}
		ipBudget++
	}
	if _, limited = l.Consume(RateLimitClassPush, "203.0.113.5"); limited {
		t.Fatal("push IP bucket exhausted at 11 requests, want 60")
	}
}

// TestRateLimitTrustProxyDisabledIgnoresForwardedFor mirrors
// apps/api/test/proxy.int.spec.ts "default (TRUST_PROXY unset): forged XFF still
// shares one bucket": 20 different spoofed headers, one shared bucket, the 21st
// request is 429.
func TestRateLimitTrustProxyDisabledIgnoresForwardedFor(t *testing.T) {
	clock := newRLClock()
	cfg := RateLimitDefaults()
	cfg.TrustProxy = false
	l := NewLimiterWithClock(cfg, clock.Now)
	handler := &rlAllowedHandler{}
	const remote = "192.0.2.40:5555"

	for i := 1; i <= 20; i++ {
		xff := map[string][]string{"X-Forwarded-For": {"10.99.0." + strconv.Itoa(i)}}
		rec := rlServe(t, l, handler, stdhttp.MethodPost, "/api/auth/login", remote, xff)
		if rec.Code != stdhttp.StatusOK {
			t.Fatalf("request %d: status %d, want 200 (spoofed XFF must not rotate buckets)", i, rec.Code)
		}
	}
	rec := rlServe(t, l, handler, stdhttp.MethodPost, "/api/auth/login", remote,
		map[string][]string{"X-Forwarded-For": {"10.99.0.250"}})
	if rec.Code != stdhttp.StatusTooManyRequests {
		t.Fatalf("request 21: status %d, want 429 (TRUST_PROXY=false shares one bucket)", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("429 is missing the Retry-After header")
	}
	if got := ClientIP(rlRequest(t, "GET", "/", "192.0.2.40:1",
		map[string][]string{"X-Forwarded-For": {"1.2.3.4"}}), false); got != "192.0.2.40" {
		t.Errorf("ClientIP(trustProxy=false) = %q, want 192.0.2.40", got)
	}
}

// TestRateLimitTrustProxyHonoursForwardedFor mirrors the TRUST_PROXY=true half of
// proxy.int.spec.ts: distinct forwarded clients get distinct buckets, the same
// client trips its own bucket, and the leftmost hop is the key.
func TestRateLimitTrustProxyHonoursForwardedFor(t *testing.T) {
	clock := newRLClock()
	cfg := RateLimitDefaults()
	cfg.TrustProxy = true
	cfg.Default = RateLimitRule{Max: 2, Window: time.Minute}
	l := NewLimiterWithClock(cfg, clock.Now)
	handler := &rlAllowedHandler{}
	const remote = "192.0.2.50:1234"

	// Distinct forwarded clients → distinct buckets, no 429.
	for i := 1; i <= 5; i++ {
		rec := rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages", remote,
			map[string][]string{"X-Forwarded-For": {"10.77.0." + strconv.Itoa(i)}})
		if rec.Code != stdhttp.StatusOK {
			t.Fatalf("client %d: status %d, want 200", i, rec.Code)
		}
	}

	// Same forwarded client → shared bucket, 3rd request is 429.
	for i := 1; i <= 2; i++ {
		if rec := rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages", remote,
			map[string][]string{"X-Forwarded-For": {"10.77.9.9"}}); rec.Code != stdhttp.StatusOK {
			t.Fatalf("same client request %d: status %d, want 200", i, rec.Code)
		}
	}
	rec := rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages", remote,
		map[string][]string{"X-Forwarded-For": {"10.77.9.9"}})
	if rec.Code != stdhttp.StatusTooManyRequests {
		t.Fatalf("same client request 3: status %d, want 429", rec.Code)
	}

	// The leftmost hop is the client: the proxy hop is ignored, so two different
	// proxies carrying the same client share a bucket.
	chain := "10.77.8.8, 198.51.100.1"
	chainOtherProxy := "10.77.8.8, 198.51.100.2"
	for i := 0; i < 2; i++ {
		if rec := rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages", remote,
			map[string][]string{"X-Forwarded-For": {chain}}); rec.Code != stdhttp.StatusOK {
			t.Fatalf("chained request %d: status %d, want 200", i+1, rec.Code)
		}
	}
	rec = rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages", remote,
		map[string][]string{"X-Forwarded-For": {chainOtherProxy}})
	if rec.Code != stdhttp.StatusTooManyRequests {
		t.Fatalf("different proxy hop: status %d, want 429 (bucket keyed by leftmost hop)", rec.Code)
	}

	// Duplicate header lines are joined by Node with ", "; the first line's first
	// entry is the client.
	multi := map[string][]string{"X-Forwarded-For": {"10.77.7.7", "198.51.100.9"}}
	for i := 0; i < 2; i++ {
		if rec := rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages", remote, multi); rec.Code != stdhttp.StatusOK {
			t.Fatalf("multi-line request %d: status %d, want 200", i+1, rec.Code)
		}
	}
	if rec := rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages", remote, multi); rec.Code != stdhttp.StatusTooManyRequests {
		t.Fatalf("multi-line request 3: status %d, want 429", rec.Code)
	}

	// No XFF → fall back to the socket address.
	for i := 0; i < 2; i++ {
		if rec := rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages", remote, nil); rec.Code != stdhttp.StatusOK {
			t.Fatalf("no-XFF request %d: status %d, want 200", i+1, rec.Code)
		}
	}
	if rec := rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages", remote, nil); rec.Code != stdhttp.StatusTooManyRequests {
		t.Fatalf("no-XFF request 3: status %d, want 429", rec.Code)
	}
}

// TestRateLimitClientIP locks the ClientIP table to Fastify's request.ip
// semantics (fastify/lib/request.js:92-96 and :102-118, @fastify/forwarded).
func TestRateLimitClientIP(t *testing.T) {
	cases := []struct {
		name       string
		nilRequest bool
		remoteAddr string
		headers    map[string][]string
		trustProxy bool
		want       string
	}{
		{"nil request", true, "", nil, false, "unknown"},
		{"no remote addr", false, "", nil, false, "unknown"},
		{"ipv4 remote", false, "192.0.2.5:4321", nil, false, "192.0.2.5"},
		{"ipv6 remote", false, "[2001:db8::1]:4321", nil, false, "2001:db8::1"},
		{"remote without port", false, "192.0.2.5", nil, false, "192.0.2.5"},
		{"xff ignored when untrusted", false, "192.0.2.5:1", map[string][]string{"X-Forwarded-For": {"1.2.3.4"}}, false, "192.0.2.5"},
		{"trusted xff trimmed", false, "192.0.2.5:1", map[string][]string{"X-Forwarded-For": {" 1.2.3.4 "}}, true, "1.2.3.4"},
		{"trusted chain", false, "192.0.2.5:1", map[string][]string{"X-Forwarded-For": {"1.2.3.4, 198.51.100.1, 198.51.100.2"}}, true, "1.2.3.4"},
		{"leading empty hop", false, "192.0.2.5:1", map[string][]string{"X-Forwarded-For": {", 1.2.3.4"}}, true, "1.2.3.4"},
		{"blank xff falls back", false, "192.0.2.5:1", map[string][]string{"X-Forwarded-For": {"   "}}, true, "192.0.2.5"},
		{"trusted without xff", false, "192.0.2.5:1", nil, true, "192.0.2.5"},
		{"unvalidated value", false, "192.0.2.5:1", map[string][]string{"X-Forwarded-For": {"not-an-ip"}}, true, "not-an-ip"},
		{"multi header lines", false, "192.0.2.5:1", map[string][]string{"X-Forwarded-For": {"1.2.3.4", "198.51.100.1"}}, true, "1.2.3.4"},
		{"ipv6 with port in xff", false, "192.0.2.5:1", map[string][]string{"X-Forwarded-For": {"[2001:db8::7]:443"}}, true, "[2001:db8::7]:443"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var r *stdhttp.Request
			if !tc.nilRequest {
				r = rlRequest(t, "GET", "/", tc.remoteAddr, tc.headers)
			}
			if got := ClientIP(r, tc.trustProxy); got != tc.want {
				t.Fatalf("ClientIP() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRateLimitEnvOverrides covers envLimit() semantics
// (apps/api/src/common/rate-limit.ts:20-28) without touching the environment.
func TestRateLimitEnvOverrides(t *testing.T) {
	lookup := func(values map[string]string) func(string) string {
		return func(name string) string { return values[name] }
	}
	cases := []struct {
		name  string
		env   map[string]string
		want  int
		email int
		trust bool
	}{
		{"unset", nil, 300, 10, false},
		{"explicit", map[string]string{"RATE_LIMIT_DEFAULT_MAX": "5", "RATE_LIMIT_EMAIL_OTHERS_MAX": "2"}, 5, 2, false},
		{"floor", map[string]string{"RATE_LIMIT_DEFAULT_MAX": "12.9"}, 12, 10, false},
		{"trim", map[string]string{"RATE_LIMIT_DEFAULT_MAX": " 7 "}, 7, 10, false},
		{"exponent", map[string]string{"RATE_LIMIT_DEFAULT_MAX": "1e3"}, 1000, 10, false},
		{"empty", map[string]string{"RATE_LIMIT_DEFAULT_MAX": ""}, 300, 10, false},
		{"zero", map[string]string{"RATE_LIMIT_DEFAULT_MAX": "0"}, 300, 10, false},
		{"negative", map[string]string{"RATE_LIMIT_DEFAULT_MAX": "-3"}, 300, 10, false},
		{"nan", map[string]string{"RATE_LIMIT_DEFAULT_MAX": "NaN"}, 300, 10, false},
		{"infinite", map[string]string{"RATE_LIMIT_DEFAULT_MAX": "Infinity"}, 300, 10, false},
		{"garbage", map[string]string{"RATE_LIMIT_DEFAULT_MAX": "abc"}, 300, 10, false},
		// Node's Number('0x10') is 16; Go's ParseFloat rejects it, so it falls
		// back. Documented deviation in docs/qa-evidence/go-migration/t2.4-run.txt.
		{"hex", map[string]string{"RATE_LIMIT_DEFAULT_MAX": "0x10"}, 300, 10, false},
		{"trust proxy true", map[string]string{"TRUST_PROXY": "true"}, 300, 10, true},
		{"trust proxy case sensitive", map[string]string{"TRUST_PROXY": "True"}, 300, 10, false},
		{"trust proxy 1", map[string]string{"TRUST_PROXY": "1"}, 300, 10, false},
		{"trust proxy empty", map[string]string{"TRUST_PROXY": ""}, 300, 10, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := ConfigFromEnv(lookup(tc.env))
			if cfg.Default.Max != tc.want {
				t.Errorf("Default.Max = %d, want %d", cfg.Default.Max, tc.want)
			}
			if cfg.EmailOthers.Max != tc.email {
				t.Errorf("EmailOthers.Max = %d, want %d", cfg.EmailOthers.Max, tc.email)
			}
			if cfg.TrustProxy != tc.trust {
				t.Errorf("TrustProxy = %v, want %v", cfg.TrustProxy, tc.trust)
			}
			// Windows are never overridable in Node.
			if cfg.Default.Window != time.Minute || cfg.EmailOthers.Window != 3*time.Minute {
				t.Errorf("windows were modified: default=%s emailToOthers=%s", cfg.Default.Window, cfg.EmailOthers.Window)
			}
		})
	}

	// The real wiring: ConfigFromEnv(os.Getenv) must pick up process env.
	t.Setenv("RATE_LIMIT_DEFAULT_MAX", "4")
	t.Setenv("RATE_LIMIT_EMAIL_OTHERS_MAX", "")
	t.Setenv("TRUST_PROXY", "true")
	cfg := ConfigFromEnv(os.Getenv)
	if cfg.Default.Max != 4 || cfg.EmailOthers.Max != 10 || !cfg.TrustProxy {
		t.Fatalf("ConfigFromEnv(os.Getenv) = default %d / email %d / trust %v, want 4 / 10 / true",
			cfg.Default.Max, cfg.EmailOthers.Max, cfg.TrustProxy)
	}
}

// TestRateLimitStaticPathsNotCounted is a T2.4 acceptance requirement: the SPA
// document, static assets and /ws allocate no bucket.
func TestRateLimitStaticPathsNotCounted(t *testing.T) {
	clock := newRLClock()
	cfg := RateLimitDefaults()
	cfg.Default = RateLimitRule{Max: 1, Window: time.Minute}
	l := NewLimiterWithClock(cfg, clock.Now)
	handler := &rlAllowedHandler{}

	for _, path := range []string{"/", "/index.html", "/assets/index-abc.js", "/assets/x.js?v=1", "/favicon.ico", "/ws/client", "/pushy", "/webhooks/t", "/apiary", "/apiary/x"} {
		for i := 0; i < 5; i++ {
			rec := rlServe(t, l, handler, stdhttp.MethodGet, path, "192.0.2.60:1", nil)
			if rec.Code != stdhttp.StatusOK {
				t.Fatalf("%s request %d: status %d, want 200", path, i+1, rec.Code)
			}
			if rec.Header().Get("Retry-After") != "" {
				t.Fatalf("%s request %d: unexpected Retry-After", path, i+1)
			}
		}
	}
	if got := l.BucketCount(); got != 0 {
		t.Fatalf("bucket count = %d after static-only traffic, want 0", got)
	}
}

// TestRateLimitMiddleware429 asserts the exact 429 contract: status, envelope,
// Retry-After, Content-Type and the absence of X-RateLimit-* headers.
func TestRateLimitMiddleware429(t *testing.T) {
	clock := newRLClock()
	cfg := RateLimitDefaults()
	cfg.Default = RateLimitRule{Max: 2, Window: 30 * time.Second}
	l := NewLimiterWithClock(cfg, clock.Now)
	handler := &rlAllowedHandler{}
	const remote = "198.51.100.7:9"

	for i := 1; i <= 2; i++ {
		rec := rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages", remote, nil)
		if rec.Code != stdhttp.StatusOK {
			t.Fatalf("request %d: status %d, want 200", i, rec.Code)
		}
		if got := rec.Header().Get("Retry-After"); got != "" {
			t.Fatalf("request %d: unexpected Retry-After %q on an allowed response", i, got)
		}
	}

	rec := rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages", remote, nil)
	if rec.Code != stdhttp.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "30" {
		t.Errorf("Retry-After = %q, want 30", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want application/json; charset=utf-8", got)
	}
	// Evidence: dump the exact 429 header set. Node sends Retry-After (plus
	// Fastify's transport defaults); there are no X-RateLimit-* headers.
	names := make([]string, 0, len(rec.Header()))
	for name := range rec.Header() {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		t.Logf("429 header: %s: %s", name, rec.Header().Get(name))
	}
	// Node sets no X-RateLimit-* headers (main.ts:95-108). Fail if one appears.
	for name := range rec.Header() {
		if strings.HasPrefix(strings.ToLower(name), "x-ratelimit") {
			t.Errorf("unexpected rate-limit header %q; Node sends Retry-After only", name)
		}
	}
	const wantBody = `{"success":false,"message":"请求过于频繁，请稍后再试","code":"RATE_LIMITED"}`
	if got := strings.TrimSpace(rec.Body.String()); got != wantBody {
		t.Errorf("body = %s, want %s", got, wantBody)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if len(decoded) != 3 {
		t.Errorf("body has %d keys, want exactly success/message/code: %v", len(decoded), decoded)
	}
	if decoded["success"] != false || decoded["code"] != "RATE_LIMITED" || decoded["message"] != "请求过于频繁，请稍后再试" {
		t.Errorf("envelope = %v", decoded)
	}
	if got := handler.calls.Load(); got != 2 {
		t.Errorf("handler calls = %d, want 2 (the limited request must not be forwarded)", got)
	}
}

// TestRateLimitMiddlewareUsesRawURL pins the Node req.url semantics: '/api?x=1'
// is not the '/api' string, so it is not counted, while
// '/api/messages?page=1' is.
func TestRateLimitMiddlewareUsesRawURL(t *testing.T) {
	cfg := RateLimitDefaults()
	cfg.Default = RateLimitRule{Max: 1, Window: time.Minute}
	clock := newRLClock()
	l := NewLimiterWithClock(cfg, clock.Now)
	handler := &rlAllowedHandler{}

	// Node: req.url === '/api?x=1' → shouldRateLimit false.
	for i := 0; i < 3; i++ {
		if rec := rlServe(t, l, handler, stdhttp.MethodGet, "/api?x=1", "192.0.2.70:1", nil); rec.Code != stdhttp.StatusOK {
			t.Fatalf("'/api?x=1' request %d: status %d, want 200", i+1, rec.Code)
		}
	}
	if got := l.BucketCount(); got != 0 {
		t.Fatalf("bucket count = %d for '/api?x=1', want 0", got)
	}

	// '/api/messages?page=1' starts with '/api/' → counted; the query is irrelevant.
	if rec := rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages?page=1", "192.0.2.70:1", nil); rec.Code != stdhttp.StatusOK {
		t.Fatalf("query request 1: status %d, want 200", rec.Code)
	}
	if rec := rlServe(t, l, handler, stdhttp.MethodGet, "/api/messages?page=2", "192.0.2.70:1", nil); rec.Code != stdhttp.StatusTooManyRequests {
		t.Fatalf("query request 2: status %d, want 429 (query must not rotate the bucket)", rec.Code)
	}
}

// TestRateLimitIndependentBuckets asserts the class namespace: exhausting the
// default bucket never touches the push or critical bucket for the same IP.
func TestRateLimitIndependentBuckets(t *testing.T) {
	clock := newRLClock()
	cfg := RateLimitDefaults()
	cfg.Default = RateLimitRule{Max: 2, Window: time.Minute}
	cfg.Critical = RateLimitRule{Max: 3, Window: 20 * time.Minute}
	l := NewLimiterWithClock(cfg, clock.Now)
	handler := &rlAllowedHandler{}
	const remote = "192.0.2.80:1"

	for i := 0; i < 2; i++ {
		if rec := rlServe(t, l, handler, "GET", "/api/messages", remote, nil); rec.Code != stdhttp.StatusOK {
			t.Fatalf("default request %d: status %d, want 200", i+1, rec.Code)
		}
	}
	if rec := rlServe(t, l, handler, "GET", "/api/messages", remote, nil); rec.Code != stdhttp.StatusTooManyRequests {
		t.Fatalf("default request 3: status %d, want 429", rec.Code)
	}

	// Same IP, different class → own bucket.
	for i := 0; i < 3; i++ {
		if rec := rlServe(t, l, handler, "POST", "/api/auth/login", remote, nil); rec.Code != stdhttp.StatusOK {
			t.Fatalf("critical request %d: status %d, want 200", i+1, rec.Code)
		}
	}
	if rec := rlServe(t, l, handler, "POST", "/api/auth/login", remote, nil); rec.Code != stdhttp.StatusTooManyRequests {
		t.Fatalf("critical request 4: status %d, want 429", rec.Code)
	}
	for i := 0; i < 2; i++ {
		if rec := rlServe(t, l, handler, "POST", "/push/ch", remote, nil); rec.Code != stdhttp.StatusOK {
			t.Fatalf("push request %d: status %d, want 200", i+1, rec.Code)
		}
	}

	// Different IP on the same class → own bucket.
	if rec := rlServe(t, l, handler, "GET", "/api/messages", "192.0.2.81:1", nil); rec.Code != stdhttp.StatusOK {
		t.Fatalf("other IP: status %d, want 200", rec.Code)
	}
}

// TestRateLimitRetryAfterCeiling checks Math.max(1, Math.ceil(ms/1000)).
func TestRateLimitRetryAfterCeiling(t *testing.T) {
	clock := newRLClock()
	cfg := RateLimitDefaults()
	cfg.Default = RateLimitRule{Max: 1, Window: 60 * time.Second}
	l := NewLimiterWithClock(cfg, clock.Now)
	handler := &rlAllowedHandler{}
	const remote = "192.0.2.90:1"

	if rec := rlServe(t, l, handler, "GET", "/api/messages", remote, nil); rec.Code != stdhttp.StatusOK {
		t.Fatalf("first request: status %d, want 200", rec.Code)
	}
	// Advances are cumulative; remaining = 60s - elapsed.
	cases := []struct {
		advance time.Duration
		want    string
	}{
		{0, "60"},                      // 60000ms → 60
		{500 * time.Millisecond, "60"}, // 59500ms → ceil(59.5) = 60
		{30 * time.Second, "30"},       // 29500ms → 30
		{28 * time.Second, "2"},        // 1500ms → 2
		{1499 * time.Millisecond, "1"}, // 1ms → 1
	}
	for _, tc := range cases {
		clock.Advance(tc.advance)
		rec := rlServe(t, l, handler, "GET", "/api/messages", remote, nil)
		if rec.Code != stdhttp.StatusTooManyRequests {
			t.Fatalf("after +%s: status %d, want 429", tc.advance, rec.Code)
		}
		if got := rec.Header().Get("Retry-After"); got != tc.want {
			t.Errorf("after +%s: Retry-After = %q, want %q", tc.advance, got, tc.want)
		}
	}
}

// TestRateLimitWindowExpiryResetsCount proves the window restart resets the
// counter (Node rate-limit.ts:71-73) and that rejected counts do not survive it.
func TestRateLimitWindowExpiryResetsCount(t *testing.T) {
	clock := newRLClock()
	cfg := RateLimitDefaults()
	cfg.Default = RateLimitRule{Max: 3, Window: time.Minute}
	l := NewLimiterWithClock(cfg, clock.Now)
	handler := &rlAllowedHandler{}
	const remote = "192.0.2.100:1"

	for i := 0; i < 3; i++ {
		if rec := rlServe(t, l, handler, "GET", "/api/health", remote, nil); rec.Code != stdhttp.StatusOK {
			t.Fatalf("window 1 request %d: status %d", i+1, rec.Code)
		}
	}
	if rec := rlServe(t, l, handler, "GET", "/api/health", remote, nil); rec.Code != stdhttp.StatusTooManyRequests {
		t.Fatalf("window 1 request 4: status %d, want 429", rec.Code)
	}

	clock.Advance(time.Minute) // resetAt <= now → new window, count restarts at 1
	if rec := rlServe(t, l, handler, "GET", "/api/health", remote, nil); rec.Code != stdhttp.StatusOK {
		t.Fatalf("window 2 request 1: status %d, want 200", rec.Code)
	}
	for i := 0; i < 2; i++ {
		if rec := rlServe(t, l, handler, "GET", "/api/health", remote, nil); rec.Code != stdhttp.StatusOK {
			t.Fatalf("window 2 request %d: status %d, want 200", i+2, rec.Code)
		}
	}
	if rec := rlServe(t, l, handler, "GET", "/api/health", remote, nil); rec.Code != stdhttp.StatusTooManyRequests {
		t.Fatalf("window 2 request 4: status %d, want 429", rec.Code)
	}
}

// TestRateLimitConcurrency runs the limiter from many goroutines; with -race it
// proves the mutex protects the map. Exactly Max requests are allowed.
func TestRateLimitConcurrency(t *testing.T) {
	cfg := RateLimitDefaults()
	cfg.Default = RateLimitRule{Max: 200, Window: 2 * time.Second}
	l := NewLimiter(cfg)
	const workers = 500
	var allowed, limited atomic.Int64

	var wg sync.WaitGroup
	wg.Add(workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			<-start
			if _, isLimited := l.Consume(RateLimitClassDefault, "203.0.113.77"); isLimited {
				limited.Add(1)
			} else {
				allowed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if allowed.Load() != 200 || limited.Load() != 300 {
		t.Fatalf("allowed=%d limited=%d, want 200/300", allowed.Load(), limited.Load())
	}
	if got := l.BucketCount(); got != 1 {
		t.Errorf("bucket count = %d, want 1", got)
	}
}

// TestRateLimitSweepExpired documents and verifies the memory strategy: once the
// map reaches sweepThreshold, expired windows are dropped on the next call that
// is at least sweepInterval later. Only entries Node would have treated as
// expired anyway are removed, so decisions are unchanged.
func TestRateLimitSweepExpired(t *testing.T) {
	clock := newRLClock()
	cfg := RateLimitDefaults()
	l := NewLimiterWithClock(cfg, clock.Now)
	l.sweepThreshold = 4

	for i := 0; i < 4; i++ {
		l.Consume(RateLimitClassDefault, "10.0.1."+strconv.Itoa(i))
	}
	if got := l.BucketCount(); got != 4 {
		t.Fatalf("bucket count = %d, want 4", got)
	}
	// A fresh key while the map is at the threshold sweeps nothing: all windows live.
	l.Consume(RateLimitClassDefault, "10.0.2.1")
	if got := l.BucketCount(); got != 5 {
		t.Fatalf("bucket count = %d, want 5 (nothing expired)", got)
	}

	clock.Advance(61 * time.Second) // default window is 60s → all five expired
	l.Consume(RateLimitClassDefault, "10.0.3.1")
	if got := l.BucketCount(); got != 1 {
		t.Fatalf("bucket count = %d after sweep, want 1 (only the new window)", got)
	}
	// The surviving entry is a fresh window: Max-1 more requests still fit.
	for i := 2; i <= cfg.Default.Max; i++ {
		if retry, limited := l.Consume(RateLimitClassDefault, "10.0.3.1"); limited {
			t.Fatalf("request %d after sweep: limited (retry %d), want allowed", i, retry)
		}
	}
	if _, limited := l.Consume(RateLimitClassDefault, "10.0.3.1"); !limited {
		t.Fatalf("request %d after sweep: allowed, want 429 (limit %d)", cfg.Default.Max+1, cfg.Default.Max)
	}
}

// TestRateLimitReset covers the Node resetRateLimits test hook.
func TestRateLimitReset(t *testing.T) {
	clock := newRLClock()
	cfg := RateLimitDefaults()
	cfg.Default = RateLimitRule{Max: 1, Window: time.Minute}
	l := NewLimiterWithClock(cfg, clock.Now)

	l.Consume(RateLimitClassDefault, "1.2.3.4")
	if _, limited := l.Consume(RateLimitClassDefault, "1.2.3.4"); !limited {
		t.Fatal("second request should be limited")
	}
	l.Reset()
	if got := l.BucketCount(); got != 0 {
		t.Fatalf("bucket count after Reset = %d, want 0", got)
	}
	if _, limited := l.Consume(RateLimitClassDefault, "1.2.3.4"); limited {
		t.Fatal("request after Reset should be allowed")
	}
}

// TestRateLimitDistributionLine covers the package-level surface T2.9 and stage 3
// consume: RateLimitMiddleware, BucketForPath, ConsumeRateLimit and
// ResetRateLimits all use the single process-wide limiter (Node has one
// module-level map).
func TestRateLimitDistributionLine(t *testing.T) {
	ResetRateLimits()
	t.Cleanup(ResetRateLimits)

	if max, window := BucketForPath("/api/messages"); max <= 0 || window <= 0 {
		t.Fatalf("BucketForPath(/api/messages) = (%d, %s), want a positive rule", max, window)
	}
	if max, window := BucketForPath("/assets/app.js"); max != 0 || window != 0 {
		t.Fatalf("BucketForPath(/assets/app.js) = (%d, %s), want (0, 0)", max, window)
	}

	// The exported middleware wraps a handler and lets a request through.
	handler := &rlAllowedHandler{}
	rec := httptest.NewRecorder()
	RateLimitMiddleware(handler).ServeHTTP(rec, rlRequest(t, "GET", "/api/health", "192.0.2.110:1", nil))
	if rec.Code != stdhttp.StatusOK {
		t.Fatalf("RateLimitMiddleware status = %d, want 200", rec.Code)
	}
	deadline := stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, _ *stdhttp.Request) {
		w.WriteHeader(stdhttp.StatusAccepted)
	})
	rec = httptest.NewRecorder()
	RateLimitMiddleware(deadline).ServeHTTP(rec, rlRequest(t, "GET", "/api/health", "192.0.2.111:1", nil))
	if rec.Code != stdhttp.StatusAccepted {
		t.Fatalf("RateLimitMiddleware did not forward to next: status %d", rec.Code)
	}

	// ConsumeRateLimit drives the same process-wide buckets: the D-08 sender
	// bucket used by stage 3's push handler.
	if retry, limited := ConsumeRateLimit(RateLimitClassEmailToOthers, "user:t2.4-distribution"); limited || retry != 0 {
		t.Fatalf("first emailToOthers consume: limited=%v retry=%d", limited, retry)
	}
	if got := DefaultLimiter().BucketCount(); got == 0 {
		t.Fatal("ConsumeRateLimit did not record a bucket in the process-wide limiter")
	}
	ResetRateLimits()
	if got := DefaultLimiter().BucketCount(); got != 0 {
		t.Fatalf("ResetRateLimits left %d buckets, want 0", got)
	}

	// Node also has one bucket map per process, so the limiter wiring is
	// process-wide by construction: RateLimitMiddleware() and
	// ConsumeRateLimit() must observe the same counts.
	if _, limited := ConsumeRateLimit(RateLimitClassEmailToOthers, "user:shared"); limited {
		t.Fatal("first shared consume should be allowed")
	}
	rec = httptest.NewRecorder()
	RateLimitMiddleware(handler).ServeHTTP(rec, rlRequest(t, "POST", "/push/ch", "203.0.113.9:1", nil))
	if rec.Code != stdhttp.StatusOK {
		t.Fatalf("push request via package middleware: status %d, want 200", rec.Code)
	}
	if got := DefaultLimiter().BucketCount(); got < 2 {
		t.Fatalf("bucket count = %d, want at least 2 (sender bucket + IP bucket on one limiter)", got)
	}
}

// Advance a synthetic clock through overlapping windows. A write must reclaim
// expired keys without resetting the remaining quota of a live sender.
func TestRateLimitOverlappingWindows(t *testing.T) {
	clock := newRLClock()
	cfg := RateLimitDefaults()
	cfg.Default = RateLimitRule{Max: 1, Window: 3 * time.Minute}
	l := NewLimiterWithClock(cfg, clock.Now)
	l.sweepThreshold = 1
	for minute := 0; minute < 120; minute++ {
		for n := 0; n < 100; n++ {
			if _, limited := l.Consume(RateLimitClassDefault, strconv.Itoa(minute*100+n)); limited {
				t.Fatal("new window rejected")
			}
		}
		if n := l.BucketCount(); n != min(300, (minute+1)*100) {
			t.Fatalf("minute %d: %d buckets", minute, n)
		}
		if minute >= 2 {
			retry, limited := l.Consume(RateLimitClassDefault, strconv.Itoa((minute-2)*100))
			if !limited || retry != 60 {
				t.Fatalf("live window changed: limited=%t retry=%d", limited, retry)
			}
		}
		clock.Advance(time.Minute)
	}
	clock.Advance(3 * time.Minute)
	l.Consume(RateLimitClassDefault, "fresh")
	if l.BucketCount() != 1 {
		t.Fatal("expired windows retained")
	}
}
