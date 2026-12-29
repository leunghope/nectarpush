// Package update implements GET /api/update/check (T3.10): ask GitHub for the
// latest release, compare it with the running version and report a
// 10-minute-cached answer.
//
// The reference implementation is NestJS:
//
//	apps/api/src/modules/update/update.controller.ts
//	apps/api/src/modules/update/update.service.ts
//
// Everything observable is reproduced: the response member order and value
// shapes, the 8-second per-request timeout, the request headers
// (accept/user-agent/authorization), the 404 → tag-list fallback, the exact
// Chinese failure copy, and the 10-minute cache that `?force=true|1` bypasses.
//
// Failure branch (measured against Node, no external network):
//
//	unreachable upstream / timeout / bad URL  502 UPDATE_CHECK_FAILED
//	                                          "无法连接更新服务器，请检查网络后重试"
//	HTTP 404 (custom upstream, no fallback)   502 "无法获取最新版本信息，请稍后重试"
//	other non-2xx                             502 "更新服务器返回 N，…"
//	2xx with an unparsable/empty document      502 "无法获取最新版本信息，请稍后重试"
//
// The network is only ever touched by getJSON; tests point the two endpoints at
// an httptest server, and production points at api.github.com unless
// UPDATE_CHECK_URL says otherwise.
package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// GitHub coordinates and the service's timing constants
// (apps/api/src/modules/update/update.service.ts:13-17).
const (
	defaultRepo = "leunghope/nectarpush"

	releasesURL = "https://api.github.com/repos/" + defaultRepo + "/releases/latest"
	tagsURL     = "https://api.github.com/repos/" + defaultRepo + "/tags"

	cacheTTL       = 10 * time.Minute
	requestTimeout = 8 * time.Second

	// codeUpdateCheckFailed is shared by every failure of this endpoint.
	codeUpdateCheckFailed = "UPDATE_CHECK_FAILED"
	// codeForbidden is the session guard's answer for a non-root role.
	codeForbidden = "FORBIDDEN"

	// defaultVersion mirrors currentVersion()'s last fallback.
	defaultVersion = "0.2.0"

	// checkedAtLayout mirrors Date.prototype.toISOString: exactly three
	// fractional digits and a Z suffix (measured: "2026-11-24T21:43:31.180Z").
	checkedAtLayout = "2006-01-02T15:04:05.000Z"
)

// Failure copy, verbatim from update.service.ts.
const (
	messageUnreachable = "无法连接更新服务器，请检查网络后重试"
	messageNoRelease   = "无法获取最新版本信息，请稍后重试"
	messageBadStatus   = "更新服务器返回 %d，请稍后重试（可通过 UPDATE_CHECK_URL 覆盖地址）"
)

// Error is the endpoint's business error: contract code plus wire message.
type Error struct {
	Code    string
	Message string
}

// Error implements error; Message is the wire value, Code the contract code.
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Code + ": " + e.Message
}

// AsError unwraps a *Error from err.
func AsError(err error) (*Error, bool) {
	var target *Error
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}

// newError builds a plain business error.
func newError(code, message string) *Error {
	return &Error{Code: code, Message: message}
}

// RequireRoot mirrors the controller's `@Roles('root')`: only the root role may
// check for updates, other authenticated roles get 403 FORBIDDEN with the
// guard's copy. Anonymous requests are answered 401 by the session middleware.
func RequireRoot(role string) *Error {
	if role == "root" {
		return nil
	}
	return newError(codeForbidden, "无权执行该操作")
}

// Config is the process-level input of the service. The handler fills it from
// Server.Config plus the update-related environment variables.
type Config struct {
	// CurrentVersion is the running version with the v prefix already stripped
	// (public.ResolveVersion); it becomes current_version and the User-Agent.
	CurrentVersion string

	// ReleaseURL is the "latest release" endpoint. UPDATE_CHECK_URL (trimmed)
	// when set, otherwise the GitHub API default. Empty means the default.
	ReleaseURL string

	// TagsURL is the tag-list endpoint used by the 404 fallback. Empty means the
	// GitHub API default. Kept injectable so tests can exercise the fallback
	// without touching the network.
	TagsURL string

	// TagsFallback reports whether a 404 from ReleaseURL may fall back to
	// TagsURL. It mirrors Node's raw `!process.env.UPDATE_CHECK_URL` test: a
	// custom upstream URL disables the fallback (Node never guesses a custom
	// server's tags endpoint).
	TagsFallback bool

	// Token is GITHUB_TOKEN; when set it is sent as a bearer token, which is
	// what keeps the 60-requests-per-hour anonymous limit away.
	Token string

	// Client is the HTTP client (nil → a default client with no global
	// timeout; the per-request deadline comes from requestTimeout).
	Client *http.Client

	// Now is the clock (nil → time.Now). Tests pin it for the cache and for
	// checked_at.
	Now func() time.Time
}

// Service is the update checker. It is built per request, but its cache is
// process-wide: Node keeps the cache on the singleton UpdateService, so
// building a fresh Service for every request must not reset it.
type Service struct {
	cfg   Config
	cache *cache
}

// Result is the response data. Member order matches the measured Node payload.
type Result struct {
	CurrentVersion  string  `json:"current_version"`
	LatestVersion   string  `json:"latest_version"`
	UpdateAvailable bool    `json:"update_available"`
	ReleaseURL      string  `json:"release_url"`
	ReleaseName     string  `json:"release_name"`
	PublishedAt     *string `json:"published_at"`
	CheckedAt       string  `json:"checked_at"`
}

// cache is Node's `private cache: { at, data } | null`.
type cache struct {
	mu   sync.Mutex
	at   time.Time
	data *Result
}

// processCache mirrors Node's singleton-held cache.
var processCache = &cache{}

// get returns the cached result when it is still inside the TTL window.
func (c *cache) get(now time.Time) (Result, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data == nil || now.Sub(c.at) >= cacheTTL {
		return Result{}, false
	}
	return *c.data, true
}

// set stores a copy so callers cannot mutate the cache through their value.
func (c *cache) set(now time.Time, data Result) {
	c.mu.Lock()
	defer c.mu.Unlock()
	copied := data
	c.at = now
	c.data = &copied
}

// clear drops the cached entry. Only tests use it — production never needs to
// forget a successful check — but it is a method rather than a test-only
// reassignment so the mutex stays the single lock.
func (c *cache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = time.Time{}
	c.data = nil
}

// New builds a Service and normalizes the config the way update.service.ts
// resolves its environment at call time.
func New(cfg Config) *Service {
	cfg.CurrentVersion = strings.TrimSpace(stripVersionPrefix(cfg.CurrentVersion))
	if cfg.CurrentVersion == "" {
		cfg.CurrentVersion = defaultVersion
	}
	cfg.ReleaseURL = strings.TrimSpace(cfg.ReleaseURL)
	cfg.TagsURL = strings.TrimSpace(cfg.TagsURL)
	if cfg.ReleaseURL == "" {
		cfg.ReleaseURL = releasesURL
	}
	if cfg.TagsURL == "" {
		cfg.TagsURL = tagsURL
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{cfg: cfg, cache: processCache}
}

// Check mirrors UpdateService.check(): a cached answer is returned unless force
// is set, and only a successful fetch is cached.
func (s *Service) Check(ctx context.Context, force bool) (Result, error) {
	now := s.cfg.Now()
	if !force {
		if cached, ok := s.cache.get(now); ok {
			return cached, nil
		}
	}
	result, err := s.fetchLatest(ctx, now)
	if err != nil {
		return Result{}, err
	}
	s.cache.set(now, result)
	return result, nil
}

// fetchLatest mirrors UpdateService.fetchLatest().
func (s *Service) fetchLatest(ctx context.Context, now time.Time) (Result, error) {
	current := s.cfg.CurrentVersion
	checkedAt := now.UTC().Format(checkedAtLayout)

	primary, err := s.getJSON(ctx, s.cfg.ReleaseURL)
	if err != nil {
		return Result{}, err
	}
	latest := parseRelease(primary.data, primary.url)
	if latest == nil && primary.notFound && s.cfg.TagsFallback {
		fallback, err := s.getJSON(ctx, s.cfg.TagsURL)
		if err != nil {
			return Result{}, err
		}
		latest = parseTag(fallback.data)
	}
	if latest == nil {
		return Result{}, newError(codeUpdateCheckFailed, messageNoRelease)
	}

	latestVersion := stripVersionPrefix(latest.tag)
	releaseName := latest.tag
	if latest.name != nil && *latest.name != "" {
		releaseName = *latest.name
	}
	return Result{
		CurrentVersion:  current,
		LatestVersion:   latestVersion,
		UpdateAvailable: isNewerVersion(latestVersion, current),
		ReleaseURL:      latest.url,
		ReleaseName:     releaseName,
		PublishedAt:     latest.publishedAt,
		CheckedAt:       checkedAt,
	}, nil
}

// jsonResponse is the getJson() return shape: parsed document (nil when the
// body was not valid JSON), the URL that was asked, and the 404 marker.
type jsonResponse struct {
	data     any
	url      string
	notFound bool
}

// getJSON mirrors UpdateService.getJson(): same headers, same 8-second
// deadline, same error copy. A transport error (connection refused, timeout,
// bad scheme) becomes the "无法连接更新服务器" failure; 404 is not an error but a
// marker that enables the tag fallback; every other non-2xx becomes the
// "更新服务器返回 N" failure. An unparsable body yields a nil document, which the
// caller turns into "无法获取最新版本信息，请稍后重试".
func (s *Service) getJSON(ctx context.Context, url string) (jsonResponse, error) {
	requestCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, url, nil)
	if err != nil {
		// Node's fetch() rejects a relative/bad URL before any socket work and
		// lands in the same catch block.
		return jsonResponse{}, newError(codeUpdateCheckFailed, messageUnreachable)
	}
	request.Header.Set("accept", "application/vnd.github+json")
	request.Header.Set("user-agent", "NectarPush/"+s.cfg.CurrentVersion)
	if s.cfg.Token != "" {
		request.Header.Set("authorization", "Bearer "+s.cfg.Token)
	}

	response, err := s.cfg.Client.Do(request)
	if err != nil {
		return jsonResponse{}, newError(codeUpdateCheckFailed, messageUnreachable)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}()

	if response.StatusCode == http.StatusNotFound {
		return jsonResponse{data: nil, url: url, notFound: true}, nil
	}
	if response.StatusCode < http.StatusOK || response.StatusCode > 299 {
		return jsonResponse{}, newError(
			codeUpdateCheckFailed,
			fmt.Sprintf(messageBadStatus, response.StatusCode),
		)
	}

	body, err := io.ReadAll(response.Body)
	if err != nil {
		return jsonResponse{}, newError(codeUpdateCheckFailed, messageUnreachable)
	}
	var data any
	if err := json.Unmarshal(body, &data); err != nil {
		// Node's res.json().catch(() => null).
		data = nil
	}
	return jsonResponse{data: data, url: url}, nil
}

// release is the parsed "latest release" the response is built from.
type release struct {
	tag         string
	name        *string
	url         string
	publishedAt *string
}

// parseRelease mirrors parseRelease(data, fallbackUrl): the GitHub release
// object, an array (→ parseTag), or nothing.
func parseRelease(data any, fallbackURL string) *release {
	if data == nil {
		return nil
	}
	if list, ok := data.([]any); ok {
		return parseTag(list)
	}
	object, ok := data.(map[string]any)
	if !ok {
		return nil
	}
	tag := stringMember(object, "tag_name")
	if tag == "" {
		tag = stringMember(object, "version")
	}
	if tag == "" {
		return nil
	}
	url := stringMember(object, "html_url")
	if url == "" {
		url = stringMember(object, "url")
	}
	if url == "" {
		url = fallbackURL
	}
	return &release{
		tag:         tag,
		name:        optionalStringMember(object, "name"),
		url:         url,
		publishedAt: optionalStringMember(object, "published_at"),
	}
}

// parseTag mirrors parseTag(data): the first entry of the GitHub tags array
// (or the value itself), with the release page URL synthesized from the tag.
func parseTag(data any) *release {
	first := data
	if list, ok := data.([]any); ok {
		if len(list) == 0 {
			return nil
		}
		first = list[0]
	}
	object, ok := first.(map[string]any)
	if !ok {
		return nil
	}
	tag := stringMember(object, "name")
	if tag == "" {
		tag = stringMember(object, "tag_name")
	}
	if tag == "" {
		tag = stringMember(object, "version")
	}
	if tag == "" {
		return nil
	}
	return &release{
		tag:         tag,
		name:        nil,
		url:         "https://github.com/" + defaultRepo + "/releases/tag/" + encodeURIComponent(tag),
		publishedAt: nil,
	}
}

// stringMember returns object[key] when it is a non-empty string.
func stringMember(object map[string]any, key string) string {
	value, ok := object[key].(string)
	if !ok {
		return ""
	}
	return value
}

// optionalStringMember mirrors `typeof x === 'string' ? x : null` — including
// the empty string, which stays a string (Node then treats "" as falsy when it
// picks between name and tag).
func optionalStringMember(object map[string]any, key string) *string {
	value, ok := object[key].(string)
	if !ok {
		return nil
	}
	return &value
}

// encodeURIComponent mirrors the JS function used to build the release-tag URL:
// everything except A-Za-z0-9 - _ . ! ~ * ' ( ) is percent-encoded as UTF-8.
// net/url.PathEscape is close but differs on a few characters (e.g. ':'), so the
// rule is spelled out instead of approximated.
func encodeURIComponent(value string) string {
	const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.!~*'()"
	var builder strings.Builder
	builder.Grow(len(value))
	for index := 0; index < len(value); index++ {
		character := value[index]
		if strings.IndexByte(unreserved, character) >= 0 {
			builder.WriteByte(character)
			continue
		}
		fmt.Fprintf(&builder, "%%%02X", character)
	}
	return builder.String()
}
