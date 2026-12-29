// Access-token cache for the 微信测试号 adapter.
//
// Node counterpart: apps/api/src/channels/token-cache.ts, the module-level cache
// shared by test / corp_app / lark_app. Go has no equivalent shared package yet
// and stage 4's write scope is per channel package, so the cache lives here for
// now; the algorithm is copied exactly:
//
//	cacheKey(type, appId, secret) = type + appId + ':' + sha256(secret).hex.slice(0, 16)
//	getCachedToken(key)           -> token when Date.now() < expiresAt, else drop
//	putToken(key, token, expiresIn) -> expiresAt = now + max(60, floor(expiresIn) - 300)s
//	invalidateToken(key)          -> drop (used by the 40001/40014/42001 retry)
//
// A later stage can lift this file into internal/channels/tokencache and have
// all three adapters share it; nothing here is test-specific except
// clearTokenCache, which exists so tests do not leak tokens into each other.
package test

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

// now is a package variable so tests can advance the clock instead of sleeping
// for the 60s floor. Production never assigns it.
var now = time.Now

var (
	tokenMu sync.Mutex
	tokens  = make(map[string]tokenEntry)
)

type tokenEntry struct {
	token     string
	expiresAt time.Time
}

// cacheKey mirrors token-cache.ts cacheKey. The key intentionally has no
// separator between the channel type and the app id (Node concatenates them
// directly), and the secret is reduced to the first 16 hex characters of its
// SHA-256 so the raw secret never sits in the cache key.
func cacheKey(channelType, appID, secret string) string {
	sum := sha256.Sum256([]byte(secret))
	digest := hex.EncodeToString(sum[:])
	return channelType + appID + ":" + digest[:16]
}

// getCachedToken returns "" when the entry is missing or expired; an expired
// entry is dropped on the way out (token-cache.ts).
func getCachedToken(key string) string {
	tokenMu.Lock()
	defer tokenMu.Unlock()
	entry, ok := tokens[key]
	if !ok {
		return ""
	}
	if !now().Before(entry.expiresAt) {
		delete(tokens, key)
		return ""
	}
	return entry.token
}

// putToken stores a token with the Node TTL: expiresIn - 300s, floored at 60s.
func putToken(key, token string, expiresIn float64) {
	expiresAt := now().Add(tokenCacheTTL(expiresIn))
	tokenMu.Lock()
	defer tokenMu.Unlock()
	tokens[key] = tokenEntry{token: token, expiresAt: expiresAt}
}

// invalidateToken drops one entry after an upstream invalid-token answer.
func invalidateToken(key string) {
	tokenMu.Lock()
	defer tokenMu.Unlock()
	delete(tokens, key)
}

// clearTokenCache empties the cache. Only tests call it.
func clearTokenCache() {
	tokenMu.Lock()
	defer tokenMu.Unlock()
	tokens = make(map[string]tokenEntry)
}
