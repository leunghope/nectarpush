package realtime

import (
	"context"
	"log/slog"
	stdhttp "net/http"
	"sync"
	"time"
)

// sseWriteTimeout bounds a single write to one console. Node's res.raw.write()
// is asynchronous so a stalled browser never blocks the broadcaster; Go's
// ResponseWriter can block, and a blocked writer would keep the subscriber (and
// its goroutine) alive until the client goes away. A write that exceeds this
// deadline fails, which removes the subscriber exactly like a throwing Node
// write (sse-hub.ts:38-42). It is a safety valve, not part of the wire format.
const sseWriteTimeout = 10 * time.Second

// sseClient is the Go counterpart of the Node Client type in sse-hub.ts:14-17.
// Frames are queued instead of written inline so sseBroadcast never blocks on
// one slow console; ServeSSE owns the actual socket writes.
type sseClient struct {
	userID int64
	out    chan []byte
	// done is closed when the subscriber is removed (client disconnect or the
	// broadcaster dropping a slow consumer) and wakes the writer loop.
	done chan struct{}
	once sync.Once
}

// stop wakes the writer loop. Idempotent: hub.broadcast and the handler's
// deferred unsubscribe can both call it.
func (c *sseClient) stop() {
	c.once.Do(func() { close(c.done) })
}

// ServeSSE streams GET /api/events for one authenticated user. It reproduces
// EventsController.events() (events.controller.ts:8-31) and the frame format of
// sse-hub.ts:19-58:
//
//   - response headers are the four Node sets at events.controller.ts:19-24;
//   - the first two frames are "retry: 5000" and "event: connected\ndata: {}";
//   - every later frame is "event: <name>\ndata: <json>";
//   - a ": heartbeat" comment is written every 25s;
//   - the subscription is removed when the request context ends, which is the
//     Go signal for res.raw.on('close') (events.controller.ts:29-30);
//   - messages are grouped by userId: Node's sseBroadcast filters per user
//     (sse-hub.ts:36-37).
//
// ctx must be the request context; its cancellation is what terminates the
// stream. The caller is responsible for authenticating userID first.
func (h *Hub) ServeSSE(ctx context.Context, w stdhttp.ResponseWriter, userID int64) error {
	// events.controller.ts:18 disables the socket timeout. Go's server has no
	// write timeout configured (cmd/np/main.go:59-63 only sets
	// ReadHeaderTimeout), so clearing a possible deadline is defensive: the
	// ResponseController is a no-op for writers that do not support it.
	rc := stdhttp.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	header := w.Header()
	// Header names/values transcribed from events.controller.ts:19-24.
	header.Set("Content-Type", "text/event-stream; charset=utf-8")
	header.Set("Cache-Control", "no-cache, no-transform")
	header.Set("Connection", "keep-alive")
	header.Set("X-Accel-Buffering", "no")
	w.WriteHeader(stdhttp.StatusOK)

	// Same order as the Node handler: writeHead() first, then sseSubscribe()
	// adds the client and writes the initial frames (sse-hub.ts:23-28).
	c := h.subscribeSSE(userID)
	defer h.unsubscribeSSE(c)
	h.ensureHeartbeat()

	if err := writeSSEChunk(w, rc, sseRetryFrame); err != nil {
		return err
	}
	if err := writeSSEChunk(w, rc, sseConnectedFrame); err != nil {
		return err
	}

	for {
		select {
		case <-ctx.Done():
			// Client closed the tab / proxy dropped the connection; the
			// deferred unsubscribe performs the res.raw.on('close') cleanup.
			return nil
		case <-c.done:
			return nil
		case frame := <-c.out:
			if err := writeSSEChunk(w, rc, frame); err != nil {
				return err
			}
		}
	}
}

// writeSSEChunk writes one already-encoded chunk and flushes it so EventSource
// receives the event immediately. A failed write means the client is gone.
func writeSSEChunk(w stdhttp.ResponseWriter, rc *stdhttp.ResponseController, chunk []byte) error {
	_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	if _, err := w.Write(chunk); err != nil {
		return err
	}
	if err := rc.Flush(); err != nil {
		// Some ResponseWriters (e.g. a middleware recorder) do not implement
		// Flusher. The bytes are still queued, so this is not fatal.
		slog.Debug("realtime: SSE flush unsupported", "error", err)
	}
	return nil
}
