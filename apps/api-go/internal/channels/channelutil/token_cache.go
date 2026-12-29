package channelutil

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"sync"
	"time"
)

// This file mirrors apps/api/src/channels/token-cache.ts (TD-04: it used to be
// duplicated verbatim in corp_app and lark_app). The Node module keeps a single
// process-wide Map, so adapters share one TokenCache instance; tests inject a
// fresh cache so cases cannot pollute each other, which the Node module can only
// do via clearTokenCache().

// cacheEntry mirrors { token, expiresAt }.
type cacheEntry struct {
	token        string
	expiresAt    time.Time
	neverExpires bool // expiresAt is NaN in Node: `Date.now() >= NaN` is always false
}

// TokenCache is a mutex-guarded map with lazy expiry, like the Node Map.
type TokenCache struct {
	mu        sync.Mutex
	entries   map[string]cacheEntry
	nextSweep time.Time
}

// NewTokenCache returns an empty cache.
func NewTokenCache() *TokenCache {
	return &TokenCache{entries: make(map[string]cacheEntry)}
}

// CacheKey mirrors cacheKey(type, appId, secret):
//
//	`${type}${appId}:${sha256(secret).hex.slice(0, 16)}`
//
// Note there is no separator between type and appId (the Node code has none).
// Hashes with a leading zero nibble matter: hex encoding must keep them, and
// slice(0,16) takes 16 *characters*, so the digest is encoded before slicing.
func CacheKey(channelType, appID, secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return channelType + appID + ":" + hex.EncodeToString(digest[:])[:16]
}

// Get mirrors getCachedToken(key): miss or expired -> false (expired entries are
// deleted on read); otherwise the cached token.
func (c *TokenCache) Get(key string, now time.Time) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return "", false
	}
	// `if (Date.now() >= entry.expiresAt)`: expired at and after expiresAt.
	if !entry.neverExpires && !now.Before(entry.expiresAt) {
		delete(c.entries, key)
		return "", false
	}
	return entry.token, true
}

// Put mirrors putToken(key, token, expiresInSec):
//
//	ttl = Math.max(60, Math.floor(expiresInSec) - 300)
//	expiresAt = Date.now() + ttl * 1000
//
// A NaN ttl makes expiresAt NaN in Node, and `Date.now() >= NaN` is false, so
// such an entry never expires; that behaviour is kept rather than "fixed".
func (c *TokenCache) Put(key, token string, expiresIn float64, now time.Time) {
	ttl := math.Max(60, math.Floor(expiresIn)-300)
	entry := cacheEntry{token: token}
	switch {
	case math.IsNaN(ttl), math.IsInf(ttl, +1):
		entry.neverExpires = true
	default:
		entry.expiresAt = now.Add(time.Duration(ttl * float64(time.Second)))
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if !now.Before(c.nextSweep) {
		for k, item := range c.entries {
			if !item.neverExpires && !now.Before(item.expiresAt) {
				delete(c.entries, k)
			}
		}
		c.nextSweep = now.Add(time.Minute)
	}
	c.entries[key] = entry
}

// Invalidate mirrors invalidateToken(key).
func (c *TokenCache) Invalidate(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, key)
}
