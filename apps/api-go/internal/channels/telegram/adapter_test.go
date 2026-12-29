package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

// withBase points the adapter at the httptest server for the duration of one
// test: the Bot API root is the only part of the URL the code hard-codes.
func withBase(t *testing.T, server *httptest.Server) {
	t.Helper()
	previous := apiBase
	apiBase = server.URL
	t.Cleanup(func() { apiBase = previous })
}

// capturedRequest is what the fake Bot API recorded for the assertions.
type capturedRequest struct {
	method      string
	path        string
	contentType string
	body        map[string]any
	rawBody     string
}

// startServer returns a fake Bot API that answers with status/payload and hands
// the captured request back through the returned channel.
func startServer(t *testing.T, status int, payload string) (*httptest.Server, <-chan capturedRequest) {
	t.Helper()
	captured := make(chan capturedRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("request body is not JSON: %v (%s)", err, raw)
		}
		select {
		case captured <- capturedRequest{
			method:      r.Method,
			path:        r.URL.Path,
			contentType: r.Header.Get("Content-Type"),
			body:        body,
			rawBody:     string(raw),
		}:
		default:
			t.Error("unexpected additional Telegram request")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(server.Close)
	return server, captured
}

func stringPtr(s string) *string { return &s }

// TestSendSuccess pins the wire shape of a successful send: method, path (the
// token is spliced into the URL, exactly as the template literal does), the
// content-type header and the two body members.
func TestSendSuccess(t *testing.T) {
	server, captured := startServer(t, http.StatusOK, `{"ok":true,"result":{"message_id":7}}`)
	withBase(t, server)

	result := New().Send(context.Background(), map[string]string{
		"secret":     "BOT:TOKEN",
		"account_id": "12345",
	}, channels.Message{
		Title:   stringPtr("标题"),
		Content: stringPtr("正文"),
		URL:     stringPtr("https://example.com/x"),
	}, channels.SendContext{})

	if !result.Success {
		t.Fatalf("Success = false, want true (message %q)", result.Message)
	}
	request := <-captured
	if request.method != http.MethodPost {
		t.Errorf("method = %q, want POST", request.method)
	}
	if request.path != "/botBOT:TOKEN/sendMessage" {
		t.Errorf("path = %q, want /botBOT:TOKEN/sendMessage", request.path)
	}
	if request.contentType != "application/json" {
		t.Errorf("content-type = %q, want application/json", request.contentType)
	}
	if got := request.body["chat_id"]; got != "12345" {
		t.Errorf("body.chat_id = %#v, want %q", got, "12345")
	}
	if got := request.body["text"]; got != "标题\n正文\nhttps://example.com/x" {
		t.Errorf("body.text = %#v, want title/body/url joined with newlines", got)
	}
	if _, extra := request.body["parse_mode"]; extra {
		t.Error("body.parse_mode is present, want absent: Node never sets it")
	}
	if len(request.body) != 2 {
		t.Errorf("body has %d members (%s), want exactly chat_id+text", len(request.body), request.rawBody)
	}
	// JSON.stringify keeps declaration order, so chat_id must precede text.
	if strings.Index(request.rawBody, `"chat_id"`) > strings.Index(request.rawBody, `"text"`) {
		t.Errorf("body member order = %s, want chat_id before text", request.rawBody)
	}
	if result.Raw == nil || *result.Raw != `{"ok":true,"result":{"message_id":7}}` {
		t.Errorf("Raw = %v, want the upstream body", result.Raw)
	}
	if result.LatencyMS == nil {
		t.Error("LatencyMS = nil, want a measurement for every attempted send")
	}
}

// TestSendFailsOnOKFalse pins the success predicate: HTTP 200 alone is not
// enough, `ok` must be exactly true, and the failure text is the raw body
// excerpt rather than the parsed `description` member.
func TestSendFailsOnOKFalse(t *testing.T) {
	payload := `{"ok":false,"description":"Bad Request: chat not found"}`
	server, _ := startServer(t, http.StatusOK, payload)
	withBase(t, server)

	result := New().Send(context.Background(), map[string]string{"secret": "t", "account_id": "1"},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false for ok:false")
	}
	if want := "Telegram 返回错误：" + payload; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw == nil || *result.Raw != payload {
		t.Errorf("Raw = %v, want %q", result.Raw, payload)
	}
	if result.LatencyMS == nil {
		t.Error("LatencyMS = nil, want a measurement on the failure path too")
	}
}

// A rejected chat must not cause a second request to a fallback recipient.
func TestSendRejectedChat(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			payload := fmt.Sprintf(`{"ok":false,"error_code":%d,"description":"chat unavailable"}`, status)
			server, requests := startServer(t, status, payload)
			withBase(t, server)

			result := New().Send(context.Background(), map[string]string{"secret": "t", "account_id": "42"},
				channels.Message{Content: stringPtr("hi")}, channels.SendContext{})

			if result.Success || result.Raw == nil || *result.Raw != payload || !strings.Contains(result.Message, "chat unavailable") {
				t.Fatalf("unexpected rejection: %+v", result)
			}
			if len(requests) != 1 || fmt.Sprint((<-requests).body["chat_id"]) != "42" {
				t.Fatal("expected one request to the configured chat")
			}
		})
	}
}

// TestSendFailsOnHTTPError pins the truncated error copy and the 200-unit cap.
func TestSendFailsOnHTTPError(t *testing.T) {
	payload := strings.Repeat("x", 300)
	server, _ := startServer(t, http.StatusBadGateway, payload)
	withBase(t, server)

	result := New().Send(context.Background(), map[string]string{"secret": "t", "account_id": "1"},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false on 502")
	}
	if want := "Telegram 返回错误：" + strings.Repeat("x", 200); result.Message != want {
		t.Errorf("Message length = %d, want the first 200 body units", len(result.Message))
	}
	if result.Raw == nil || *result.Raw != strings.Repeat("x", 300) {
		t.Errorf("Raw length = %d, want the full 300-unit body (under the 500 cap)", len(*result.Raw))
	}
}

// TestSendTruncatesRaw pins `r.body.slice(0, 500)`, counting Chinese characters
// as one unit each (BMP text behaves byte-for-byte like JS here).
func TestSendTruncatesRaw(t *testing.T) {
	payload := strings.Repeat("中", 600)
	server, _ := startServer(t, http.StatusOK, payload)
	withBase(t, server)

	result := New().Send(context.Background(), map[string]string{"secret": "t", "account_id": "1"},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})

	if result.Raw == nil {
		t.Fatal("Raw = nil, want an excerpt")
	}
	if got := len([]rune(*result.Raw)); got != 500 {
		t.Errorf("raw rune count = %d, want 500", got)
	}
}

// TestOverrideTo pins `ctx.overrideTo?.trim() || cfg.account_id`, including the
// whitespace-only override falling back to the configured chat.
func TestOverrideTo(t *testing.T) {
	cases := []struct {
		name     string
		override *string
		want     string
	}{
		{name: "override wins", override: stringPtr("  999  "), want: "999"},
		{name: "blank override falls back", override: stringPtr("   "), want: "12345"},
		{name: "absent override falls back", override: nil, want: "12345"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server, captured := startServer(t, http.StatusOK, `{"ok":true}`)
			withBase(t, server)

			result := New().Send(context.Background(), map[string]string{"secret": "t", "account_id": "12345"},
				channels.Message{Content: stringPtr("hi")}, channels.SendContext{OverrideTo: testCase.override})
			if !result.Success {
				t.Fatalf("Success = false, want true (%q)", result.Message)
			}
			if got := (<-captured).body["chat_id"]; got != testCase.want {
				t.Errorf("chat_id = %#v, want %q", got, testCase.want)
			}
		})
	}
}

// TestGuards pins the two pre-flight rejections, which Node returns before
// withLatency (so no latency) and without touching the network.
func TestGuards(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(server.Close)
	withBase(t, server)

	cases := []struct {
		name    string
		cfg     map[string]string
		message channels.Message
		want    string
	}{
		{
			name:    "missing token",
			cfg:     map[string]string{"account_id": "1"},
			message: channels.Message{Content: stringPtr("hi")},
			want:    "缺少 Bot Token 或 Chat ID",
		},
		{
			name:    "missing chat id",
			cfg:     map[string]string{"secret": "t"},
			message: channels.Message{Content: stringPtr("hi")},
			want:    "缺少 Bot Token 或 Chat ID",
		},
		{
			name:    "empty text",
			cfg:     map[string]string{"secret": "t", "account_id": "1"},
			message: channels.Message{Title: stringPtr(""), Content: stringPtr(""), URL: stringPtr("")},
			want:    "消息内容为空",
		},
		{
			name:    "no message at all",
			cfg:     map[string]string{"secret": "t", "account_id": "1"},
			message: channels.Message{},
			want:    "消息内容为空",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			result := New().Send(context.Background(), testCase.cfg, testCase.message, channels.SendContext{})
			if result.Success {
				t.Fatal("Success = true, want false")
			}
			if result.Message != testCase.want {
				t.Errorf("Message = %q, want %q", result.Message, testCase.want)
			}
			if result.LatencyMS != nil {
				t.Error("LatencyMS is set, want nil: Node's guards return outside withLatency")
			}
		})
	}
	if requests != 0 {
		t.Errorf("upstream requests = %d, want 0: guards must not call the Bot API", requests)
	}
}

// TestTransportFailure pins the catch-block copy for an unreachable upstream:
// undici reports TypeError("fetch failed"), so the Chinese prefix wraps that.
func TestTransportFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	base := server.URL
	server.Close() // nothing listens here any more
	previous := apiBase
	apiBase = base
	t.Cleanup(func() { apiBase = previous })

	result := New().Send(context.Background(), map[string]string{"secret": "t", "account_id": "1"},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "Telegram 发送失败：" + fetchFailedText; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw != nil {
		t.Errorf("Raw = %v, want nil: Node's catch branch returns no raw", *result.Raw)
	}
}

// TestType pins the registry key.
func TestType(t *testing.T) {
	if got := New().Type(); got != channels.TypeTelegram {
		t.Errorf("Type() = %q, want %q", got, channels.TypeTelegram)
	}
}

// TestJSONTrue documents the exact-`true` predicate with the odd shapes a
// misbehaving upstream can return.
func TestJSONTrue(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		{`{"ok":true}`, true},
		{`{"ok": false}`, false},
		{`{"ok":1}`, false},
		{`{"ok":"true"}`, false},
		{`{"result":{}}`, false},
		{`not json`, false},
		{``, false},
	}
	for _, testCase := range cases {
		if got := jsonTrue(testCase.body, "ok"); got != testCase.want {
			t.Errorf("jsonTrue(%q) = %v, want %v", testCase.body, got, testCase.want)
		}
	}
}

// TestEncodeJSONMatchesStringify pins the two JSON.stringify behaviours the port
// depends on: no HTML escaping and no trailing newline.
func TestEncodeJSONMatchesStringify(t *testing.T) {
	encoded, err := encodeJSON(sendMessageBody{ChatID: "1", Text: "a<b>&c 中文"})
	if err != nil {
		t.Fatalf("encodeJSON: %v", err)
	}
	if want := `{"chat_id":"1","text":"a<b>&c 中文"}`; string(encoded) != want {
		t.Errorf("encodeJSON = %s, want %s", encoded, want)
	}
}

// TestTruncateCountsUTF16 pins the JS slice semantics the excerpts follow.
func TestTruncateCountsUTF16(t *testing.T) {
	cases := []struct {
		in    string
		limit int
		want  string
	}{
		{"abcdef", 3, "abc"},
		{"中文中文", 2, "中文"},
		{"中文中文", 10, "中文中文"},
		{"a😀b", 2, "a"},  // the emoji costs two units; a cut inside it drops it
		{"a😀b", 3, "a😀"}, // fits exactly
		{"abc", 0, ""},
	}
	for _, testCase := range cases {
		if got := truncate(testCase.in, testCase.limit); got != testCase.want {
			t.Errorf("truncate(%q, %d) = %q, want %q", testCase.in, testCase.limit, got, testCase.want)
		}
	}
}

// TestErrorMessageShapes keeps the exact copy visible in one place, so a future
// edit cannot silently reword it.
func TestErrorMessageShapes(t *testing.T) {
	server, _ := startServer(t, http.StatusOK, `{"ok":false,"description":"d"}`)
	withBase(t, server)
	result := New().Send(context.Background(), map[string]string{"secret": "t", "account_id": "1"},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})
	if want := "Telegram 返回错误：{\"ok\":false,\"description\":\"d\"}"; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if got := fmt.Sprintf("%v", result.Success); got != "false" {
		t.Errorf("Success = %v, want false", result.Success)
	}
}
