package oauth

import (
	"sync"
	"time"
)

// StatePayload mirrors AuthService's OAuthStatePayload: the authorize step
// parks the intent here and the callback consumes it exactly once.
type StatePayload struct {
	ExpiresAt int64 // Unix milliseconds
	Mode      string
	UserID    int64
}

// StateStore is the in-memory, single-use `state` map
// (apps/api/src/modules/auth/auth.service.ts:34). It is process-local on
// purpose: Node uses a plain Map too, so a second replica would not share it.
type StateStore struct {
	mu        sync.Mutex
	items     map[string]StatePayload
	nextSweep time.Time
	now       func() time.Time
}

// NewStateStore builds an empty store using the wall clock.
func NewStateStore() *StateStore {
	return &StateStore{items: make(map[string]StatePayload), now: time.Now}
}

// WithClock overrides the clock (tests).
func (s *StateStore) WithClock(now func() time.Time) *StateStore {
	clone := NewStateStore()
	clone.now = now
	if s != nil {
		s.mu.Lock()
		for key, payload := range s.items {
			clone.items[key] = payload
		}
		s.mu.Unlock()
	}
	return clone
}

// Put records a pending state.
func (s *StateStore) Put(state string, payload StatePayload) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if !now.Before(s.nextSweep) {
		for key, item := range s.items {
			if item.ExpiresAt <= now.UnixMilli() {
				delete(s.items, key)
			}
		}
		s.nextSweep = now.Add(time.Minute)
	}
	s.items[state] = payload
}

// Consume mirrors AuthService.consumeState: get, delete (single use) and null
// once expired. Writes also periodically sweep unclaimed states.
func (s *StateStore) Consume(state string) (StatePayload, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	payload, ok := s.items[state]
	if !ok {
		return StatePayload{}, false
	}
	delete(s.items, state)
	if payload.ExpiresAt <= s.now().UnixMilli() {
		return StatePayload{}, false
	}
	return payload, true
}

// Len reports how many states are pending (tests, diagnostics).
func (s *StateStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.items)
}

// defaultStates is the process-wide store used by every Service built with
// New — the handlers construct a Service per request, so the state map must
// outlive a single handler call.
var defaultStates = NewStateStore()
