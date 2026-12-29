package http

import (
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	stdhttp "net/http"
)

// This file is a line-by-line port of apps/api/src/common/rate-limit.ts plus the
// Fastify preHandler that installs it (apps/api/src/main.ts:95-108).
//
// Node semantics reproduced here, in source order:
//
//   - rate-limit.ts:14-17  push/webhook 60 req / 3 min, auth critical 20 req / 20 min
//   - rate-limit.ts:20-28  envLimit(): RATE_LIMIT_DEFAULT_MAX (300), RATE_LIMIT_EMAIL_OTHERS_MAX (10)
//   - rate-limit.ts:42-46  shouldRateLimit(): ONLY /api, /push, /webhook prefixes
//   - rate-limit.ts:48-55  rateLimitClassOf(): push for /push|/webhook, critical for /api/auth/,
//     default otherwise (the emailToOthers class is never path-derived)
//   - rate-limit.ts:57-80  consumeRateLimit(): fixed window per "class:key", count is
//     incremented before the limit check, Retry-After = ceil((resetAt-now)/1000) with a
//     floor of 1 second
//   - rate-limit.ts:83-85  resetRateLimits(): test hook
//   - main.ts:21          API_PREFIXES lists /ws/ — that constant belongs to the SPA 404
//     fallback, NOT to the limiter; shouldRateLimit excludes /ws, and the WebSocket
//     server attaches to the raw http.Server upgrade event, so it never reaches Fastify's
//     preHandler. /ws is therefore NOT rate limited. Keep it that way: counting WS
//     handshakes per IP would burn the default bucket on every reconnect.
//   - main.ts:52-57       trustProxy = process.env.TRUST_PROXY === 'true' (exact match)
//   - main.ts:95-108      preHandler: key = req.ip || 'unknown'; only classified routes are
//     counted; over the limit it sets `retry-after` and answers 429 with
//     {success:false, message, code:'RATE_LIMITED'}. No X-RateLimit-* headers exist.
//   - push.service.ts:101-109  emailToOthers bucket: consumeRateLimit('emailToOthers',
//     `user:${id}`) — keyed by sender user, consumed by the push service, with a
//     different message ("向他人邮箱发信过于频繁，请 N 秒后再试") and no retry-after header.

// RateLimitClass mirrors the Node RateLimitClass union
// (apps/api/src/common/rate-limit.ts:34).
type RateLimitClass string

const (
	// RateLimitClassPush is the /push and /webhook trigger bucket.
	RateLimitClassPush RateLimitClass = "push"
	// RateLimitClassCritical is the auth-critical bucket (/api/auth/*).
	RateLimitClassCritical RateLimitClass = "critical"
	// RateLimitClassDefault is every other rate-limited route.
	RateLimitClassDefault RateLimitClass = "default"
	// RateLimitClassEmailToOthers is the D-08 bucket for pushes addressed to
	// somebody else's mailbox. It is keyed by sender user id, not IP, and is
	// consumed by the push service rather than selected from the path.
	RateLimitClassEmailToOthers RateLimitClass = "emailToOthers"
)

// Bucket thresholds and windows, transcribed from
// apps/api/src/common/rate-limit.ts:14-17,25-28. They are exported because the
// push module (stage 3) and parity evidence quote them; do not retune them
// without re-reading Node.
const (
	// PushLimit is PUSH_LIMIT: 60 requests / PushWindow per IP.
	PushLimit = 60
	// PushWindow is PUSH_WINDOW_MS: 3 minutes.
	PushWindow = 3 * time.Minute
	// CriticalLimit is CRITICAL_LIMIT: 20 requests / CriticalWindow per IP.
	CriticalLimit = 20
	// CriticalWindow is CRITICAL_WINDOW_MS: 20 minutes.
	CriticalWindow = 20 * time.Minute
	// DefaultLimit is DEFAULT_LIMIT: 300 requests / DefaultWindow per IP,
	// unless RATE_LIMIT_DEFAULT_MAX overrides it.
	DefaultLimit = 300
	// DefaultWindow is DEFAULT_WINDOW_MS: 1 minute.
	DefaultWindow = time.Minute
	// EmailOthersLimit is EMAIL_OTHERS_LIMIT: 10 requests / EmailOthersWindow
	// per sender user, unless RATE_LIMIT_EMAIL_OTHERS_MAX overrides it.
	EmailOthersLimit = 10
	// EmailOthersWindow is EMAIL_OTHERS_WINDOW_MS: 3 minutes.
	EmailOthersWindow = 3 * time.Minute
)

// Rate limit environment variable names (apps/api/src/common/rate-limit.ts:25,27).
const (
	EnvRateLimitDefaultMax     = "RATE_LIMIT_DEFAULT_MAX"
	EnvRateLimitEmailOthersMax = "RATE_LIMIT_EMAIL_OTHERS_MAX"
	// EnvTrustProxy is read by Node in main.ts:55 as TRUST_PROXY === 'true'.
	EnvTrustProxy = "TRUST_PROXY"
)

// rateLimitedMessage is the 429 text measured on Node
// (apps/api/src/main.ts:105). It is duplicated from (and asserted equal to)
// errors.go defaultMessages[CodeRateLimited] so a drift on either side fails the
// suite instead of shipping a different sentence to the frontend
// (apps/web/src/api/client.ts:21).
const rateLimitedMessage = "请求过于频繁，请稍后再试"

// retryAfterHeader is the header Node sets on 429 (main.ts:102). Header names
// are case-insensitive, so Go's canonical "Retry-After" is the same wire field.
const retryAfterHeader = "Retry-After"

// RateLimitRule is the (max, window) pair of one bucket.
type RateLimitRule struct {
	// Max is the number of requests allowed per window (Node: LIMIT).
	Max int
	// Window is the fixed window length (Node: *_WINDOW_MS).
	Window time.Duration
}

// RateLimitConfig is the effective bucket table and proxy-trust switch.
//
// It is a value type so tests can build one literal without touching the
// environment. The process-wide instance is read once (Node reads the env at
// module import time, rate-limit.ts:20-28) — see ProcessRateLimitConfig.
type RateLimitConfig struct {
	// Default is the catch-all bucket.
	Default RateLimitRule
	// Push is the /push and /webhook bucket.
	Push RateLimitRule
	// Critical is the /api/auth/* bucket.
	Critical RateLimitRule
	// EmailOthers is the D-08 per-sender bucket.
	EmailOthers RateLimitRule
	// TrustProxy is Node's trustProxy flag (main.ts:52-57). When true the
	// client IP comes from the leftmost X-Forwarded-For hop; when false the
	// header is ignored so a spoofed XFF cannot rotate buckets.
	TrustProxy bool
}

// RateLimitDefaults returns the bucket table with no environment overrides
// applied (the literal values in apps/api/src/common/rate-limit.ts:14-17).
func RateLimitDefaults() RateLimitConfig {
	return RateLimitConfig{
		Default:     RateLimitRule{Max: DefaultLimit, Window: DefaultWindow},
		Push:        RateLimitRule{Max: PushLimit, Window: PushWindow},
		Critical:    RateLimitRule{Max: CriticalLimit, Window: CriticalWindow},
		EmailOthers: RateLimitRule{Max: EmailOthersLimit, Window: EmailOthersWindow},
	}
}

// EnvLimit transcribes envLimit() from apps/api/src/common/rate-limit.ts:20-23:
// a finite value greater than zero wins (floored), anything else falls back.
//
// Number(”) is 0 and Number('abc') is NaN on Node, so both fall back; so do
// whitespace-only and infinite values. Deviation: Node's Number() also accepts
// hex literals ("0x10" -> 16), while strconv.ParseFloat rejects them, so such a
// value falls back to the default here. Operators are expected to write decimal
// integers; this is documented in the evidence file as a non-goal.
func EnvLimit(getenv func(string) string, name string, fallback int) int {
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed <= 0 {
		return fallback
	}
	if parsed >= float64(math.MaxInt) {
		return math.MaxInt
	}
	return int(math.Floor(parsed))
}

// ConfigFromEnv builds the effective table from the environment, mirroring the
// module-level constants in Node. getenv is injected so unit tests do not have
// to mutate the process environment (the package default passes os.Getenv).
func ConfigFromEnv(getenv func(string) string) RateLimitConfig {
	cfg := RateLimitDefaults()
	cfg.Default.Max = EnvLimit(getenv, EnvRateLimitDefaultMax, DefaultLimit)
	cfg.EmailOthers.Max = EnvLimit(getenv, EnvRateLimitEmailOthersMax, EmailOthersLimit)
	cfg.TrustProxy = getenv(EnvTrustProxy) == "true"
	return cfg
}

// processRateLimitConfig is computed once per process, like the Node module
// constants: changing RATE_LIMIT_* after startup has no effect.
var processRateLimitConfig = sync.OnceValue(func() RateLimitConfig {
	return ConfigFromEnv(os.Getenv)
})

// ProcessRateLimitConfig returns the process-wide configuration read from the
// environment on first use.
func ProcessRateLimitConfig() RateLimitConfig {
	return processRateLimitConfig()
}

// ShouldRateLimit transcribes shouldRateLimit()
// (apps/api/src/common/rate-limit.ts:42-46): only /api, /push and /webhook
// prefixes are counted. Static SPA assets and the HTML document are excluded on
// purpose — counting them makes a few page loads exhaust the default bucket.
//
// path is compared verbatim, as Node compares req.url (raw path + query). The
// middleware feeds the raw request URI for that reason; callers passing a
// decoded URL.Path get the same answer for every real route.
func ShouldRateLimit(path string) bool {
	if path == "/push" || strings.HasPrefix(path, "/push/") {
		return true
	}
	if path == "/webhook" || strings.HasPrefix(path, "/webhook/") {
		return true
	}
	return path == "/api" || strings.HasPrefix(path, "/api/")
}

// RateLimitClassOf transcribes rateLimitClassOf()
// (apps/api/src/common/rate-limit.ts:48-55).
//
// Only the first three classes are chosen here. emailToOthers is not a path
// class: Node's push service calls consumeRateLimit('emailToOthers', `user:${id}`)
// explicitly (apps/api/src/modules/push/push.service.ts:103), because the abuse
// vector is an authorized sender rather than an address. Stage 3 must do the
// same through ConsumeRateLimit/RateLimitClassEmailToOthers.
func RateLimitClassOf(path string) RateLimitClass {
	if path == "/push" || strings.HasPrefix(path, "/push/") ||
		path == "/webhook" || strings.HasPrefix(path, "/webhook/") {
		return RateLimitClassPush
	}
	if strings.HasPrefix(path, "/api/auth/") {
		return RateLimitClassCritical
	}
	return RateLimitClassDefault
}

// RuleForClass returns the bucket for cls. Unknown classes fall through to the
// default bucket, matching the ternary chain in Node (rate-limit.ts:58-67).
func (c RateLimitConfig) RuleForClass(cls RateLimitClass) RateLimitRule {
	switch cls {
	case RateLimitClassPush:
		return c.Push
	case RateLimitClassCritical:
		return c.Critical
	case RateLimitClassEmailToOthers:
		return c.EmailOthers
	default:
		return c.Default
	}
}

// BucketForPath returns the (max, window) pair a path is counted against.
// max == 0 and window == 0 mean "not rate limited" (static assets, the SPA
// document, /ws — see ShouldRateLimit).
//
// The emailToOthers bucket is never returned: it is not path-derived (see
// RateLimitClassOf). Use RuleForClass(RateLimitClassEmailToOthers) for it.
func (c RateLimitConfig) BucketForPath(path string) (max int, window time.Duration) {
	if !ShouldRateLimit(path) {
		return 0, 0
	}
	rule := c.RuleForClass(RateLimitClassOf(path))
	return rule.Max, rule.Window
}

// BucketForPath is BucketForPath on the process-wide configuration, the
// package-level helper T2.9 and the parity tests use.
func BucketForPath(path string) (max int, window time.Duration) {
	return ProcessRateLimitConfig().BucketForPath(path)
}

// rateBucket is the per-key window state (Node: {count, resetAt}).
type rateBucket struct {
	count   int
	resetAt time.Time
}

// defaultSweepThreshold bounds the bucket map. Node never removes entries
// (rate-limit.ts keeps them until the key is seen again), which leaks one entry
// per distinct client IP for the lifetime of the process. The Go limiter sweeps
// expired entries whenever the map reaches this size; the sweep only drops
// entries whose resetAt has already passed, which Node would treat as expired on
// the next access anyway, so observable behaviour is unchanged.
const defaultSweepThreshold = 1024

// defaultSweepInterval bounds how often the limiter scans its map for expired
// windows: at most one scan per minute, and only while the map is at or above
// defaultSweepThreshold. Both numbers keep the hot path free of full-map scans.
const defaultSweepInterval = time.Minute

// Limiter is the in-memory fixed-window limiter: one mutex-protected map keyed
// by "class:key", the direct counterpart of Node's module-level buckets Map.
//
// The zero value is NOT usable; construct one with NewLimiter,
// NewLimiterWithClock or DefaultLimiter.
type Limiter struct {
	mu      sync.Mutex
	buckets map[string]rateBucket
	cfg     RateLimitConfig
	now     func() time.Time
	// sweepThreshold is defaultSweepThreshold in production; tests lower it to
	// exercise the sweep without 1024 keys.
	sweepThreshold int
	// sweepInterval throttles the sweep to at most one map scan per interval.
	// Without it a map that stays above the threshold would be rescanned on
	// every request.
	sweepInterval time.Duration
	// lastSweep is the clock time of the previous sweep.
	lastSweep time.Time
}

// NewLimiter builds a limiter with the given configuration and the real clock.
func NewLimiter(cfg RateLimitConfig) *Limiter {
	return NewLimiterWithClock(cfg, time.Now)
}

// NewLimiterWithClock is NewLimiter with an injectable clock. The window-expiry
// tests use it instead of sleeping for 20 minutes.
func NewLimiterWithClock(cfg RateLimitConfig, now func() time.Time) *Limiter {
	if now == nil {
		now = time.Now
	}
	return &Limiter{
		buckets:        make(map[string]rateBucket),
		cfg:            cfg,
		now:            now,
		sweepThreshold: defaultSweepThreshold,
		sweepInterval:  defaultSweepInterval,
	}
}

// NewLimiterFromEnv builds a limiter from the current environment, the way the
// Node module does at import time.
func NewLimiterFromEnv() *Limiter {
	return NewLimiter(ConfigFromEnv(os.Getenv))
}

// Config returns the configuration the limiter was built with. cfg is immutable
// after construction, so no lock is needed.
func (l *Limiter) Config() RateLimitConfig {
	return l.cfg
}

// RuleForClass returns the bucket for cls under this limiter's configuration.
func (l *Limiter) RuleForClass(cls RateLimitClass) RateLimitRule {
	return l.Config().RuleForClass(cls)
}

// Consume transcribes consumeRateLimit()
// (apps/api/src/common/rate-limit.ts:57-80).
//
// It returns limited == false when the request is allowed. When limited it
// returns retryAfterSeconds, the value Node writes into Retry-After:
// max(1, ceil((resetAt-now)/1000)).
//
// The count is incremented BEFORE the limit check (Node rate-limit.ts:75-76), so
// rejected requests keep extending count but never move resetAt; the window
// starts at the first request that finds no live bucket. Keys are namespaced by
// class ("push:1.2.3.4"), exactly like Node's `${cls}:${key}`.
func (l *Limiter) Consume(cls RateLimitClass, key string) (retryAfterSeconds int, limited bool) {
	rule := l.RuleForClass(cls)
	now := l.now()
	id := string(cls) + ":" + key

	l.mu.Lock()
	defer l.mu.Unlock()

	bucket, ok := l.buckets[id]
	if !ok || !bucket.resetAt.After(now) {
		l.buckets[id] = rateBucket{count: 1, resetAt: now.Add(rule.Window)}
		l.maybeSweepLocked(now)
		return 0, false
	}

	bucket.count++
	l.buckets[id] = bucket
	l.maybeSweepLocked(now)

	if bucket.count > rule.Max {
		return retryAfterSecondsUntil(bucket.resetAt, now), true
	}
	return 0, false
}

// maybeSweepLocked runs the expired-entry sweep when the map has grown past its
// threshold, at most once per sweepInterval.
//
// Strategy: Node never removes entries (rate-limit.ts:30 keeps the Map for the
// process lifetime), so a long-running instance with many client IPs grows
// without bound. The Go limiter keeps the same fixed-window semantics but
// periodically drops entries whose resetAt has already passed — precisely the
// entries Node would re-initialise on their next request. A sweep therefore
// cannot change any observable decision; it only keeps memory bounded.
//
// The interval matters for cost: without it, a map sitting above the threshold
// would be rescanned on every request. With it, a burst of distinct clients
// costs one O(len) scan per minute.
//
// Callers hold l.mu.
func (l *Limiter) maybeSweepLocked(now time.Time) {
	if l.sweepThreshold <= 0 || len(l.buckets) < l.sweepThreshold {
		return
	}
	if l.sweepInterval > 0 && !l.lastSweep.IsZero() && now.Sub(l.lastSweep) < l.sweepInterval {
		return
	}
	l.sweepExpiredLocked(now)
	l.lastSweep = now
}

// sweepExpiredLocked removes entries whose window has passed. Callers hold l.mu.
func (l *Limiter) sweepExpiredLocked(now time.Time) {
	for id, bucket := range l.buckets {
		if !bucket.resetAt.After(now) {
			delete(l.buckets, id)
		}
	}
}

// retryAfterSecondsUntil is max(1, ceil(d/1000ms)) as in Node
// (apps/api/src/common/rate-limit.ts:77).
func retryAfterSecondsUntil(resetAt, now time.Time) int {
	remaining := resetAt.Sub(now)
	if remaining <= 0 {
		return 1
	}
	seconds := int((remaining + time.Second - 1) / time.Second) // integer ceil
	if seconds < 1 {
		return 1
	}
	return seconds
}

// Reset clears every bucket, the counterpart of resetRateLimits()
// (apps/api/src/common/rate-limit.ts:83-85). It exists for tests.
func (l *Limiter) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buckets = make(map[string]rateBucket)
	l.lastSweep = time.Time{}
}

// BucketCount reports how many live-or-expired entries the map holds. Used by
// tests (and the evidence file) to prove static paths allocate no buckets and
// that the sweep works. Node has no equivalent; it is diagnostic only.
func (l *Limiter) BucketCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

// Middleware wraps next with this limiter, reproducing the Fastify preHandler in
// apps/api/src/main.ts:95-108. The trustProxy decision comes from the limiter's
// own configuration (the process-level TRUST_PROXY read).
//
// Requests outside ShouldRateLimit pass through untouched and allocate no
// bucket. For classified routes the key is ClientIP (never the XFF header when
// TrustProxy is false). Over the limit the response is
// 429 {success:false, message:"请求过于频繁，请稍后再试", code:"RATE_LIMITED"} with a
// Retry-After header and no X-RateLimit-* headers — that is the complete header
// set Node emits. The handler is not invoked for a limited request.
func (l *Limiter) Middleware(next stdhttp.Handler) stdhttp.Handler {
	return l.MiddlewareWithTrustProxy(next, l.cfg.TrustProxy)
}

// MiddlewareWithTrustProxy is Middleware with the X-Forwarded-For trust
// decision supplied by the caller instead of the limiter's configuration.
//
// T2.9 uses it so Config.TrustProxy (TRUST_PROXY parsed by cmd/np and mirrored
// from Node's FastifyAdapter) drives client-key derivation while the bucket
// limits, classes, windows and counters stay process-wide (DefaultLimiter), as
// Node's single module-level bucket map does. Only the client key changes.
func (l *Limiter) MiddlewareWithTrustProxy(next stdhttp.Handler, trustProxy bool) stdhttp.Handler {
	if next == nil {
		next = stdhttp.NotFoundHandler()
	}
	return stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		url := requestURL(r)
		if !ShouldRateLimit(url) {
			next.ServeHTTP(w, r)
			return
		}

		class := RateLimitClassOf(url)
		key := ClientIP(r, trustProxy)
		retryAfter, limited := l.Consume(class, key)
		if !limited {
			next.ServeHTTP(w, r)
			return
		}

		w.Header().Set(retryAfterHeader, strconv.Itoa(retryAfter))
		// WriteError renders {"success":false,"message","code"} with
		// Content-Type "application/json; charset=utf-8", matching Fastify.
		WriteError(w, r, NewAPIError(CodeRateLimited, rateLimitedMessage))
	})
}

// RateLimitMiddleware wraps next with the process-wide limiter
// (DefaultLimiter). It is the package-level entry point required by T2.4.
//
// The environment (RATE_LIMIT_*, TRUST_PROXY) is read once, on first use, which
// matches Node reading it at module import; later env changes are ignored by
// design. Use NewLimiter(...).Middleware for an isolated instance.
func RateLimitMiddleware(next stdhttp.Handler) stdhttp.Handler {
	return DefaultLimiter().Middleware(next)
}

// rateLimitMiddleware is the T2.9 router hook shape recorded in router.go
// ("@hook: rate-limit" → handler = rateLimitMiddleware(s)(handler)). The bucket
// map and limits stay process-wide (DefaultLimiter, matching Node's module-level
// store); Config.TrustProxy only decides whether ClientIP reads X-Forwarded-For.
func rateLimitMiddleware(s *Server) func(stdhttp.Handler) stdhttp.Handler {
	limiter := DefaultLimiter()
	trustProxy := false
	if s != nil {
		trustProxy = s.cfg.TrustProxy
	}
	return func(next stdhttp.Handler) stdhttp.Handler {
		return limiter.MiddlewareWithTrustProxy(next, trustProxy)
	}
}

var defaultLimiterOnce = sync.OnceValue(func() *Limiter {
	return NewLimiter(ProcessRateLimitConfig())
})

// DefaultLimiter returns the process-wide limiter. Node keeps a single
// module-level bucket map, so every middleware and service in this process
// shares these counters; T2.9's middleware and stage 3's push module must use
// this one (or ConsumeRateLimit) to keep the emailToOthers and IP buckets in the
// same process-wide space Node uses.
func DefaultLimiter() *Limiter {
	return defaultLimiterOnce()
}

// ConsumeRateLimit is the package-level counterpart of Node's consumeRateLimit,
// bound to the process-wide limiter. Stage 3's push handler calls
// ConsumeRateLimit(RateLimitClassEmailToOthers, "user:"+userID) and, when
// limited, throws
// NewAPIError(CodeRateLimited, fmt.Sprintf("向他人邮箱发信过于频繁，请 %d 秒后再试", retryAfter))
// — the exact Node call site (apps/api/src/modules/push/push.service.ts:103-109).
// That error has no Retry-After header; only the preHandler sets one.
func ConsumeRateLimit(cls RateLimitClass, key string) (retryAfterSeconds int, limited bool) {
	return DefaultLimiter().Consume(cls, key)
}

// ResetRateLimits clears the process-wide limiter, the counterpart of Node's
// resetRateLimits() test hook.
func ResetRateLimits() {
	DefaultLimiter().Reset()
}

// ClientIP resolves the rate-limit key for a request.
//
// Transcribed from Fastify: with trustProxy disabled, request.ip is the socket
// remote address, so a forged X-Forwarded-For cannot rotate buckets (Q-09,
// apps/api/src/main.ts:52-57). With TRUST_PROXY=true, Fastify's
// buildRequestWithTrustProxy returns the LAST element of forwarded(req)
// (fastify/lib/request.js:102-116), i.e. the leftmost non-empty
// X-Forwarded-For hop — the original client — falling back to the socket
// address when the header is absent or empty. Multiple header lines are joined
// with ", " by Node's HTTP parser, so the first non-empty segment of the joined
// value is the client. Values are not validated (proxy-addr does not either).
//
// The address is returned without the port. "unknown" mirrors main.ts:96's
// `req.ip || 'unknown'` fallback for transports without a remote address.
func ClientIP(r *stdhttp.Request, trustProxy bool) string {
	if r == nil {
		return "unknown"
	}
	if trustProxy {
		if forwarded := forwardedForClient(r); forwarded != "" {
			return forwarded
		}
	}
	if host := remoteHost(r.RemoteAddr); host != "" {
		return host
	}
	return "unknown"
}

// forwardedForClient returns the leftmost non-empty X-Forwarded-For hop, or ""
// when the header carries no address. The trimming matches @fastify/forwarded
// (space/tab) widened to all whitespace, which is what Node's HTTP parser leaves
// in the header value anyway.
func forwardedForClient(r *stdhttp.Request) string {
	values := r.Header.Values("X-Forwarded-For")
	if len(values) == 0 {
		return ""
	}
	// Node joins duplicate header lines with ", " before parsing.
	joined := strings.Join(values, ", ")
	for _, hop := range strings.Split(joined, ",") {
		if candidate := strings.TrimSpace(hop); candidate != "" {
			return candidate
		}
	}
	return ""
}

// remoteHost strips the port from net/http's "host:port" RemoteAddr. A value
// without a port is returned unchanged so custom transports behave like Node's
// socket.remoteAddress.
func remoteHost(remoteAddr string) string {
	if remoteAddr == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return host
	}
	return remoteAddr
}

// requestURL returns the URL the limiter classifies, matching Node's req.url
// (raw path plus query string). net/http exposes it as RequestURI; tests and
// programmatic requests may leave it empty, in which case the encoded URL is
// used instead.
func requestURL(r *stdhttp.Request) string {
	if r == nil {
		return "/"
	}
	if r.RequestURI != "" {
		return r.RequestURI
	}
	if r.URL == nil {
		return "/"
	}
	return r.URL.RequestURI()
}
