package client

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/realtime"
)

// fakeHub drives the three branches of client.adapter.ts:21-25 without a
// socket. It records what Send handed to the hub so the tests can also pin the
// message conversion (?? ” collapsing, renderMode passthrough) and the
// connection key.
type fakeHub struct {
	connected bool
	pushOK    bool

	isClientConnectedCalls int
	pushToClientCalls      int

	gotKey  string
	gotMsg  realtime.PushMessage
	gotHTML string
}

func (f *fakeHub) IsClientConnected(key string) bool {
	f.isClientConnectedCalls++
	f.gotKey = key
	return f.connected
}

func (f *fakeHub) PushToClient(key string, msg realtime.PushMessage, htmlContent string) bool {
	f.pushToClientCalls++
	f.gotKey = key
	f.gotMsg = msg
	f.gotHTML = htmlContent
	return f.pushOK
}

func strPtr(s string) *string { return &s }

// TestType pins the registry key. Node: client.adapter.ts:7 `readonly type = 'client'`.
func TestType(t *testing.T) {
	if got := New().Type(); got != channels.TypeClient {
		t.Fatalf("Type() = %q, want %q", got, channels.TypeClient)
	}
}

// TestSendClientNotConnected covers client.adapter.ts:21-23 — the hub has no
// live connection, so Send answers the verbatim 客户端未连接 and never pushes.
func TestSendClientNotConnected(t *testing.T) {
	hub := &fakeHub{connected: false, pushOK: true}
	a := adapter{hub: hub}

	result := a.Send(context.Background(), nil, channels.Message{Title: strPtr("t")}, channels.SendContext{UserID: 7, ChannelName: "chan"})

	if result.Success {
		t.Error("Success = true, want false")
	}
	if result.Message != "客户端未连接" {
		t.Errorf("Message = %q, want %q", result.Message, "客户端未连接")
	}
	if hub.pushToClientCalls != 0 {
		t.Errorf("pushToClient calls = %d, want 0 (Node returns before pushToClient)", hub.pushToClientCalls)
	}
	if hub.gotKey != "7:chan" {
		t.Errorf("client key = %q, want %q", hub.gotKey, "7:chan")
	}
}

// TestSendPushRejected covers client.adapter.ts:24-25 — the connection existed
// at lookup time but the push failed, and Node reuses the same text.
func TestSendPushRejected(t *testing.T) {
	hub := &fakeHub{connected: true, pushOK: false}
	a := adapter{hub: hub}

	result := a.Send(context.Background(), nil, channels.Message{}, channels.SendContext{UserID: 7, ChannelName: "chan"})

	if result.Success {
		t.Error("Success = true, want false")
	}
	if result.Message != "客户端未连接" {
		t.Errorf("Message = %q, want %q", result.Message, "客户端未连接")
	}
	if hub.pushToClientCalls != 1 {
		t.Errorf("pushToClient calls = %d, want 1", hub.pushToClientCalls)
	}
}

// TestSendSuccess covers client.adapter.ts:24-25's success branch: the result
// carries no message, and the hub receives the ?? ”-collapsed payload plus an
// empty html_content (client.adapter.ts:24 passes ”).
func TestSendSuccess(t *testing.T) {
	hub := &fakeHub{connected: true, pushOK: true}
	a := adapter{hub: hub}

	result := a.Send(context.Background(), map[string]string{"secret": "ignored"}, channels.Message{
		Title:       strPtr("标题"),
		Description: strPtr("描述"),
		Content:     strPtr("正文"),
		URL:         strPtr("https://example.com/x"),
		RenderMode:  channels.RenderMarkdown,
	}, channels.SendContext{UserID: 42, ChannelName: "my-chan"})

	if !result.Success {
		t.Fatalf("Success = false, want true (message %q)", result.Message)
	}
	if result.Message != "" {
		t.Errorf("Message = %q, want empty (client.adapter.ts:25 returns { success: true })", result.Message)
	}
	if hub.gotKey != "42:my-chan" {
		t.Errorf("key = %q, want %q", hub.gotKey, "42:my-chan")
	}
	want := realtime.PushMessage{
		Title:       "标题",
		Description: "描述",
		Content:     "正文",
		URL:         "https://example.com/x",
		RenderMode:  channels.RenderMarkdown,
	}
	if hub.gotMsg != want {
		t.Errorf("pushed message = %+v, want %+v", hub.gotMsg, want)
	}
	if hub.gotHTML != "" {
		t.Errorf("htmlContent = %q, want empty string", hub.gotHTML)
	}
}

// TestSendAbsentFieldsBecomeEmpty pins the `?? ”` collapse of
// client-hub.ts:58-63: nil pointers reach the hub as empty strings, and an
// empty RenderMode stays empty because the frame builder defaults it.
func TestSendAbsentFieldsBecomeEmpty(t *testing.T) {
	hub := &fakeHub{connected: true, pushOK: true}
	a := adapter{hub: hub}

	a.Send(context.Background(), nil, channels.Message{}, channels.SendContext{UserID: 1})

	if hub.gotKey != "1:" {
		t.Errorf("key = %q, want %q (client-hub.ts:14-16 always joins with ':')", hub.gotKey, "1:")
	}
	if hub.gotMsg != (realtime.PushMessage{}) {
		t.Errorf("pushed message = %+v, want zero value", hub.gotMsg)
	}
}

// TestSendNilHubDoesNotPanic guards the adapter contract's "must not panic"
// rule for a zero-value adapter. New() always injects the default hub, so this
// path is unreachable in production.
func TestSendNilHubDoesNotPanic(t *testing.T) {
	var a adapter
	result := a.Send(context.Background(), nil, channels.Message{}, channels.SendContext{})
	if result.Success || result.Message != "客户端未连接" {
		t.Fatalf("result = %+v, want the 客户端未连接 failure", result)
	}
}

// ---------------------------------------------------------------------------
// Integration: a real hub over httptest + coder/websocket (no fixed port, no
// external process). This is the Go counterpart of the client half of
// apps/api/src/realtime/client-hub.ts behaviour: a /ws/client connection
// registered as userId:channel receives the adapter's frame verbatim.
// ---------------------------------------------------------------------------

// anyAuthenticator accepts every handshake as the configured user, standing in
// for the session-secret authenticator the API wires in production.
type anyAuthenticator struct{ userID int64 }

func (a anyAuthenticator) Authenticate(context.Context, string, string, string) (int64, error) {
	return a.userID, nil
}

func dialWS(t *testing.T, baseURL, query string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	endpoint := "ws" + strings.TrimPrefix(baseURL, "http") + "/ws/client?" + query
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

func waitConnected(t *testing.T, hub *realtime.Hub, key string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if hub.IsClientConnected(key) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("client %q never registered in the hub", key)
}

func TestSendDeliversMessageFrameOverWebSocket(t *testing.T) {
	hub := realtime.NewHub()
	srv := httptest.NewServer(hub.WSHandler(realtime.WSOptions{
		Authenticator: anyAuthenticator{userID: 42},
		PingInterval:  time.Minute,
		PongTimeout:   time.Minute,
	}))
	t.Cleanup(srv.Close)

	conn := dialWS(t, srv.URL, "username=alice&channel=my-chan&secret=s3cret")
	if welcome := readFrame(t, conn); !strings.Contains(welcome, `"type":"welcome"`) {
		t.Fatalf("first frame = %s, want the welcome frame", welcome)
	}
	waitConnected(t, hub, "42:my-chan")

	a := adapter{hub: hub}
	result := a.Send(context.Background(), nil, channels.Message{
		Title:       strPtr("标题"),
		Description: strPtr("描述"),
		Content:     strPtr("正文"),
		URL:         strPtr("https://example.com/x"),
		RenderMode:  channels.RenderMarkdown,
	}, channels.SendContext{UserID: 42, ChannelName: "my-chan"})
	if !result.Success {
		t.Fatalf("Success = false, want true (message %q)", result.Message)
	}

	// Field order matches the Node object literal built by client-hub.ts:55-65
	// (payload.go messageFrame), so the frames are byte-comparable.
	want := `{"type":"message","title":"标题","description":"描述","content":"正文","html_content":"","url":"https://example.com/x","render_mode":"markdown"}`
	if got := readFrame(t, conn); got != want {
		t.Fatalf("message frame\n got: %s\nwant: %s", got, want)
	}
}

// TestSendOverWebSocketKeepsRenderModeAndEmptyDefaults pins the two remaining
// frame details: a `code` render mode survives untouched, and absent optional
// fields arrive as "" rather than as null.
func TestSendOverWebSocketKeepsRenderModeAndEmptyDefaults(t *testing.T) {
	hub := realtime.NewHub()
	srv := httptest.NewServer(hub.WSHandler(realtime.WSOptions{
		Authenticator: anyAuthenticator{userID: 9},
		PingInterval:  time.Minute,
		PongTimeout:   time.Minute,
	}))
	t.Cleanup(srv.Close)

	conn := dialWS(t, srv.URL, "username=bob&channel=c&secret=k")
	readFrame(t, conn) // welcome
	waitConnected(t, hub, "9:c")

	a := adapter{hub: hub}
	if result := a.Send(context.Background(), nil, channels.Message{Content: strPtr("x := 1"), RenderMode: channels.RenderCode}, channels.SendContext{UserID: 9, ChannelName: "c"}); !result.Success {
		t.Fatalf("Success = false, want true (message %q)", result.Message)
	}

	var frame map[string]any
	raw := readFrame(t, conn)
	if err := json.Unmarshal([]byte(raw), &frame); err != nil {
		t.Fatalf("frame is not JSON: %v (%s)", err, raw)
	}
	if frame["render_mode"] != "code" {
		t.Errorf("render_mode = %v, want code", frame["render_mode"])
	}
	for _, key := range []string{"title", "description", "url", "html_content"} {
		if frame[key] != "" {
			t.Errorf("%s = %v, want empty string", key, frame[key])
		}
	}
	if frame["content"] != "x := 1" {
		t.Errorf("content = %v, want %q", frame["content"], "x := 1")
	}
}

// TestSendOverWebSocketDefaultsEmptyRenderMode covers the remaining Node
// default (client-hub.ts:62 `msg.renderMode ?? 'markdown'`): the adapter passes
// the empty value through and the hub's frame applies markdown.
func TestSendOverWebSocketDefaultsEmptyRenderMode(t *testing.T) {
	hub := realtime.NewHub()
	srv := httptest.NewServer(hub.WSHandler(realtime.WSOptions{
		Authenticator: anyAuthenticator{userID: 11},
		PingInterval:  time.Minute,
		PongTimeout:   time.Minute,
	}))
	t.Cleanup(srv.Close)

	conn := dialWS(t, srv.URL, "username=carol&channel=c2&secret=k")
	readFrame(t, conn) // welcome
	waitConnected(t, hub, "11:c2")

	a := adapter{hub: hub}
	if result := a.Send(context.Background(), nil, channels.Message{Content: strPtr("hi")}, channels.SendContext{UserID: 11, ChannelName: "c2"}); !result.Success {
		t.Fatalf("Success = false, want true (message %q)", result.Message)
	}

	want := `{"type":"message","title":"","description":"","content":"hi","html_content":"","url":"","render_mode":"markdown"}`
	if got := readFrame(t, conn); got != want {
		t.Fatalf("message frame\n got: %s\nwant: %s", got, want)
	}
}
