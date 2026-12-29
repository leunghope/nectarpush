package update

// Tests for the update module.
//
// Case names mirror the Node spec they translate (apps/api/test/update.spec.ts),
// with a `[go]` suffix. The GitHub API is replaced by an httptest server: no
// test may ever reach api.github.com, and the suite asserts the in-process
// request count so the 10-minute cache is observable.
//
// The HTTP layer is not exercised here: status codes and envelopes are pinned by
// the parity run (scripts/go-parity/cases/update.txt).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fixtureClock is a controllable clock for the cache and checked_at.
type fixtureClock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock(iso string) *fixtureClock {
	parsed, err := time.Parse(time.RFC3339Nano, iso)
	if err != nil {
		panic(err)
	}
	return &fixtureClock{now: parsed}
}

func (c *fixtureClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fixtureClock) Advance(delta time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(delta)
}

// newTestService builds a Service with the process cache cleared, so cases do
// not inherit each other's 10-minute window.
func newTestService(t *testing.T, cfg Config) *Service {
	t.Helper()
	processCache.clear()
	t.Cleanup(processCache.clear)
	return New(cfg)
}

// jsonServer answers every request with body and status, counting calls.
func jsonServer(t *testing.T, status int, body string) (*httptest.Server, *int32) {
	t.Helper()
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

// TestVersionParts translates "strips v prefixes and prerelease suffixes".
func TestVersionComparison(t *testing.T) {
	t.Run("strips v prefixes and prerelease suffixes [go]", func(t *testing.T) {
		cases := []struct {
			raw  string
			want []int
		}{
			{"v1.2.3", []int{1, 2, 3}},
			{"0.2.0-beta.1", []int{0, 2, 0}},
			{"1.2.3+build.7", []int{1, 2, 3}},
			{" V2.0 ", []int{2, 0}},
			{"", nil},
			{"   ", nil},
			// Trailing unparsable segments are popped; an interior one poisons
			// the whole vector (Node's every(isFinite) guard).
			{"1.2.x", []int{1, 2}},
			{"1.x.3", nil},
			{"1.2.3-beta", []int{1, 2, 3}},
		}
		for _, testCase := range cases {
			got := versionParts(testCase.raw)
			if len(got) != len(testCase.want) {
				t.Fatalf("versionParts(%q) = %v, want %v", testCase.raw, got, testCase.want)
			}
			for index := range got {
				if got[index] != testCase.want[index] {
					t.Fatalf("versionParts(%q) = %v, want %v", testCase.raw, got, testCase.want)
				}
			}
		}
	})

	t.Run("compares numerically, not lexically [go]", func(t *testing.T) {
		cases := []struct {
			latest  string
			current string
			want    bool
		}{
			{"0.10.0", "0.9.9", true},
			{"1.0", "1.0.0", false},
			{"v2.0.0", "1.99.99", true},
			{"0.1.0", "0.1.0", false},
			{"nonsense", "0.1.0", false},
			// The boundary the task card calls out: numeric, not lexicographic.
			{"1.2.10", "1.2.3", true},
			{"1.2.3", "1.2.10", false},
			{"1.2.9", "1.2.10", false},
			// Pre-release suffixes only matter through their numeric core.
			{"1.2.4-beta.1", "1.2.3", true},
			{"1.2.3-beta.2", "1.2.3", false},
			// Missing segments read as 0.
			{"1.2.0.0", "1.2", false},
			{"1.3", "1.2.9", true},
		}
		for _, testCase := range cases {
			if got := isNewerVersion(testCase.latest, testCase.current); got != testCase.want {
				t.Fatalf("isNewerVersion(%q, %q) = %v, want %v", testCase.latest, testCase.current, got, testCase.want)
			}
		}
	})
}

// TestCheckReportstranslates "reports an available update from the latest
// release" and "reports no update when the release equals the current version".
func TestCheckReports(t *testing.T) {
	t.Run("reports an available update from the latest release [go]", func(t *testing.T) {
		server, calls := jsonServer(t, http.StatusOK, `{
			"tag_name": "v0.2.0",
			"name": "NectarPush 0.2.0",
			"html_url": "https://github.com/leunghope/nectarpush/releases/tag/v0.2.0",
			"published_at": "2026-11-01T00:00:00Z"
		}`)
		service := newTestService(t, Config{
			CurrentVersion: "0.1.0",
			ReleaseURL:     server.URL,
			TagsFallback:   false,
			Now:            newClock("2026-11-25T05:00:00Z").Now,
		})
		result, err := service.Check(context.Background(), false)
		if err != nil {
			t.Fatalf("check: %v", err)
		}
		if result.CurrentVersion != "0.1.0" || result.LatestVersion != "0.2.0" {
			t.Fatalf("versions = %q → %q", result.CurrentVersion, result.LatestVersion)
		}
		if !result.UpdateAvailable {
			t.Fatal("update_available = false, want true")
		}
		if result.ReleaseName != "NectarPush 0.2.0" {
			t.Fatalf("release_name = %q", result.ReleaseName)
		}
		if result.ReleaseURL != "https://github.com/leunghope/nectarpush/releases/tag/v0.2.0" {
			t.Fatalf("release_url = %q", result.ReleaseURL)
		}
		if result.PublishedAt == nil || *result.PublishedAt != "2026-11-01T00:00:00Z" {
			t.Fatalf("published_at = %v, want the upstream string verbatim", result.PublishedAt)
		}
		if result.CheckedAt != "2026-11-25T05:00:00.000Z" {
			t.Fatalf("checked_at = %q, want millisecond ISO-8601", result.CheckedAt)
		}
		if atomic.LoadInt32(calls) != 1 {
			t.Fatalf("upstream calls = %d, want 1", *calls)
		}
		// The wire shape: member order and null-able members.
		encoded, err := json.Marshal(result)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		want := `{"current_version":"0.1.0","latest_version":"0.2.0","update_available":true,` +
			`"release_url":"https://github.com/leunghope/nectarpush/releases/tag/v0.2.0",` +
			`"release_name":"NectarPush 0.2.0","published_at":"2026-11-01T00:00:00Z",` +
			`"checked_at":"2026-11-25T05:00:00.000Z"}`
		if string(encoded) != want {
			t.Fatalf("payload = %s\nwant      %s", encoded, want)
		}
	})

	t.Run("reports no update when the release equals the current version [go]", func(t *testing.T) {
		server, _ := jsonServer(t, http.StatusOK, `{"tag_name":"0.1.0"}`)
		service := newTestService(t, Config{CurrentVersion: "0.1.0", ReleaseURL: server.URL})
		result, err := service.Check(context.Background(), false)
		if err != nil {
			t.Fatalf("check: %v", err)
		}
		if result.UpdateAvailable {
			t.Fatal("update_available = true, want false")
		}
		if result.PublishedAt != nil {
			t.Fatalf("published_at = %v, want nil when the release omits it", *result.PublishedAt)
		}
	})

	t.Run("falls back to the tag name when the release has no name [go]", func(t *testing.T) {
		server, _ := jsonServer(t, http.StatusOK, `{"tag_name":"v0.2.0"}`)
		service := newTestService(t, Config{CurrentVersion: "0.1.0", ReleaseURL: server.URL})
		result, err := service.Check(context.Background(), false)
		if err != nil {
			t.Fatalf("check: %v", err)
		}
		if result.ReleaseName != "v0.2.0" {
			t.Fatalf("release_name = %q, want the raw tag", result.ReleaseName)
		}
		if result.ReleaseURL != server.URL {
			t.Fatalf("release_url = %q, want the queried URL as fallback", result.ReleaseURL)
		}
	})
}

// TestCheckCacheTranslates "caches for 10 minutes but force bypasses the cache".
func TestCheckCache(t *testing.T) {
	t.Run("caches for 10 minutes but force bypasses the cache [go]", func(t *testing.T) {
		server, calls := jsonServer(t, http.StatusOK, `{"tag_name":"v0.3.0"}`)
		clock := newClock("2026-11-25T05:00:00Z")
		service := newTestService(t, Config{CurrentVersion: "0.1.0", ReleaseURL: server.URL, Now: clock.Now})

		first, err := service.Check(context.Background(), false)
		if err != nil {
			t.Fatalf("first check: %v", err)
		}
		if _, err := service.Check(context.Background(), false); err != nil {
			t.Fatalf("cached check: %v", err)
		}
		if got := atomic.LoadInt32(calls); got != 1 {
			t.Fatalf("upstream calls after two checks = %d, want 1", got)
		}

		clock.Advance(10*time.Minute - time.Second)
		cached, err := service.Check(context.Background(), false)
		if err != nil {
			t.Fatalf("still-fresh check: %v", err)
		}
		if got := atomic.LoadInt32(calls); got != 1 {
			t.Fatalf("upstream calls at TTL-1s = %d, want 1", got)
		}
		if cached.CheckedAt != first.CheckedAt {
			t.Fatalf("cached checked_at = %q, want the original %q", cached.CheckedAt, first.CheckedAt)
		}

		clock.Advance(2 * time.Second)
		if _, err := service.Check(context.Background(), false); err != nil {
			t.Fatalf("expired check: %v", err)
		}
		if got := atomic.LoadInt32(calls); got != 2 {
			t.Fatalf("upstream calls after expiry = %d, want 2", got)
		}

		if _, err := service.Check(context.Background(), true); err != nil {
			t.Fatalf("forced check: %v", err)
		}
		if got := atomic.LoadInt32(calls); got != 3 {
			t.Fatalf("upstream calls after force = %d, want 3", got)
		}
	})

	t.Run("a fresh Service still sees the process cache [go]", func(t *testing.T) {
		server, calls := jsonServer(t, http.StatusOK, `{"tag_name":"v0.3.0"}`)
		cfg := Config{CurrentVersion: "0.1.0", ReleaseURL: server.URL}
		if _, err := newTestService(t, cfg).Check(context.Background(), false); err != nil {
			t.Fatalf("first check: %v", err)
		}
		if _, err := New(cfg).Check(context.Background(), false); err != nil {
			t.Fatalf("second check: %v", err)
		}
		if got := atomic.LoadInt32(calls); got != 1 {
			t.Fatalf("upstream calls = %d, want 1 (cache is process-wide like Node's singleton)", got)
		}
	})

	t.Run("a failed check is not cached [go]", func(t *testing.T) {
		server, calls := jsonServer(t, http.StatusInternalServerError, "boom")
		service := newTestService(t, Config{CurrentVersion: "0.1.0", ReleaseURL: server.URL})
		if _, err := service.Check(context.Background(), false); err == nil {
			t.Fatal("expected a failure")
		}
		if _, err := service.Check(context.Background(), false); err == nil {
			t.Fatal("expected a second failure")
		}
		if got := atomic.LoadInt32(calls); got != 2 {
			t.Fatalf("upstream calls = %d, want 2", got)
		}
	})
}

// TestCheckTagsFallbackTranslates "falls back to the tags endpoint when there is
// no release yet".
func TestCheckTagsFallback(t *testing.T) {
	t.Run("falls back to the tags endpoint when there is no release yet [go]", func(t *testing.T) {
		releaseServer, _ := jsonServer(t, http.StatusNotFound, `{"message":"Not Found"}`)
		tagsServer, _ := jsonServer(t, http.StatusOK, `[{"name":"v0.4.0"},{"name":"v0.3.0"}]`)
		service := newTestService(t, Config{
			CurrentVersion: "0.1.0",
			ReleaseURL:     releaseServer.URL,
			TagsURL:        tagsServer.URL,
			TagsFallback:   true,
		})
		result, err := service.Check(context.Background(), false)
		if err != nil {
			t.Fatalf("check: %v", err)
		}
		if result.LatestVersion != "0.4.0" {
			t.Fatalf("latest_version = %q, want 0.4.0", result.LatestVersion)
		}
		wantURL := "https://github.com/leunghope/nectarpush/releases/tag/v0.4.0"
		if result.ReleaseURL != wantURL {
			t.Fatalf("release_url = %q, want %q", result.ReleaseURL, wantURL)
		}
		if result.ReleaseName != "v0.4.0" {
			t.Fatalf("release_name = %q, want the tag", result.ReleaseName)
		}
		if result.PublishedAt != nil {
			t.Fatalf("published_at = %v, want nil on the tags path", *result.PublishedAt)
		}
	})

	t.Run("a custom upstream never guesses a tags endpoint [go]", func(t *testing.T) {
		releaseServer, _ := jsonServer(t, http.StatusNotFound, `{"message":"Not Found"}`)
		tagsServer, tagsCalls := jsonServer(t, http.StatusOK, `[{"name":"v0.4.0"}]`)
		service := newTestService(t, Config{
			CurrentVersion: "0.1.0",
			ReleaseURL:     releaseServer.URL,
			TagsURL:        tagsServer.URL,
			TagsFallback:   false,
		})
		_, err := service.Check(context.Background(), false)
		business, ok := AsError(err)
		if !ok || business.Code != "UPDATE_CHECK_FAILED" || business.Message != messageNoRelease {
			t.Fatalf("error = %v, want UPDATE_CHECK_FAILED %q", err, messageNoRelease)
		}
		if got := atomic.LoadInt32(tagsCalls); got != 0 {
			t.Fatalf("tags calls = %d, want 0", got)
		}
	})

	t.Run("uses UPDATE_CHECK_URL as the upstream and does not guess tags [go]", func(t *testing.T) {
		server, _ := jsonServer(t, http.StatusOK,
			`{"version":"v1.0.0","url":"https://mirror.example.com/1.0.0"}`)
		service := newTestService(t, Config{
			CurrentVersion: "0.1.0",
			ReleaseURL:     server.URL,
			TagsFallback:   false,
		})
		result, err := service.Check(context.Background(), false)
		if err != nil {
			t.Fatalf("check: %v", err)
		}
		if result.LatestVersion != "1.0.0" {
			t.Fatalf("latest_version = %q", result.LatestVersion)
		}
		if result.ReleaseURL != "https://mirror.example.com/1.0.0" {
			t.Fatalf("release_url = %q, want the custom url member", result.ReleaseURL)
		}
	})
}

// TestCheckFailuresTranslates "raises UPDATE_CHECK_FAILED on upstream errors and
// empty payloads" and pins every measured failure branch.
func TestCheckFailures(t *testing.T) {
	t.Run("raises UPDATE_CHECK_FAILED on upstream errors and empty payloads [go]", func(t *testing.T) {
		cases := []struct {
			name    string
			status  int
			body    string
			wantMsg string
		}{
			{"server error", http.StatusInternalServerError, "boom",
				fmt.Sprintf(messageBadStatus, http.StatusInternalServerError)},
			{"gateway error", http.StatusBadGateway, "boom",
				fmt.Sprintf(messageBadStatus, http.StatusBadGateway)},
			{"empty object", http.StatusOK, `{}`, messageNoRelease},
			{"json null", http.StatusOK, `null`, messageNoRelease},
			{"unparsable body", http.StatusOK, "not json at all", messageNoRelease},
			{"empty array", http.StatusOK, `[]`, messageNoRelease},
			{"release without a tag", http.StatusOK, `{"name":"v1.0.0"}`, messageNoRelease},
		}
		for _, testCase := range cases {
			t.Run(testCase.name, func(t *testing.T) {
				server, _ := jsonServer(t, testCase.status, testCase.body)
				service := newTestService(t, Config{CurrentVersion: "0.1.0", ReleaseURL: server.URL})
				_, err := service.Check(context.Background(), false)
				business, ok := AsError(err)
				if !ok {
					t.Fatalf("error = %v, want a module business error", err)
				}
				if business.Code != "UPDATE_CHECK_FAILED" {
					t.Fatalf("code = %q, want UPDATE_CHECK_FAILED", business.Code)
				}
				if business.Message != testCase.wantMsg {
					t.Fatalf("message = %q, want %q", business.Message, testCase.wantMsg)
				}
			})
		}
	})

	t.Run("an unreachable upstream is a connection failure [go]", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		url := server.URL
		server.Close() // nothing listens there any more
		service := newTestService(t, Config{CurrentVersion: "0.1.0", ReleaseURL: url})
		_, err := service.Check(context.Background(), false)
		business, ok := AsError(err)
		if !ok || business.Message != messageUnreachable {
			t.Fatalf("error = %v, want %q", err, messageUnreachable)
		}
	})

	t.Run("a malformed upstream URL is a connection failure [go]", func(t *testing.T) {
		service := newTestService(t, Config{CurrentVersion: "0.1.0", ReleaseURL: "not a url"})
		_, err := service.Check(context.Background(), false)
		business, ok := AsError(err)
		if !ok || business.Message != messageUnreachable {
			t.Fatalf("error = %v, want %q", err, messageUnreachable)
		}
	})

	t.Run("the errors unwrap through errors.As [go]", func(t *testing.T) {
		var target *Error
		service := newTestService(t, Config{CurrentVersion: "0.1.0", ReleaseURL: "http://127.0.0.1:1/x"})
		_, err := service.Check(context.Background(), false)
		if !errors.As(err, &target) || target.Code != "UPDATE_CHECK_FAILED" {
			t.Fatalf("error = %v, want *Error", err)
		}
	})
}

// TestCheckRequestShape pins the headers GitHub sees: without them the request
// is rejected by the API or eats the anonymous rate limit.
func TestCheckRequestShape(t *testing.T) {
	t.Run("sends the GitHub accept, user-agent and token headers [go]", func(t *testing.T) {
		var (
			mu      sync.Mutex
			headers http.Header
			method  string
		)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			headers = r.Header.Clone()
			method = r.Method
			mu.Unlock()
			_, _ = w.Write([]byte(`{"tag_name":"v0.2.0"}`))
		}))
		t.Cleanup(server.Close)

		service := newTestService(t, Config{
			CurrentVersion: "1.2.3",
			ReleaseURL:     server.URL,
			Token:          "ghp_test",
		})
		if _, err := service.Check(context.Background(), false); err != nil {
			t.Fatalf("check: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if method != http.MethodGet {
			t.Fatalf("method = %q, want GET", method)
		}
		if got := headers.Get("accept"); got != "application/vnd.github+json" {
			t.Fatalf("accept = %q", got)
		}
		if got := headers.Get("user-agent"); got != "NectarPush/1.2.3" {
			t.Fatalf("user-agent = %q", got)
		}
		if got := headers.Get("authorization"); got != "Bearer ghp_test" {
			t.Fatalf("authorization = %q", got)
		}
	})

	t.Run("omits the authorization header without a token [go]", func(t *testing.T) {
		var seen string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen = r.Header.Get("authorization")
			_, _ = w.Write([]byte(`{"tag_name":"v0.2.0"}`))
		}))
		t.Cleanup(server.Close)
		service := newTestService(t, Config{CurrentVersion: "0.1.0", ReleaseURL: server.URL})
		if _, err := service.Check(context.Background(), false); err != nil {
			t.Fatalf("check: %v", err)
		}
		if seen != "" {
			t.Fatalf("authorization = %q, want empty", seen)
		}
	})
}

// TestParseHelpers pins the release/tag document shapes Node accepts.
func TestParseHelpers(t *testing.T) {
	t.Run("parseRelease prefers html_url then url then the queried url [go]", func(t *testing.T) {
		parsed := parseRelease(map[string]any{
			"tag_name": "v1.0.0",
			"html_url": "https://github.com/x/releases/tag/v1.0.0",
			"url":      "https://api.github.com/x",
		}, "https://fallback.example.com")
		if parsed == nil || parsed.url != "https://github.com/x/releases/tag/v1.0.0" {
			t.Fatalf("parsed = %+v", parsed)
		}
		parsed = parseRelease(map[string]any{"tag_name": "v1.0.0", "url": "https://api.example.com/x"}, "")
		if parsed == nil || parsed.url != "https://api.example.com/x" {
			t.Fatalf("parsed = %+v", parsed)
		}
		parsed = parseRelease(map[string]any{"tag_name": "v1.0.0"}, "https://fallback.example.com")
		if parsed == nil || parsed.url != "https://fallback.example.com" {
			t.Fatalf("parsed = %+v", parsed)
		}
	})

	t.Run("parseRelease treats an array as a tag list [go]", func(t *testing.T) {
		parsed := parseRelease([]any{map[string]any{"name": "v2.0.0"}}, "")
		if parsed == nil || parsed.tag != "v2.0.0" || parsed.publishedAt != nil {
			t.Fatalf("parsed = %+v", parsed)
		}
	})

	t.Run("parseTag percent-encodes the tag the way encodeURIComponent does [go]", func(t *testing.T) {
		parsed := parseTag([]any{map[string]any{"name": "v1.0.0+build/7"}})
		if parsed == nil {
			t.Fatal("parsed = nil")
		}
		want := "https://github.com/leunghope/nectarpush/releases/tag/v1.0.0%2Bbuild%2F7"
		if parsed.url != want {
			t.Fatalf("url = %q, want %q", parsed.url, want)
		}
		if !strings.HasPrefix(parsed.url, "https://github.com/leunghope/nectarpush/releases/tag/") {
			t.Fatalf("url = %q", parsed.url)
		}
	})

	t.Run("parseTag rejects non-objects and empty tags [go]", func(t *testing.T) {
		for _, input := range []any{nil, "text", []any{}, map[string]any{}, map[string]any{"name": ""}} {
			if parsed := parseTag(input); parsed != nil {
				t.Fatalf("parseTag(%v) = %+v, want nil", input, parsed)
			}
		}
	})
}

// TestNewConfigNormalization pins the version normalization shared with
// common/app-version.ts.
func TestNewConfigNormalization(t *testing.T) {
	t.Run("strips the v prefix, trims and falls back to 0.2.0 [go]", func(t *testing.T) {
		cases := map[string]string{
			"v1.2.3": "1.2.3",
			" V9.9 ": "9.9",
			"":       defaultVersion,
			"   ":    defaultVersion,
		}
		for input, want := range cases {
			if got := New(Config{CurrentVersion: input}).cfg.CurrentVersion; got != want {
				t.Fatalf("CurrentVersion(%q) = %q, want %q", input, got, want)
			}
		}
	})

	t.Run("defaults the endpoints to the GitHub API [go]", func(t *testing.T) {
		service := New(Config{})
		if service.cfg.ReleaseURL != releasesURL {
			t.Fatalf("ReleaseURL = %q", service.cfg.ReleaseURL)
		}
		if service.cfg.TagsURL != tagsURL {
			t.Fatalf("TagsURL = %q", service.cfg.TagsURL)
		}
		if service.cfg.TagsFallback {
			t.Fatal("TagsFallback = true, want false unless the handler enables it")
		}
	})
}
