package realtime

import (
	"log/slog"
	"sync"
	"time"
)

// Defaults mirroring the Node process:
//
//	SSE heartbeat 25s            (main.ts:131-134, sse-hub.ts:5)
//	WS ping 56s / pong 60s       (ws-server.ts:15-16)
const (
	// DefaultHeartbeatInterval is the SSE comment heartbeat cadence
	// (setInterval(sseHeartbeat, 25_000) in apps/api/src/main.ts:131).
	DefaultHeartbeatInterval = 25 * time.Second
	// DefaultSSEBuffer is the per-subscriber frame queue. The Node write is a
	// synchronous socket write, so a slow console never blocks the broadcaster
	// (sse-hub.ts:34-44); Go's net/http write can block, so each subscriber gets
	// a bounded queue and a subscriber that cannot keep up is dropped, which is
	// the moral equivalent of the Node write throwing and the client being
	// deleted at sse-hub.ts:38-42.
	DefaultSSEBuffer = 256
)

// Hub is the Go counterpart of the two Node singletons: the SSE client set
// (sse-hub.ts:19) and the /ws/client connection map (client-hub.ts:12).
// A single instance is bound to the process (see Default), matching the
// module-level state Node keeps for the lifetime of the process.
//
// Concurrency: one mutex guards both registries. No lock is held while waiting
// on a client; WebSocket writes happen after the map lookup, and SSE delivery
// is a non-blocking channel send. Handlers and broadcasters may call any method
// concurrently.
type Hub struct {
	mu sync.Mutex
	// sse groups subscribers by userId, which is how the Node hub filters
	// user-scoped broadcasts (sse-hub.ts:36-37). The inner map is a set.
	sse map[int64]map[*sseClient]struct{}
	// ws is keyed by ClientKey(userID, channelName) like client-hub.ts:12.
	ws map[string]*wsClient

	heartbeatInterval time.Duration
	sseBuffer         int
	heartbeatOnce     sync.Once
}

// NewHub returns an empty hub with the production defaults.
func NewHub() *Hub {
	return newHub(DefaultHeartbeatInterval, DefaultSSEBuffer)
}

func newHub(heartbeatInterval time.Duration, sseBuffer int) *Hub {
	if sseBuffer < 0 {
		sseBuffer = 0
	}
	return &Hub{
		sse:               make(map[int64]map[*sseClient]struct{}),
		ws:                make(map[string]*wsClient),
		heartbeatInterval: heartbeatInterval,
		sseBuffer:         sseBuffer,
	}
}

// defaultHub is the process-wide hub. It replaces the module-level `clients`
// set of sse-hub.ts:19 and `connections` map of client-hub.ts:12: every HTTP
// handler and every stage-3 delivery goroutine must share it, otherwise a push
// would not reach the console subscribed through another handler instance.
var defaultHub = NewHub()

// Default returns the process-wide hub.
func Default() *Hub { return defaultHub }

// ---------------------------------------------------------------------------
// SSE registry
// ---------------------------------------------------------------------------

func (h *Hub) subscribeSSE(userID int64) *sseClient {
	c := &sseClient{
		userID: userID,
		out:    make(chan []byte, h.sseBuffer),
		done:   make(chan struct{}),
	}
	h.mu.Lock()
	clients := h.sse[userID]
	if clients == nil {
		clients = make(map[*sseClient]struct{})
		h.sse[userID] = clients
	}
	clients[c] = struct{}{}
	h.mu.Unlock()
	return c
}

// unsubscribeSSE removes c and wakes its writer loop. It is idempotent: a
// subscriber dropped by broadcast() may also reach this through its deferred
// cleanup.
func (h *Hub) unsubscribeSSE(c *sseClient) {
	h.mu.Lock()
	if clients := h.sse[c.userID]; clients != nil {
		delete(clients, c)
		if len(clients) == 0 {
			delete(h.sse, c.userID)
		}
	}
	h.mu.Unlock()
	c.stop()
}

// SSEClientCount mirrors sseClientCount() (sse-hub.ts:56-58).
func (h *Hub) SSEClientCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, clients := range h.sse {
		n += len(clients)
	}
	return n
}

// SSEClientCountFor reports how many consoles are subscribed for one user.
// Used by tests and by the stage-3 delivery assertions.
func (h *Hub) SSEClientCountFor(userID int64) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.sse[userID])
}

// Broadcast fans an event out to every subscriber, matching
// sseBroadcast(event) with no target user (sse-hub.ts:34-44). Delivery is
// non-blocking: a subscriber whose queue is full is disconnected instead of
// stalling the caller (see DefaultSSEBuffer).
func (h *Hub) Broadcast(event string, data any) {
	h.broadcast(event, data, nil)
}

// BroadcastTo fans an event out to one user's consoles, matching
// sseBroadcast(event, targetUserId) (sse-hub.ts:34-44). The stage-3 delivery
// service uses this so message.created/delivery.updated never leak across
// users.
func (h *Hub) BroadcastTo(userID int64, event string, data any) {
	h.broadcast(event, data, &userID)
}

func (h *Hub) broadcast(event string, data any, target *int64) {
	frame, err := sseFrame(event, data)
	if err != nil {
		// JSON.stringify would throw in Node and the event would be lost; log
		// instead of panicking the delivery goroutine.
		slog.Error("realtime: drop SSE event that cannot be encoded", "event", event, "error", err)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for userID, clients := range h.sse {
		if target != nil && userID != *target {
			continue
		}
		for c := range clients {
			select {
			case c.out <- frame:
			default:
				delete(clients, c)
				c.stop()
			}
		}
		if len(clients) == 0 {
			delete(h.sse, userID)
		}
	}
}

// Heartbeat writes the ": heartbeat" comment to every subscriber, mirroring
// sseHeartbeat() (sse-hub.ts:46-54).
func (h *Hub) Heartbeat() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for userID, clients := range h.sse {
		for c := range clients {
			select {
			case c.out <- sseHeartbeatFrame:
			default:
				delete(clients, c)
				c.stop()
			}
		}
		if len(clients) == 0 {
			delete(h.sse, userID)
		}
	}
}

// ensureHeartbeat starts the process-wide 25s heartbeat on first subscribe.
// Node starts it in main.ts:131; starting it lazily here keeps the hub usable
// in tests and in processes that never open an SSE stream.
func (h *Hub) ensureHeartbeat() {
	h.heartbeatOnce.Do(func() {
		interval := h.heartbeatInterval
		if interval <= 0 {
			return
		}
		go func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for range ticker.C {
				h.Heartbeat()
			}
		}()
	})
}

// ---------------------------------------------------------------------------
// WebSocket registry
// ---------------------------------------------------------------------------

// registerWS installs c under its key and returns the connection it replaced,
// if any. The caller must evict the returned client: registerClient()
// (client-hub.ts:18-34) sends the offline frame and closes the old socket
// after installing the new entry, so the replacement cannot deadlock on the
// old connection's write.
func (h *Hub) registerWS(c *wsClient) *wsClient {
	h.mu.Lock()
	defer h.mu.Unlock()
	prev := h.ws[c.key]
	h.ws[c.key] = c
	return prev
}

// dropWS removes c only if it is still the registered connection for its key.
// This is the owner-aware dropClient(key, socket) of client-hub.ts:41-44: an
// evicted socket's cleanup must not delete the newer connection stored under
// the same key.
func (h *Hub) dropWS(c *wsClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ws[c.key] == c {
		delete(h.ws, c.key)
	}
}

// isCurrentWS reports whether c is still the live connection for its key,
// matching isCurrentClient() (client-hub.ts:76-78). The pong watchdog uses it
// to stop housekeeping on an evicted socket without touching the new entry.
func (h *Hub) isCurrentWS(c *wsClient) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ws[c.key] == c
}

// IsClientConnected mirrors isClientConnected() (client-hub.ts:46-49): a
// connection exists for the key and its socket is open.
func (h *Hub) IsClientConnected(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.ws[key]
	return c != nil && c.isOpen()
}

// ListClientKeys mirrors listClientKeys() (client-hub.ts:69-73): the keys of
// every open connection. Node preserves Map insertion order; Go map order is
// random, so the result is sorted by key to stay deterministic for callers and
// tests. No current caller depends on ordering.
func (h *Hub) ListClientKeys() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	keys := make([]string, 0, len(h.ws))
	for key, c := range h.ws {
		if c.isOpen() {
			keys = append(keys, key)
		}
	}
	sortStrings(keys)
	return keys
}

// PushToClient mirrors pushToClient(key, msg, htmlContent)
// (client-hub.ts:52-67): it returns false when no open connection exists, and
// true once the message frame was handed to the socket. htmlContent is the
// channel-rendered HTML; the client adapter passes "" (client.adapter.ts:24).
func (h *Hub) PushToClient(key string, msg PushMessage, htmlContent string) bool {
	h.mu.Lock()
	c := h.ws[key]
	h.mu.Unlock()
	if c == nil || !c.isOpen() {
		return false
	}
	if err := c.writeFrame(newMessageFrame(msg, htmlContent)); err != nil {
		// Node's ws.send() would throw and surface to the channel adapter as a
		// delivery failure; the connection stays registered until its close
		// event runs, which is what our read loop does asynchronously.
		slog.Warn("realtime: push to client failed", "key", key, "error", err)
		return false
	}
	return true
}

// sortStrings is a tiny insertion sort so the package avoids importing sort
// only for ListClientKeys. Lists are short (one entry per live console).
func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
