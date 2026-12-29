package realtime

// End-to-end SSE tests over a real http.Server (httptest), covering the frame
// format, the response headers and the disconnect cleanup.

import (
	"bufio"
	"context"
	stdhttp "net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newSSETestServer serves GET /api/events for the given user through a hub with
// the heartbeat timer disabled (the 25s cadence is asserted separately and via
// hub.Heartbeat, not by sleeping).
func newSSETestServer(t *testing.T, hub *Hub, userID int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		if err := hub.ServeSSE(r.Context(), w, userID); err != nil {
			// The client went away; the handler has nothing left to write.
			t.Logf("ServeSSE returned: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// readSSEBlock reads one complete event block (lines up to and including the
// blank terminator).
func readSSEBlock(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	var sb strings.Builder
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("reading SSE block: %v (have %q so far)", err, sb.String())
		}
		sb.WriteString(line)
		if line == "\n" {
			return sb.String()
		}
	}
}

func TestSSEServeHeadersAndInitialFrames(t *testing.T) {
	hub := newHub(0, 8)
	srv := newSSETestServer(t, hub, 42)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := stdhttp.NewRequestWithContext(ctx, stdhttp.MethodGet, srv.URL+"/api/events", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := stdhttp.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != stdhttp.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	// events.controller.ts:19-24.
	wantHeaders := map[string]string{
		"Content-Type":      "text/event-stream; charset=utf-8",
		"Cache-Control":     "no-cache, no-transform",
		"Connection":        "keep-alive",
		"X-Accel-Buffering": "no",
	}
	for name, want := range wantHeaders {
		if got := resp.Header.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	reader := bufio.NewReader(resp.Body)
	if frame := readSSEBlock(t, reader); frame != "retry: 5000\n\n" {
		t.Fatalf("first frame = %q, want %q (sse-hub.ts:25)", frame, "retry: 5000\n\n")
	}
	if frame := readSSEBlock(t, reader); frame != "event: connected\ndata: {}\n\n" {
		t.Fatalf("second frame = %q, want %q (sse-hub.ts:26)", frame, "event: connected\ndata: {}\n\n")
	}
}

func TestSSEBroadcastToSubscriber(t *testing.T) {
	hub := newHub(0, 8)
	srv := newSSETestServer(t, hub, 42)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := stdhttp.NewRequestWithContext(ctx, stdhttp.MethodGet, srv.URL+"/api/events", nil)
	resp, err := stdhttp.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	reader := bufio.NewReader(resp.Body)
	// Consuming the initial frames guarantees subscribeSSE already ran
	// (ServeSSE subscribes before writing them).
	readSSEBlock(t, reader)
	readSSEBlock(t, reader)

	title := "hello & <world>"
	hub.BroadcastTo(42, EventMessageCreated, MessageSummary{
		ID:          1,
		UUID:        "u-1",
		Title:       &title,
		ChannelName: "client",
		ChannelType: "client",
		Status:      "success",
		CreatedAt:   "2026-01-02T03:04:05.000Z",
	})

	// Another user's event must not reach this stream.
	hub.BroadcastTo(7, EventMessageCreated, map[string]any{"id": 99})

	frame := readSSEBlock(t, reader)
	want := "event: message.created\ndata: {\"id\":1,\"uuid\":\"u-1\",\"title\":\"hello & <world>\",\"channel_name\":\"client\",\"channel_type\":\"client\",\"to\":null,\"status\":\"success\",\"created_at\":\"2026-01-02T03:04:05.000Z\"}\n\n"
	if frame != want {
		t.Fatalf("event frame\n got: %q\nwant: %q", frame, want)
	}
}

func TestSSEHeartbeatComment(t *testing.T) {
	hub := newHub(0, 8)
	srv := newSSETestServer(t, hub, 42)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := stdhttp.NewRequestWithContext(ctx, stdhttp.MethodGet, srv.URL+"/api/events", nil)
	resp, err := stdhttp.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	reader := bufio.NewReader(resp.Body)
	readSSEBlock(t, reader)
	readSSEBlock(t, reader)

	hub.Heartbeat()
	if frame := readSSEBlock(t, reader); frame != ": heartbeat\n\n" {
		t.Fatalf("heartbeat frame = %q, want %q (sse-hub.ts:49)", frame, ": heartbeat\n\n")
	}
}

func TestSSEDisconnectRemovesSubscriber(t *testing.T) {
	hub := newHub(0, 8)
	srv := newSSETestServer(t, hub, 42)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := stdhttp.NewRequestWithContext(ctx, stdhttp.MethodGet, srv.URL+"/api/events", nil)
	resp, err := stdhttp.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	reader := bufio.NewReader(resp.Body)
	readSSEBlock(t, reader)
	readSSEBlock(t, reader)
	if got := hub.SSEClientCountFor(42); got != 1 {
		t.Fatalf("SSEClientCountFor(42) = %d, want 1 while streaming", got)
	}

	// Closing the body closes the connection, which cancels the request context
	// server-side: the Go equivalent of res.raw.on('close') cleanup
	// (events.controller.ts:29-30).
	_ = resp.Body.Close()
	cancel()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if hub.SSEClientCountFor(42) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("subscriber still registered after disconnect: SSEClientCountFor(42) = %d", hub.SSEClientCountFor(42))
}

func TestSSEMultipleSubscribersPerUser(t *testing.T) {
	// Two tabs of the same user are two independent connections
	// (sse-hub.ts:19 keeps a set, not one connection per user).
	hub := newHub(0, 8)
	srv := newSSETestServer(t, hub, 42)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	bodies := make([]*bufio.Reader, 0, 2)
	closers := make([]func(), 0, 2)
	for i := 0; i < 2; i++ {
		req, _ := stdhttp.NewRequestWithContext(ctx, stdhttp.MethodGet, srv.URL+"/api/events", nil)
		resp, err := stdhttp.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /api/events #%d: %v", i, err)
		}
		closers = append(closers, func() { _ = resp.Body.Close() })
		reader := bufio.NewReader(resp.Body)
		readSSEBlock(t, reader)
		readSSEBlock(t, reader)
		bodies = append(bodies, reader)
	}
	defer func() {
		for _, closeBody := range closers {
			closeBody()
		}
	}()

	if got := hub.SSEClientCountFor(42); got != 2 {
		t.Fatalf("SSEClientCountFor(42) = %d, want 2", got)
	}

	hub.BroadcastTo(42, EventDeliveryUpdated, map[string]any{"id": 3})
	for i, reader := range bodies {
		if frame := readSSEBlock(t, reader); !strings.Contains(frame, "event: delivery.updated") {
			t.Fatalf("subscriber %d frame = %q, want a delivery.updated event", i, frame)
		}
	}
}
