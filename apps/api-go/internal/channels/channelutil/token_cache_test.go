package channelutil

import (
	"math"
	"strings"
	"testing"
	"time"
)

// baseTime is a fixed clock so expiry assertions are exact ("Date.now() + ttl").
// (Moved from corp_app/token_cache_test.go with the implementation — TD-04.)
var baseTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestCacheKeyMatchesNodeFormat(t *testing.T) {
	// CacheKey('corp_app', '1000002', 's3cret') in Node:
	//   `corp_app1000002:${sha256('s3cret').hex.slice(0, 16)}`
	// No separator between type and appId; 16 hex *characters* of the digest.
	// Golden digest computed with node:crypto (1ec1c26b50d5d3c5).
	if got, want := CacheKey("corp_app", "1000002", "s3cret"), "corp_app1000002:1ec1c26b50d5d3c5"; got != want {
		t.Fatalf("CacheKey() = %q, want %q", got, want)
	}
	// The plaintext secret must never appear in the key (memory-dump safety).
	if strings.Contains(CacheKey("corp_app", "1000002", "s3cret"), "s3cret") {
		t.Fatal("CacheKey() leaks the plaintext secret")
	}
}

func TestCachePutGetUsesEarlyExpiry(t *testing.T) {
	cache := NewTokenCache()
	key := CacheKey("corp_app", "1000002", "s3cret")
	// ttl = max(60, floor(7200) - 300) = 6900s.
	cache.Put(key, "TOKEN", 7200, baseTime)

	if token, ok := cache.Get(key, baseTime); !ok || token != "TOKEN" {
		t.Fatalf("Get() = (%q, %v), want (\"TOKEN\", true) immediately after Put", token, ok)
	}
	// One second before the ttl elapses the token is still valid.
	if token, ok := cache.Get(key, baseTime.Add(6899*time.Second)); !ok || token != "TOKEN" {
		t.Fatalf("Get() = (%q, %v), want the token 1s before expiry", token, ok)
	}
	// `Date.now() >= expiresAt`: at exactly expiresAt the entry is expired.
	if token, ok := cache.Get(key, baseTime.Add(6900*time.Second)); ok || token != "" {
		t.Fatalf("Get() = (%q, %v), want a miss at expiresAt", token, ok)
	}
	// The expired entry is deleted on read, not merely reported as a miss.
	if _, ok := cache.Get(key, baseTime); ok {
		t.Fatal("expired entry still present after a read")
	}
}

func TestCacheTTLFloorOf60Seconds(t *testing.T) {
	cases := []struct {
		name      string
		expiresIn float64
	}{
		{"short lifetime clamps to 60s", 100},   // 100 - 300 < 0
		{"zero lifetime clamps to 60s", 0},      // 0 - 300 < 0
		{"negative lifetime clamps to 60s", -5}, // -5 - 300 < 0
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			cache := NewTokenCache()
			key := "k"
			cache.Put(key, "TOKEN", testCase.expiresIn, baseTime)
			if _, ok := cache.Get(key, baseTime.Add(59*time.Second)); !ok {
				t.Fatal("Get() missed 1s before the 60s floor")
			}
			if _, ok := cache.Get(key, baseTime.Add(60*time.Second)); ok {
				t.Fatal("Get() hit at the 60s floor, want expiry")
			}
		})
	}
}

func TestCacheNaNLifetimeNeverExpires(t *testing.T) {
	// Node: ttl = max(60, NaN - 300) = NaN; expiresAt = NaN; `Date.now() >= NaN`
	// is false, so a NaN lifetime pins the token forever. The JS-side value comes
	// from `parseInt("abc")`; here math.NaN() stands in for it, because jsNumber
	// lives in the corp_app package (it used to be asserted from this test when
	// both shared a package).
	cache := NewTokenCache()
	cache.Put("k", "TOKEN", math.NaN(), baseTime)
	if token, ok := cache.Get("k", baseTime.Add(10*365*24*time.Hour)); !ok || token != "TOKEN" {
		t.Fatalf("Get() = (%q, %v), want the token to never expire", token, ok)
	}
}

func TestCacheInvalidate(t *testing.T) {
	cache := NewTokenCache()
	cache.Put("k", "TOKEN", 7200, baseTime)
	cache.Invalidate("k")
	if _, ok := cache.Get("k", baseTime); ok {
		t.Fatal("Get() hit after Invalidate")
	}
	// Invalidating an absent key is a no-op.
	cache.Invalidate("missing")
}

func TestCacheEntriesAreIndependentPerKey(t *testing.T) {
	cache := NewTokenCache()
	first := CacheKey("corp_app", "1000002", "s3cret")
	second := CacheKey("corp_app", "1000002", "other")
	cache.Put(first, "A", 7200, baseTime)
	cache.Invalidate(first)
	if _, ok := cache.Get(second, baseTime); ok {
		t.Fatal("invalidating one key removed another")
	}
}

func TestSweepUnusedTokens(t *testing.T) {
	c := NewTokenCache()
	c.Put("expire", "old", 60, baseTime)
	c.Put("active", "current", 3600, baseTime)
	c.Put("new", "next", 60, baseTime.Add(time.Minute))
	if _, ok := c.entries["expire"]; ok || len(c.entries) != 2 {
		t.Fatal("unexpected cache after sweep")
	}
}
