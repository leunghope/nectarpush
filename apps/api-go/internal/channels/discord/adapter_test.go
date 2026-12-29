package discord

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

// capturedRequest is what the fake webhook recorded for the assertions.
type capturedRequest struct {
	method      string
	path        string
	contentType string
	body        map[string]any
	rawBody     string
}

// startServer returns a fake webhook that answers with status/payload and hands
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
		captured <- capturedRequest{
			method:      r.Method,
			path:        r.URL.Path,
			contentType: r.Header.Get("Content-Type"),
			body:        body,
			rawBody:     string(raw),
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(server.Close)
	return server, captured
}

func stringPtr(s string) *string { return &s }

// TestSendSuccessOn204 pins the normal Discord answer: 204 with an empty body,
// which the Node adapter stores as the literal '(204 No Content)'.
func TestSendSuccessOn204(t *testing.T) {
	server, captured := startServer(t, http.StatusNoContent, "")
	result := New().Send(context.Background(), map[string]string{"url": server.URL + "/api/webhooks/1/tok"},
		channels.Message{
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
	if request.path != "/api/webhooks/1/tok" {
		t.Errorf("path = %q, want /api/webhooks/1/tok", request.path)
	}
	if request.contentType != "application/json" {
		t.Errorf("content-type = %q, want application/json", request.contentType)
	}
	// Object.keys(body) === ['content']: content must be the only member.
	if len(request.body) != 1 {
		t.Errorf("body has %d members (%s), want exactly content", len(request.body), request.rawBody)
	}
	if got := request.body["content"]; got != "标题\n正文\nhttps://example.com/x" {
		t.Errorf("body.content = %#v, want title/body/url joined with newlines", got)
	}
	if result.Raw == nil || *result.Raw != noContentRaw {
		t.Errorf("Raw = %v, want %q for an empty 204 body", result.Raw, noContentRaw)
	}
	if result.LatencyMS == nil {
		t.Error("LatencyMS = nil, want a measurement for every attempted send")
	}
}

// TestSendSuccessOn200 pins the second accepted status and the raw excerpt.
func TestSendSuccessOn200(t *testing.T) {
	server, _ := startServer(t, http.StatusOK, `{"id":"42"}`)
	result := New().Send(context.Background(), map[string]string{"url": server.URL},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})

	if !result.Success {
		t.Fatalf("Success = false, want true (message %q)", result.Message)
	}
	if result.Raw == nil || *result.Raw != `{"id":"42"}` {
		t.Errorf("Raw = %v, want the upstream body", result.Raw)
	}
}

// TestContentCap pins `text.slice(0, 2000)`: the cap is applied to a single
// string, so 2500 Chinese characters arrive as 2000.
func TestContentCap(t *testing.T) {
	server, captured := startServer(t, http.StatusNoContent, "")
	result := New().Send(context.Background(), map[string]string{"url": server.URL},
		channels.Message{Content: stringPtr(strings.Repeat("中", 2500))}, channels.SendContext{})
	if !result.Success {
		t.Fatalf("Success = false, want true (message %q)", result.Message)
	}
	content, ok := (<-captured).body["content"].(string)
	if !ok {
		t.Fatal("body.content is not a string")
	}
	if got := len([]rune(content)); got != contentLimit {
		t.Errorf("content rune count = %d, want %d", got, contentLimit)
	}
}

// TestSendFailsOnHTTPError pins the failure copy: `Discord 返回 <status>：<body
// slice 200>` with a full-stop-free colon, plus the 500-unit raw.
func TestSendFailsOnHTTPError(t *testing.T) {
	payload := `{"message":"Unknown Webhook","code":10015}`
	server, _ := startServer(t, http.StatusNotFound, payload)
	result := New().Send(context.Background(), map[string]string{"url": server.URL},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false on 404")
	}
	if want := "Discord 返回 404：" + payload; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw == nil || *result.Raw != payload {
		t.Errorf("Raw = %v, want %q", result.Raw, payload)
	}
	if result.LatencyMS == nil {
		t.Error("LatencyMS = nil, want a measurement on the failure path too")
	}
}

// TestSendTruncatesErrorAndRaw pins the two excerpt caps independently: the
// message keeps 200 units, the stored raw keeps 500.
func TestSendTruncatesErrorAndRaw(t *testing.T) {
	payload := strings.Repeat("x", 700)
	server, _ := startServer(t, http.StatusInternalServerError, payload)
	result := New().Send(context.Background(), map[string]string{"url": server.URL},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false on 500")
	}
	if want := "Discord 返回 500：" + strings.Repeat("x", 200); result.Message != want {
		t.Errorf("Message rune count = %d, want the 200-unit cap", len([]rune(result.Message)))
	}
	if result.Raw == nil || len(*result.Raw) != 500 {
		t.Errorf("Raw length = %d, want 500", len(*result.Raw))
	}
}

// TestGuards pins the two pre-flight rejections, which Node returns before
// withLatency (so no latency) and without touching the network.
func TestGuards(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	cases := []struct {
		name    string
		cfg     map[string]string
		message channels.Message
		want    string
	}{
		{"missing url", map[string]string{}, channels.Message{Content: stringPtr("hi")}, "缺少 Webhook URL"},
		{"empty text", map[string]string{"url": server.URL}, channels.Message{Title: stringPtr(""), Content: stringPtr("")}, "消息内容为空"},
		{"no message", map[string]string{"url": server.URL}, channels.Message{}, "消息内容为空"},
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
		t.Errorf("upstream requests = %d, want 0: guards must not reach the webhook", requests)
	}
}

// TestBlankURLIsNotAGuard pins the fact that a whitespace URL is truthy in JS
// and therefore passes `if (!cfg.url)`: the send is attempted and fails inside
// the catch block with the URL-parse copy, not with 缺少 Webhook URL. Measured
// against Node: fetch(' ') rejects with TypeError "Failed to parse URL from  ".
func TestBlankURLIsNotAGuard(t *testing.T) {
	result := New().Send(context.Background(), map[string]string{"url": " "},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "Discord 发送失败：" + failedToParseURLPrefix + " "; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if result.LatencyMS == nil {
		t.Error("LatencyMS = nil, want a measurement: the guard did not fire")
	}
}

// TestTransportFailure pins the catch-block copy for an unreachable webhook:
// undici reports TypeError("fetch failed").
func TestTransportFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	target := server.URL
	server.Close() // nothing listens here any more

	result := New().Send(context.Background(), map[string]string{"url": target},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "Discord 发送失败：" + fetchFailedText; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw != nil {
		t.Errorf("Raw = %v, want nil: Node's catch branch returns no raw", *result.Raw)
	}
}

// TestTimeoutCopy pins the AbortError text httpPostJson's 10 s timer produces.
func TestTimeoutCopy(t *testing.T) {
	if got := transportFailure(context.DeadlineExceeded); got != abortedText {
		t.Errorf("transportFailure(deadline) = %q, want %q", got, abortedText)
	}
	if got := transportFailure(io.ErrUnexpectedEOF); got != fetchFailedText {
		t.Errorf("transportFailure(other) = %q, want %q", got, fetchFailedText)
	}
}

// TestType pins the registry key.
func TestType(t *testing.T) {
	if got := New().Type(); got != channels.TypeDiscord {
		t.Errorf("Type() = %q, want %q", got, channels.TypeDiscord)
	}
}

// TestItoa pins the status rendering used inside the failure copy.
func TestItoa(t *testing.T) {
	cases := map[int]string{0: "0", 7: "7", 200: "200", 404: "404", 500: "500"}
	for status, want := range cases {
		if got := itoa(status); got != want {
			t.Errorf("itoa(%d) = %q, want %q", status, got, want)
		}
	}
}

// TestEncodeJSONMatchesStringify pins the JSON.stringify behaviours the port
// depends on: no HTML escaping and no trailing newline.
func TestEncodeJSONMatchesStringify(t *testing.T) {
	encoded, err := encodeJSON(sendBody{Content: "a<b>&c 中文"})
	if err != nil {
		t.Fatalf("encodeJSON: %v", err)
	}
	if want := `{"content":"a<b>&c 中文"}`; string(encoded) != want {
		t.Errorf("encodeJSON = %s, want %s", encoded, want)
	}
}

// TestTruncateCountsUTF16 pins the JS slice semantics the caps follow.
func TestTruncateCountsUTF16(t *testing.T) {
	cases := []struct {
		in    string
		limit int
		want  string
	}{
		{"abcdef", 3, "abc"},
		{"中文中文", 2, "中文"},
		{"a😀b", 2, "a"},
		{"a😀b", 3, "a😀"},
		{"abc", 0, ""},
	}
	for _, testCase := range cases {
		if got := truncate(testCase.in, testCase.limit); got != testCase.want {
			t.Errorf("truncate(%q, %d) = %q, want %q", testCase.in, testCase.limit, got, testCase.want)
		}
	}
}
