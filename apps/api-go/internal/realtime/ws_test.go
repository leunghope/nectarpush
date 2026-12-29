package realtime

// End-to-end /ws/client tests with a real coder/websocket client: the welcome and
// offline frames, the replacement ("new client kicks the old one") semantics,
// the handshake rejections, and the ping/pong liveness rules.

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeAuthenticator stands in for the database lookup so the transport tests do
// not need SQLite. The real path is covered by auth_test.go.
type fakeAuthenticator struct {
	userID int64
	err    error

	gotUser    string
	gotChannel string
	gotSecret  string
}

func (f *fakeAuthenticator) Authenticate(_ context.Context, username, channelName, secret string) (int64, error) {
	f.gotUser, f.gotChannel, f.gotSecret = username, channelName, secret
	if f.err != nil {
		return 0, f.err
	}
	return f.userID, nil
}

func newWSTestServer(t *testing.T, hub *Hub, auth ClientAuthenticator, ping, pong time.Duration) string {
	t.Helper()
	srv := httptest.NewServer(hub.WSHandler(WSOptions{Authenticator: auth, PingInterval: ping, PongTimeout: pong}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func dialWS(t *testing.T, baseURL, query string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	endpoint := "ws" + strings.TrimPrefix(baseURL, "http") + "/ws/client"
	if query != "" {
		endpoint += "?" + query
	}
	conn, resp, err := websocket.Dial(ctx, endpoint, nil)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial %s: %v (http status %d)", endpoint, err, status)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

func readFrame(t *testing.T, conn *websocket.Conn) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	typ, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("reading frame: %v", err)
	}
	if typ != websocket.MessageText {
		t.Fatalf("frame type = %v, want text", typ)
	}
	return string(data)
}

func TestWSWelcomeFrame(t *testing.T) {
	hub := newHub(0, 4)
	auth := &fakeAuthenticator{userID: 42}
	baseURL := newWSTestServer(t, hub, auth, time.Minute, time.Minute)

	conn := dialWS(t, baseURL, "username=alice&channel=my-chan&secret=s3cret")

	want := `{"type":"welcome","message":"已连接，等待推送","channel":"my-chan"}`
	if got := readFrame(t, conn); got != want {
		t.Fatalf("welcome frame\n got: %s\nwant: %s", got, want)
	}
	// The query parameters must reach the authenticator unchanged
	// (ws-server.ts:46-49).
	if auth.gotUser != "alice" || auth.gotChannel != "my-chan" || auth.gotSecret != "s3cret" {
		t.Fatalf("authenticator received (%q,%q,%q)", auth.gotUser, auth.gotChannel, auth.gotSecret)
	}

	key := ClientKey(42, "my-chan")
	if !hub.IsClientConnected(key) {
		t.Fatalf("IsClientConnected(%q) = false, want true", key)
	}
	if keys := hub.ListClientKeys(); len(keys) != 1 || keys[0] != key {
		t.Fatalf("ListClientKeys() = %v, want [%q]", keys, key)
	}
}

func TestWSSecondClientEvictsFirst(t *testing.T) {
	hub := newHub(0, 4)
	baseURL := newWSTestServer(t, hub, &fakeAuthenticator{userID: 42}, time.Minute, time.Minute)
	query := "username=alice&channel=my-chan&secret=s3cret"

	first := dialWS(t, baseURL, query)
	if got := readFrame(t, first); !strings.Contains(got, `"type":"welcome"`) {
		t.Fatalf("first welcome = %s", got)
	}

	second := dialWS(t, baseURL, query)
	if got := readFrame(t, second); !strings.Contains(got, `"type":"welcome"`) {
		t.Fatalf("second welcome = %s", got)
	}

	// client-hub.ts:26-28: the evicted connection is told first, in the exact
	// Chinese copy the console shows.
	if got, want := readFrame(t, first), `{"type":"offline","message":"已有新客户端连接，本连接将被断开"}`; got != want {
		t.Fatalf("offline frame\n got: %s\nwant: %s", got, want)
	}

	// client-hub.ts:29: then closed with code 4000 and the Node reason.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, err := first.Read(ctx)
	if err == nil {
		t.Fatal("evicted connection is still readable, want a close error")
	}
	if got := websocket.CloseStatus(err); got != closeCodeEvicted {
		t.Fatalf("evicted connection close status = %d, want %d (%v)", got, closeCodeEvicted, err)
	}
	if !strings.Contains(err.Error(), evictionCloseReason) {
		t.Fatalf("close reason = %v, want it to contain %q", err, evictionCloseReason)
	}

	// The evicted socket's cleanup must not remove the new registration
	// (client-hub.ts:41-44 owner-aware drop).
	if !hub.IsClientConnected(ClientKey(42, "my-chan")) {
		t.Fatal("the replacement connection is no longer registered")
	}

	if !hub.PushToClient(ClientKey(42, "my-chan"), PushMessage{Title: "hi", Content: "body"}, "") {
		t.Fatal("PushToClient on the replacement connection = false, want true")
	}
	want := `{"type":"message","title":"hi","description":"","content":"body","html_content":"","url":"","render_mode":"markdown"}`
	if got := readFrame(t, second); got != want {
		t.Fatalf("message frame\n got: %s\nwant: %s", got, want)
	}
}

func TestWSRejectsMissingParams(t *testing.T) {
	hub := newHub(0, 4)
	baseURL := newWSTestServer(t, hub, &fakeAuthenticator{userID: 42}, time.Minute, time.Minute)

	conn := dialWS(t, baseURL, "channel=my-chan")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, err := conn.Read(ctx)
	if err == nil {
		t.Fatal("connection without username was accepted")
	}
	if got := websocket.CloseStatus(err); got != closeCodeMissingParams {
		t.Fatalf("close status = %d, want %d (%v)", got, closeCodeMissingParams, err)
	}
	if !strings.Contains(err.Error(), MsgMissingParams) {
		t.Fatalf("close reason = %v, want %q", err, MsgMissingParams)
	}
	if keys := hub.ListClientKeys(); len(keys) != 0 {
		t.Fatalf("rejected handshake registered %v", keys)
	}
}

func TestWSRejectsFailedAuthentication(t *testing.T) {
	hub := newHub(0, 4)
	auth := &fakeAuthenticator{err: &WSAuthError{Code: closeCodeChannelDenied, Message: MsgBadSecret}}
	baseURL := newWSTestServer(t, hub, auth, time.Minute, time.Minute)

	conn := dialWS(t, baseURL, "username=alice&channel=my-chan&secret=wrong")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, err := conn.Read(ctx)
	if err == nil {
		t.Fatal("connection with a rejected secret was accepted")
	}
	if got := websocket.CloseStatus(err); got != closeCodeChannelDenied {
		t.Fatalf("close status = %d, want %d (%v)", got, closeCodeChannelDenied, err)
	}
	if !strings.Contains(err.Error(), MsgBadSecret) {
		t.Fatalf("close reason = %v, want %q", err, MsgBadSecret)
	}
}

func TestWSPingPongKeepsIdleConnectionAlive(t *testing.T) {
	hub := newHub(0, 4)
	// Fast pings, far-away watchdog: this test asserts that a reading client
	// answers the pings and is never dropped, not the termination path (that is
	// TestWSZombieClientIsTerminated).
	baseURL := newWSTestServer(t, hub, &fakeAuthenticator{userID: 42}, 50*time.Millisecond, 10*time.Second)

	conn := dialWS(t, baseURL, "username=alice&channel=my-chan&secret=s")
	if got := readFrame(t, conn); !strings.Contains(got, `"type":"welcome"`) {
		t.Fatalf("welcome = %s", got)
	}

	// Reading (and only reading) answers ping frames with pong frames; the
	// server's 56s/60s equivalent is what keeps a console connection open
	// (ws-server.ts:97,104-113).
	readCtx, cancelRead := context.WithCancel(context.Background())
	defer cancelRead()
	conn.CloseRead(readCtx)

	time.Sleep(400 * time.Millisecond) // ≥ 7 ping cycles at 50ms

	key := ClientKey(42, "my-chan")
	if !hub.IsClientConnected(key) {
		t.Fatal("idle-to-the-user connection was dropped while client was answering pings")
	}
	pingCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Ping(pingCtx); err != nil {
		t.Fatalf("ping after several server ping cycles failed: %v", err)
	}
}

func TestWSZombieClientIsTerminated(t *testing.T) {
	hub := newHub(0, 4)
	// Ping at 60ms, watchdog at 120ms: a client that never reads never pongs, so
	// the watchdog must terminate it (ws-server.ts:117-131).
	baseURL := newWSTestServer(t, hub, &fakeAuthenticator{userID: 42}, 60*time.Millisecond, 120*time.Millisecond)

	conn := dialWS(t, baseURL, "username=alice&channel=my-chan&secret=s")
	// Read the welcome, then stop reading entirely: no pong will be sent.
	if got := readFrame(t, conn); !strings.Contains(got, `"type":"welcome"`) {
		t.Fatalf("welcome = %s", got)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(hub.ListClientKeys()) == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if keys := hub.ListClientKeys(); len(keys) != 0 {
		t.Fatalf("unresponsive client is still registered as %v", keys)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := conn.Read(ctx); err == nil {
		t.Fatal("unresponsive client connection is still open")
	}
}

func TestWSPushToClientWithoutConnection(t *testing.T) {
	hub := newHub(0, 4)
	if hub.PushToClient(ClientKey(42, "my-chan"), PushMessage{Title: "x"}, "") {
		t.Fatal("PushToClient with no connection = true, want false (client-hub.ts:52-55)")
	}
	if hub.IsClientConnected(ClientKey(42, "my-chan")) {
		t.Fatal("IsClientConnected with no connection = true")
	}
	if keys := hub.ListClientKeys(); len(keys) != 0 {
		t.Fatalf("ListClientKeys = %v, want empty", keys)
	}
}

func TestWSConcurrentPush(t *testing.T) {
	hub := newHub(0, 4)
	baseURL := newWSTestServer(t, hub, &fakeAuthenticator{userID: 42}, time.Minute, time.Minute)
	conn := dialWS(t, baseURL, "username=alice&channel=my-chan&secret=s")
	readFrame(t, conn) // welcome

	key := ClientKey(42, "my-chan")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			hub.PushToClient(key, PushMessage{Title: "t", Content: "c"}, "")
			_ = hub.IsClientConnected(key)
			_ = hub.ListClientKeys()
		}
	}()

	// Drain a few frames while the pushes are in flight; the connection must
	// stay healthy and the writes must not race.
	for i := 0; i < 5; i++ {
		if got := readFrame(t, conn); !strings.Contains(got, `"type":"message"`) {
			t.Fatalf("frame %d = %s, want a message frame", i, got)
		}
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent pushes did not finish")
	}
}

func TestWSRegistrationDropIsOwnerAware(t *testing.T) {
	// Direct unit check of client-hub.ts:41-44: dropping the old socket must not
	// delete the entry the newer socket installed.
	hub := newHub(0, 4)
	first := &wsClient{key: "42:chan"}
	second := &wsClient{key: "42:chan"}
	if prev := hub.registerWS(first); prev != nil {
		t.Fatalf("registerWS on an empty key returned %v, want nil", prev)
	}
	if prev := hub.registerWS(second); prev != first {
		t.Fatalf("registerWS returned %v, want the evicted client", prev)
	}
	hub.dropWS(first)
	if !hub.isCurrentWS(second) {
		t.Fatal("dropping the evicted client removed the replacement entry")
	}
	hub.dropWS(second)
	if hub.isCurrentWS(second) {
		t.Fatal("dropWS on the current client did not remove it")
	}
}
