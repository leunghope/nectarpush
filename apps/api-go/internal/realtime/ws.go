package realtime

import (
	"context"
	"errors"
	"log/slog"
	stdhttp "net/http"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// WebSocket keepalive and close parameters, transcribed from
// apps/api/src/realtime/ws-server.ts:15-16 and client-hub.ts:29.
const (
	// DefaultPingInterval is PING_INTERVAL_MS = 56_000 (ws-server.ts:15).
	DefaultPingInterval = 56 * time.Second
	// DefaultPongTimeout is PONG_TIMEOUT_MS = 60_000 (ws-server.ts:16): the
	// watchdog cadence, and therefore roughly the longest a dead peer can go
	// without being terminated.
	DefaultPongTimeout = 60 * time.Second
	// wsWriteTimeout bounds one frame write. Node's ws.send() buffers into the
	// kernel and returns immediately; a bounded wait keeps a wedged peer from
	// blocking the eviction of its own connection forever.
	wsWriteTimeout = 5 * time.Second
	// evictionCloseReason is the close reason Node passes to the evicted old
	// socket (client-hub.ts:29).
	evictionCloseReason = "evicted by newer connection"
)

// WebSocket close codes used by ws-server.ts:4401/4403 for handshake
// rejections and 4000 for "replaced by a newer connection"
// (ws-server.ts:51-84, client-hub.ts:29). 4000-4999 is the application range;
// the reason strings are part of the observable contract.
const (
	closeCodeMissingParams websocket.StatusCode = 4401
	closeCodeUserNotFound  websocket.StatusCode = 4401
	closeCodeChannelDenied websocket.StatusCode = 4403
	closeCodeEvicted       websocket.StatusCode = 4000
)

// WSAuthError is a handshake rejection that must reach the client as a
// WebSocket close frame carrying the Node code and Chinese message
// (ws-server.ts:51-84). Implementations of ClientAuthenticator return it for
// the four documented rejection paths; any other error is an internal failure.
type WSAuthError struct {
	Code    websocket.StatusCode
	Message string
}

// Error implements error for logging.
func (e *WSAuthError) Error() string {
	if e == nil {
		return ""
	}
	return "ws auth rejected: " + e.Message
}

// ClientAuthenticator resolves a /ws/client handshake to the user that owns the
// client-type channel. username, channelName and secret are the three query
// parameters documented at ws-server.ts:22-27.
//
// Authentication happens after the upgrade, like Node's handleConnection
// (ws-server.ts:34-84), so a rejection is a close frame, not an HTTP status.
type ClientAuthenticator interface {
	Authenticate(ctx context.Context, username, channelName, secret string) (userID int64, err error)
}

// WSOptions configures the /ws/client handler. The zero value means: reject
// every handshake (no authenticator) and use the Node keepalive timing.
type WSOptions struct {
	// Authenticator resolves the handshake credentials. Required in production;
	// nil rejects with the "user not found" close frame.
	Authenticator ClientAuthenticator
	// PingInterval overrides DefaultPingInterval (tests use short values).
	PingInterval time.Duration
	// PongTimeout overrides DefaultPongTimeout (tests use short values).
	PongTimeout time.Duration
}

func (o WSOptions) normalized() WSOptions {
	if o.PingInterval <= 0 {
		o.PingInterval = DefaultPingInterval
	}
	if o.PongTimeout <= 0 {
		o.PongTimeout = DefaultPongTimeout
	}
	return o
}

// wsClient is the Go counterpart of the Node ClientEntry
// (client-hub.ts:7-10): the socket plus the liveness flag the watchdog reads.
// The map itself lives in Hub so both registries share one lock.
type wsClient struct {
	key         string
	userID      int64
	channelName string
	conn        *websocket.Conn
	// alive mirrors ClientEntry.alive (client-hub.ts:9): set to false when a
	// ping goes out (ws-server.ts:105) and back to true when the pong arrives
	// (ws-server.ts:97).
	alive *atomic.Bool
	// closed mirrors readyState !== OPEN: it turns false as soon as this
	// handler stops owning the connection. It is independent from the
	// registration map so an evicted-but-not-yet-reaped socket is not reported
	// as connected.
	closed atomic.Bool
}

func (c *wsClient) isOpen() bool { return !c.closed.Load() }

// writeFrame serialises v like JSON.stringify and sends it as one text frame.
func (c *wsClient) writeFrame(v any) error {
	payload, err := marshalJSON(v)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), wsWriteTimeout)
	defer cancel()
	return c.conn.Write(ctx, websocket.MessageText, payload)
}

// evict implements the replacement half of registerClient
// (client-hub.ts:24-32): the offline frame goes out first, then the socket is
// closed with code 4000 and reason "evicted by newer connection".
//
// Node performs both calls synchronously but they only enqueue on the socket;
// here the close handshake can wait, so the new connection runs the eviction in
// a goroutine and never delays its own welcome frame.
func (c *wsClient) evict() {
	_ = c.writeFrame(offlineFrame{Type: FrameTypeOffline, Message: OfflineMessage})
	_ = c.conn.Close(closeCodeEvicted, evictionCloseReason)
}

// ServeWS handles one bare /ws/client upgrade. It reproduces
// apps/api/src/realtime/ws-server.ts:28-144:
//
//   - only the upgrade is handled here; the path check happens in the router;
//   - query parameters: username, channel, secret (ws-server.ts:46-49);
//   - the handshake is accepted first and rejected with an application close
//     frame afterwards (ws-server.ts:34-84), so the browser sees 4401/4403;
//   - a successful handshake registers the connection, evicting any older
//     connection for the same ClientKey (client-hub.ts:18-34), and sends the
//     welcome frame (ws-server.ts:89-95);
//   - a ping every 56s clears the alive flag, and a watchdog every 60s
//     terminates the connection when no pong arrived and stops housekeeping
//     when a newer connection replaced this one (ws-server.ts:101-133).
func (h *Hub) ServeWS(w stdhttp.ResponseWriter, r *stdhttp.Request, opts WSOptions) {
	opts = opts.normalized()
	query := r.URL.Query()
	username := query.Get("username")
	channelName := query.Get("channel")
	secret := query.Get("secret")

	// alive is installed before Accept so the pong callback can be wired into
	// the handshake: coder/websocket invokes OnPongReceived from its reader.
	alive := new(atomic.Bool)
	alive.Store(true)

	// Node's WebSocketServer({noServer:true}) performs no Origin check
	// (ws-server.ts:29); coder/websocket rejects cross-origin handshakes by
	// default, so the check must be disabled to keep the endpoint usable from a
	// browser on another host — the same exposure Node already has.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
		OnPongReceived:     func(context.Context, []byte) { alive.Store(true) },
	})
	if err != nil {
		// Includes non-upgrade requests and protocol errors; Accept has already
		// written the HTTP error response.
		slog.Debug("realtime: websocket accept failed", "error", err)
		return
	}

	reject := func(code websocket.StatusCode, message string) {
		// ws-server.ts:51-55: best effort, the socket may already be gone.
		_ = conn.Close(code, message)
	}

	// ws-server.ts:57-59.
	if username == "" || channelName == "" {
		reject(closeCodeMissingParams, MsgMissingParams)
		return
	}
	// ws-server.ts:61-84, including the "decrypt() returns null" path of
	// crypto.ts:36-53 (no stored secret -> 连接密钥错误).
	if opts.Authenticator == nil {
		reject(closeCodeUserNotFound, MsgUserNotFound)
		return
	}
	userID, authErr := opts.Authenticator.Authenticate(r.Context(), username, channelName, secret)
	if authErr != nil {
		var denied *WSAuthError
		if errors.As(authErr, &denied) && denied != nil {
			reject(denied.Code, denied.Message)
			return
		}
		// Node would surface a Prisma failure as an unhandled exception and
		// leave the socket dangling; answering 1011 is the controlled version
		// of the same outcome.
		slog.Error("realtime: websocket authentication failed", "error", authErr)
		reject(websocket.StatusInternalError, "服务器内部错误")
		return
	}

	// Handler-scoped context: canceling it stops the CloseRead goroutine and
	// any in-flight Ping when the handler returns.
	handlerCtx, cancelHandler := context.WithCancel(context.Background())
	defer cancelHandler()
	// CloseRead owns the read side for the whole connection: it answers
	// ping/pong/close frames (required for conn.Ping to work) and yields a
	// context that is canceled once the peer closes the socket.
	readCtx := conn.CloseRead(handlerCtx)

	c := &wsClient{
		key:         ClientKey(userID, channelName),
		userID:      userID,
		channelName: channelName,
		conn:        conn,
		alive:       alive,
	}
	// registerWS installs the new connection and returns the previous one
	// (client-hub.ts:18-34). The eviction runs concurrently so the new client's
	// welcome is not delayed by the old socket's close handshake.
	if prev := h.registerWS(c); prev != nil {
		go prev.evict()
	}

	// ws-server.ts:89-95: welcome before the keepalive machinery starts.
	if err := c.writeFrame(welcomeFrame{
		Type:    FrameTypeWelcome,
		Message: WelcomeMessage,
		Channel: channelName,
	}); err != nil {
		h.dropWS(c)
		c.closed.Store(true)
		_ = conn.CloseNow()
		return
	}

	// Cleanup mirrors ws-server.ts:135-140: owner-aware drop plus stopping the
	// timers (the deferred ticker stops) and releasing the socket.
	defer func() {
		h.dropWS(c)
		c.closed.Store(true)
		_ = conn.CloseNow()
	}()

	pingTicker := time.NewTicker(opts.PingInterval)
	defer pingTicker.Stop()
	watchdog := time.NewTicker(opts.PongTimeout)
	defer watchdog.Stop()

	for {
		select {
		case <-readCtx.Done():
			// Peer closed, protocol error, or a replacement connection closed
			// this socket through evict().
			return
		case <-pingTicker.C:
			// ws-server.ts:104-113: mark not-alive, then send a ping. Ping waits
			// for the pong, so it runs in its own goroutine; the wait is bounded
			// by the watchdog cadence and by readCtx ending.
			c.alive.Store(false)
			go func() {
				pingCtx, cancel := context.WithTimeout(readCtx, opts.PongTimeout)
				defer cancel()
				_ = conn.Ping(pingCtx)
			}()
		case <-watchdog.C:
			// ws-server.ts:117-133.
			if !h.isCurrentWS(c) {
				// A newer connection replaced this one: stop this socket's
				// housekeeping without touching the live map entry.
				return
			}
			if !c.alive.Load() {
				// No pong since the last ping: terminate and let the deferred
				// cleanup drop the entry.
				return
			}
		}
	}
}

// WSHandler adapts ServeWS to net/http so the router can mount it directly on
// the bare /ws/client path.
func (h *Hub) WSHandler(opts WSOptions) stdhttp.Handler {
	return stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		h.ServeWS(w, r, opts)
	})
}
