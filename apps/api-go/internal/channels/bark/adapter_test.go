package bark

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

// capturedRequest is what the fake Bark server recorded for the assertions.
type capturedRequest struct {
	method      string
	path        string
	contentType string
	body        map[string]any
	rawBody     string
}

// startServer returns a fake Bark server that answers with status/payload and
// hands the captured request back through the returned channel.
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

// TestSendSuccess pins the wire shape: POST <base>/push, Bark's own
// content-type (with charset, unlike the httpPostJson adapters), and the four
// body members in declaration order.
func TestSendSuccess(t *testing.T) {
	server, captured := startServer(t, http.StatusOK, `{"code":200,"message":"success"}`)
	result := New().Send(context.Background(), map[string]string{
		"url":    server.URL + "/",
		"secret": "bark-key",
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
	if request.path != "/push" {
		t.Errorf("path = %q, want /push (trailing slash of the configured base trimmed)", request.path)
	}
	if request.contentType != "application/json; charset=utf-8" {
		t.Errorf("content-type = %q, want application/json; charset=utf-8", request.contentType)
	}
	if got := request.body["title"]; got != "标题" {
		t.Errorf("body.title = %#v, want 标题", got)
	}
	if got := request.body["body"]; got != "正文\nhttps://example.com/x" {
		t.Errorf("body.body = %#v, want content+url joined with a newline", got)
	}
	if got := request.body["url"]; got != "https://example.com/x" {
		t.Errorf("body.url = %#v, want the message url", got)
	}
	if got := request.body["device_key"]; got != "bark-key" {
		t.Errorf("body.device_key = %#v, want bark-key", got)
	}
	if len(request.body) != 4 {
		t.Errorf("body has %d members (%s), want exactly 4", len(request.body), request.rawBody)
	}
	for index, member := range []string{"title", "body", "url", "device_key"} {
		previous := 0
		if index > 0 {
			previous = strings.Index(request.rawBody, `"`+[]string{"title", "body", "url", "device_key"}[index-1]+`"`)
		}
		if strings.Index(request.rawBody, `"`+member+`"`) < previous {
			t.Errorf("body member order = %s, want title, body, url, device_key", request.rawBody)
		}
	}
	if result.Raw == nil || *result.Raw != `{"code":200,"message":"success"}` {
		t.Errorf("Raw = %v, want the upstream body", result.Raw)
	}
	if result.LatencyMS == nil {
		t.Error("LatencyMS = nil, want a measurement for every attempted send")
	}
}

// TestDefaultsAndOmittedURL pins the fallbacks: no message at all still sends
// title 'NectarPush' and body 'NectarPush 消息', and the `url` member is absent.
func TestDefaultsAndOmittedURL(t *testing.T) {
	server, captured := startServer(t, http.StatusOK, `{"code":200}`)
	result := New().Send(context.Background(), map[string]string{"url": server.URL, "secret": "k"},
		channels.Message{}, channels.SendContext{})

	if !result.Success {
		t.Fatalf("Success = false, want true (message %q)", result.Message)
	}
	request := <-captured
	if got := request.body["title"]; got != "NectarPush" {
		t.Errorf("body.title = %#v, want NectarPush", got)
	}
	if got := request.body["body"]; got != "NectarPush 消息" {
		t.Errorf("body.body = %#v, want NectarPush 消息", got)
	}
	if _, present := request.body["url"]; present {
		t.Errorf("body.url is present (%s), want omitted for an empty message url", request.rawBody)
	}
}

// TestBodyFallsBackToTitle pins `body || msg.title || 'NectarPush 消息'`: a
// title-only message repeats the title as the body.
func TestBodyFallsBackToTitle(t *testing.T) {
	server, captured := startServer(t, http.StatusOK, `{"code":200}`)
	result := New().Send(context.Background(), map[string]string{"url": server.URL, "secret": "k"},
		channels.Message{Title: stringPtr("只有标题")}, channels.SendContext{})
	if !result.Success {
		t.Fatalf("Success = false, want true (message %q)", result.Message)
	}
	request := <-captured
	if got := request.body["body"]; got != "只有标题" {
		t.Errorf("body.body = %#v, want the title as the fallback body", got)
	}
}

// TestDefaultBase pins `cfg.url || 'https://api.day.app'` without needing the
// real host: the helper is pure.
func TestDefaultBase(t *testing.T) {
	cases := []struct {
		url  string
		want string
	}{
		{"", "https://api.day.app"},
		{"https://api.day.app/", "https://api.day.app"},
		{"https://api.day.app///", "https://api.day.app"},
		{"https://bark.example.com/sub/", "https://bark.example.com/sub"},
	}
	for _, testCase := range cases {
		if got := barkBase(map[string]string{"url": testCase.url}); got != testCase.want {
			t.Errorf("barkBase(%q) = %q, want %q", testCase.url, got, testCase.want)
		}
	}
}

// TestCodePredicate pins `res.ok && (code === undefined || code === 200)` with
// the shapes a Bark server can return.
func TestCodePredicate(t *testing.T) {
	cases := []struct {
		name   string
		status int
		text   string
		want   bool
	}{
		{"code 200", 200, `{"code":200}`, true},
		{"no code member", 200, `{"message":"ok"}`, true},
		{"unparsable", 200, `ok`, true},
		{"empty body", 200, ``, true},
		{"json null", 200, `null`, true},
		{"json array", 200, `[]`, true},
		{"code 200.0", 200, `{"code":200.0}`, true},
		{"code 201", 200, `{"code":201}`, false},
		{"code as string", 200, `{"code":"200"}`, false},
		{"code null", 200, `{"code":null}`, false},
		{"non-2xx even with code 200", 500, `{"code":200}`, false},
		{"2xx not 200", 204, ``, true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := isSuccessStatus(testCase.status) && barkCodeAccepts(testCase.text)
			if got != testCase.want {
				t.Errorf("status %d + %q = %v, want %v", testCase.status, testCase.text, got, testCase.want)
			}
		})
	}
}

// TestSendFailsOnCode pins the failure copy for a rejected push.
func TestSendFailsOnCode(t *testing.T) {
	payload := `{"code":400,"message":"bad device token"}`
	server, _ := startServer(t, http.StatusOK, payload)
	result := New().Send(context.Background(), map[string]string{"url": server.URL, "secret": "k"},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false for code 400")
	}
	if want := "Bark 返回 200：" + payload; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw == nil || *result.Raw != payload {
		t.Errorf("Raw = %v, want %q", result.Raw, payload)
	}
}

// TestSendFailsOnHTTPError pins the status inside the copy and the 200-unit cap.
func TestSendFailsOnHTTPError(t *testing.T) {
	payload := strings.Repeat("中", 300)
	server, _ := startServer(t, http.StatusBadGateway, payload)
	result := New().Send(context.Background(), map[string]string{"url": server.URL, "secret": "k"},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false on 502")
	}
	if want := "Bark 返回 502：" + strings.Repeat("中", 200); result.Message != want {
		t.Errorf("Message rune count = %d, want the 200-unit cap after the status", len([]rune(result.Message)))
	}
	if result.Raw == nil || len([]rune(*result.Raw)) != 300 {
		t.Errorf("Raw rune count = %d, want 300 (under the 500 cap)", len([]rune(*result.Raw)))
	}
	if result.LatencyMS == nil {
		t.Error("LatencyMS = nil, want a measurement on the failure path too")
	}
}

// TestSendTruncatesRaw pins `text.slice(0, 500)`.
func TestSendTruncatesRaw(t *testing.T) {
	payload := strings.Repeat("x", 900)
	server, _ := startServer(t, http.StatusOK, payload)
	result := New().Send(context.Background(), map[string]string{"url": server.URL, "secret": "k"},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})
	if !result.Success {
		t.Fatalf("Success = false, want true (message %q)", result.Message)
	}
	if result.Raw == nil || len(*result.Raw) != 500 {
		t.Errorf("Raw length = %d, want 500", len(*result.Raw))
	}
}

// TestMissingSecret pins the only guard, which returns before withLatency and
// without touching the network.
func TestMissingSecret(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		_, _ = io.WriteString(w, `{"code":200}`)
	}))
	t.Cleanup(server.Close)

	result := New().Send(context.Background(), map[string]string{"url": server.URL},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false without a push key")
	}
	if result.Message != "缺少 Push Key" {
		t.Errorf("Message = %q, want 缺少 Push Key", result.Message)
	}
	if result.LatencyMS != nil {
		t.Error("LatencyMS is set, want nil: the guard returns outside withLatency")
	}
	if requests != 0 {
		t.Errorf("upstream requests = %d, want 0", requests)
	}
}

// TestTransportFailure pins the catch-block copy for an unreachable server.
func TestTransportFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	target := server.URL
	server.Close()

	result := New().Send(context.Background(), map[string]string{"url": target, "secret": "k"},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "Bark 发送失败：" + fetchFailedText; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw != nil {
		t.Errorf("Raw = %v, want nil: the catch branch returns no raw", *result.Raw)
	}
}

// TestTimeoutCopy pins Bark's own abort text, measured from AbortSignal.timeout
// and different from the AbortController text the other adapters report.
func TestTimeoutCopy(t *testing.T) {
	if got := transportFailure(context.DeadlineExceeded); got != "The operation was aborted due to timeout" {
		t.Errorf("transportFailure(deadline) = %q, want the AbortSignal.timeout copy", got)
	}
	if got := transportFailure(io.ErrUnexpectedEOF); got != fetchFailedText {
		t.Errorf("transportFailure(other) = %q, want %q", got, fetchFailedText)
	}
}

// TestInvalidURL pins the URL-parse copy: a bare host without a scheme never
// reaches the transport in Node (ERR_INVALID_URL).
func TestInvalidURL(t *testing.T) {
	result := New().Send(context.Background(), map[string]string{"url": "example.com", "secret": "k"},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})
	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "Bark 发送失败：" + failedToParseURLPrefix + "example.com/push"; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
}

// TestType pins the registry key.
func TestType(t *testing.T) {
	if got := New().Type(); got != channels.TypeBark {
		t.Errorf("Type() = %q, want %q", got, channels.TypeBark)
	}
}

// TestEncodeJSONMatchesStringify pins the JSON.stringify behaviours the port
// depends on: no HTML escaping, no trailing newline, declaration order.
func TestEncodeJSONMatchesStringify(t *testing.T) {
	url := "https://example.com/x"
	encoded, err := encodeJSON(pushBody{Title: "a<b>&c", Body: "中文", URL: &url, DeviceKey: "k"})
	if err != nil {
		t.Fatalf("encodeJSON: %v", err)
	}
	if want := `{"title":"a<b>&c","body":"中文","url":"https://example.com/x","device_key":"k"}`; string(encoded) != want {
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
		{"a😀b", 2, "a"},
		{"a😀b", 3, "a😀"},
	}
	for _, testCase := range cases {
		if got := truncate(testCase.in, testCase.limit); got != testCase.want {
			t.Errorf("truncate(%q, %d) = %q, want %q", testCase.in, testCase.limit, got, testCase.want)
		}
	}
}

// TestItoa pins the status rendering used inside the failure copy.
func TestItoa(t *testing.T) {
	cases := map[int]string{0: "0", 7: "7", 200: "200", 502: "502"}
	for status, want := range cases {
		if got := itoa(status); got != want {
			t.Errorf("itoa(%d) = %q, want %q", status, got, want)
		}
	}
}
