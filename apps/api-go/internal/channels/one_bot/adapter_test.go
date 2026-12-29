package one_bot

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/channelutil"
)

// capturedRequest is what the fake OneBot server recorded for the assertions.
type capturedRequest struct {
	method        string
	path          string
	contentType   string
	authorization string
	body          map[string]any
	rawBody       string
}

// startServer returns a fake OneBot HTTP API that answers with status/payload
// and hands the captured request back through the returned channel.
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
			method:        r.Method,
			path:          r.URL.Path,
			contentType:   r.Header.Get("Content-Type"),
			authorization: r.Header.Get("Authorization"),
			body:          body,
			rawBody:       string(raw),
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(server.Close)
	return server, captured
}

func stringPtr(s string) *string { return &s }

// TestSendPrivate pins the private branch: POST <base>/send_msg with a string
// user_id (leading zeros survive), the rendered text and auto_escape false.
func TestSendPrivate(t *testing.T) {
	server, captured := startServer(t, http.StatusOK, `{"status":"ok","retcode":0,"data":{"message_id":1}}`)
	result := New().Send(context.Background(), map[string]string{
		"url":        server.URL,
		"account_id": "0123456",
		"secret":     "tok",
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
	if request.path != "/send_msg" {
		t.Errorf("path = %q, want /send_msg", request.path)
	}
	if request.contentType != "application/json" {
		t.Errorf("content-type = %q, want application/json", request.contentType)
	}
	if request.authorization != "Bearer tok" {
		t.Errorf("authorization = %q, want Bearer tok", request.authorization)
	}
	if got := request.body["message_type"]; got != "private" {
		t.Errorf("body.message_type = %#v, want private", got)
	}
	if got := request.body["user_id"]; got != "0123456" {
		t.Errorf("body.user_id = %#v, want the string 0123456 (leading zeros kept)", got)
	}
	if got := request.body["message"]; got != "标题\n正文\nhttps://example.com/x" {
		t.Errorf("body.message = %#v, want title/body/url joined with newlines", got)
	}
	if got := request.body["auto_escape"]; got != false {
		t.Errorf("body.auto_escape = %#v, want false", got)
	}
	for index, member := range []string{"message_type", "user_id", "message", "auto_escape"} {
		previous := 0
		if index > 0 {
			previous = strings.Index(request.rawBody, `"`+[]string{"message_type", "user_id", "message", "auto_escape"}[index-1]+`"`)
		}
		if strings.Index(request.rawBody, `"`+member+`"`) < previous {
			t.Errorf("body member order = %s, want message_type, user_id, message, auto_escape", request.rawBody)
		}
	}
	if result.Raw == nil || *result.Raw != `{"status":"ok","retcode":0,"data":{"message_id":1}}` {
		t.Errorf("Raw = %v, want the upstream body", result.Raw)
	}
	if result.LatencyMS == nil {
		t.Error("LatencyMS = nil, want a measurement for every attempted send")
	}
}

// TestSendGroup pins the group branch: message_type 'group' and a *numeric*
// group_id from Number(accountId).
func TestSendGroup(t *testing.T) {
	server, captured := startServer(t, http.StatusOK, `{"retcode":0}`)
	result := New().Send(context.Background(), map[string]string{
		"url":         server.URL + "/",
		"account_id":  " 987654 ",
		"target_type": "group",
	}, channels.Message{Content: stringPtr("群消息")}, channels.SendContext{})

	if !result.Success {
		t.Fatalf("Success = false, want true (message %q)", result.Message)
	}
	request := <-captured
	if got := request.body["message_type"]; got != "group" {
		t.Errorf("body.message_type = %#v, want group", got)
	}
	if got, ok := request.body["group_id"].(float64); !ok || got != 987654 {
		t.Errorf("body.group_id = %#v, want the number 987654", request.body["group_id"])
	}
	if _, present := request.body["user_id"]; present {
		t.Errorf("body.user_id is present (%s), want the group branch to omit it", request.rawBody)
	}
	if got := request.body["message"]; got != "群消息" {
		t.Errorf("body.message = %#v, want 群消息", got)
	}
	if len(request.body) != 4 {
		t.Errorf("body has %d members (%s), want exactly 4", len(request.body), request.rawBody)
	}
	// No secret configured: the JS adds no authorization member at all.
	if request.authorization != "" {
		t.Errorf("authorization = %q, want absent without a secret", request.authorization)
	}
}

// TestSendMsgSuffix pins the `/send_msg` rule: a base that already ends with it
// is not appended twice, and trailing slashes are trimmed first.
func TestSendMsgSuffix(t *testing.T) {
	cases := []struct {
		base string
		want string
	}{
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080/send_msg"},
		{"http://127.0.0.1:8080/", "http://127.0.0.1:8080/send_msg"},
		{"http://127.0.0.1:8080///", "http://127.0.0.1:8080/send_msg"},
		{"http://127.0.0.1:8080/send_msg", "http://127.0.0.1:8080/send_msg"},
		{"http://127.0.0.1:8080/send_msg/", "http://127.0.0.1:8080/send_msg"},
		{"https://bot.example.com/onebot", "https://bot.example.com/onebot/send_msg"},
	}
	for _, testCase := range cases {
		if got := sendURL(testCase.base); got != testCase.want {
			t.Errorf("sendURL(%q) = %q, want %q", testCase.base, got, testCase.want)
		}
	}
}

// TestOverrideTo pins `ctx.overrideTo?.trim() || cfg.account_id?.trim()`.
func TestOverrideTo(t *testing.T) {
	cases := []struct {
		name     string
		override *string
		want     string
	}{
		{"override wins", stringPtr("  555  "), "555"},
		{"blank override falls back", stringPtr("  "), "12345"},
		{"absent override falls back", nil, "12345"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server, captured := startServer(t, http.StatusOK, `{"retcode":0}`)
			result := New().Send(context.Background(), map[string]string{"url": server.URL, "account_id": "12345"},
				channels.Message{Content: stringPtr("hi")}, channels.SendContext{OverrideTo: testCase.override})
			if !result.Success {
				t.Fatalf("Success = false, want true (%q)", result.Message)
			}
			if got := (<-captured).body["user_id"]; got != testCase.want {
				t.Errorf("user_id = %#v, want %q", got, testCase.want)
			}
		})
	}
}

// TestMissingConfig pins the schema-order message, including the single-field
// rendering and the fact that no request is made.
func TestMissingConfig(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		_, _ = io.WriteString(w, `{"retcode":0}`)
	}))
	t.Cleanup(server.Close)

	cases := []struct {
		name string
		cfg  map[string]string
		want string
	}{
		{
			name: "both missing",
			cfg:  map[string]string{"secret": "tok"},
			want: "缺少 OneBot 服务地址、QQ 号 / 群号，请在通道设置中补全",
		},
		{
			name: "only url missing",
			cfg:  map[string]string{"account_id": "1"},
			want: "缺少 OneBot 服务地址，请在通道设置中补全",
		},
		{
			name: "only account missing",
			cfg:  map[string]string{"url": server.URL},
			want: "缺少 QQ 号 / 群号，请在通道设置中补全",
		},
		{
			name: "whitespace values are missing",
			cfg:  map[string]string{"url": "  ", "account_id": "  "},
			want: "缺少 OneBot 服务地址、QQ 号 / 群号，请在通道设置中补全",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			result := New().Send(context.Background(), testCase.cfg, channels.Message{Content: stringPtr("hi")}, channels.SendContext{})
			if result.Success {
				t.Fatal("Success = true, want false")
			}
			if result.Message != testCase.want {
				t.Errorf("Message = %q, want %q", result.Message, testCase.want)
			}
			if result.LatencyMS != nil {
				t.Error("LatencyMS is set, want nil: the check runs before withLatency")
			}
		})
	}
	if requests != 0 {
		t.Errorf("upstream requests = %d, want 0", requests)
	}
}

// TestRenderText pins renderText, the only place renderMode matters: an empty
// mode means markdown (no fence), and only 'code' fences the body.
func TestRenderText(t *testing.T) {
	cases := []struct {
		name    string
		message channels.Message
		want    string
	}{
		{
			name:    "empty mode is markdown",
			message: channels.Message{Title: stringPtr("t"), Content: stringPtr("c"), RenderMode: ""},
			want:    "t\nc",
		},
		{
			name:    "explicit markdown",
			message: channels.Message{Title: stringPtr("t"), Content: stringPtr("c"), RenderMode: channels.RenderMarkdown},
			want:    "t\nc",
		},
		{
			name:    "code fences the body",
			message: channels.Message{Title: stringPtr("t"), Content: stringPtr("c"), RenderMode: channels.RenderCode},
			want:    "t\n```\nc\n```",
		},
		{
			name:    "code with empty body does not fence",
			message: channels.Message{Title: stringPtr("t"), RenderMode: channels.RenderCode},
			want:    "t",
		},
		{
			name:    "raw behaves like markdown",
			message: channels.Message{Title: stringPtr("t"), Content: stringPtr("c"), RenderMode: channels.RenderRaw},
			want:    "t\nc",
		},
		{
			name:    "description is the fallback body",
			message: channels.Message{Description: stringPtr("d")},
			want:    "d",
		},
		{
			name:    "empty parts are filtered",
			message: channels.Message{Title: stringPtr(""), Content: stringPtr(""), URL: stringPtr("")},
			want:    "",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := channelutil.RenderText(testCase.message); got != testCase.want {
				t.Errorf("renderText = %q, want %q", got, testCase.want)
			}
		})
	}
}

// TestSendFailsOnRetcode pins the success predicate: HTTP 200 alone is not
// enough, retcode must be the number 0.
func TestSendFailsOnRetcode(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		want    string
	}{
		{
			name:    "message member wins",
			payload: `{"status":"failed","retcode":100,"message":"bad token","wording":"令牌错误"}`,
			want:    "QQ（OneBot）返回错误：bad token",
		},
		{
			name:    "wording is the fallback",
			payload: `{"retcode":1404,"wording":"群不存在"}`,
			want:    "QQ（OneBot）返回错误：群不存在",
		},
		{
			name:    "retcode as string is not zero",
			payload: `{"retcode":"0"}`,
			want:    "QQ（OneBot）返回错误：" + `{"retcode":"0"}`,
		},
		{
			name:    "retcode null is not zero",
			payload: `{"retcode":null}`,
			want:    "QQ（OneBot）返回错误：" + `{"retcode":null}`,
		},
		{
			name:    "absent retcode falls back to the body",
			payload: `{"status":"ok"}`,
			want:    "QQ（OneBot）返回错误：" + `{"status":"ok"}`,
		},
		{
			name:    "unparsable body falls back to the body",
			payload: `not json`,
			want:    "QQ（OneBot）返回错误：not json",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server, _ := startServer(t, http.StatusOK, testCase.payload)
			result := New().Send(context.Background(), map[string]string{"url": server.URL, "account_id": "1"},
				channels.Message{Content: stringPtr("hi")}, channels.SendContext{})
			if result.Success {
				t.Fatalf("Success = true, want false (%s)", testCase.payload)
			}
			if result.Message != testCase.want {
				t.Errorf("Message = %q, want %q", result.Message, testCase.want)
			}
		})
	}
}

// TestEmptyMessageMemberWins pins the `??` semantics: an empty message member is
// present, so it wins over wording and over the body excerpt (the detail is
// empty), even though the rendered copy then ends after the colon.
func TestEmptyMessageMemberWins(t *testing.T) {
	server, _ := startServer(t, http.StatusOK, `{"retcode":1,"message":"","wording":"被忽略"}`)
	result := New().Send(context.Background(), map[string]string{"url": server.URL, "account_id": "1"},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})
	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "QQ（OneBot）返回错误："; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
}

// TestSendFailsOnHTTPError pins that a non-200 status fails even with retcode 0,
// and that the detail still comes from the parsed members.
func TestSendFailsOnHTTPError(t *testing.T) {
	payload := `{"status":"failed","retcode":0,"message":"unauthorized"}`
	server, _ := startServer(t, http.StatusUnauthorized, payload)
	result := New().Send(context.Background(), map[string]string{"url": server.URL, "account_id": "1"},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false on 401")
	}
	if want := "QQ（OneBot）返回错误：unauthorized"; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw == nil || *result.Raw != payload {
		t.Errorf("Raw = %v, want %q", result.Raw, payload)
	}
	if result.LatencyMS == nil {
		t.Error("LatencyMS = nil, want a measurement on the failure path too")
	}
}

// TestDetailCap pins the 200-unit cap on the body-excerpt fallback.
func TestDetailCap(t *testing.T) {
	payload := strings.Repeat("中", 400)
	server, _ := startServer(t, http.StatusOK, payload)
	result := New().Send(context.Background(), map[string]string{"url": server.URL, "account_id": "1"},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})
	if result.Success {
		t.Fatal("Success = true, want false")
	}
	detail := strings.TrimPrefix(result.Message, "QQ（OneBot）返回错误：")
	if got := len([]rune(detail)); got != errorLimit {
		t.Errorf("detail rune count = %d, want %d", got, errorLimit)
	}
}

// TestTransportFailure pins the catch-block copy for an unreachable OneBot.
func TestTransportFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	target := server.URL
	server.Close()

	result := New().Send(context.Background(), map[string]string{"url": target, "account_id": "1"},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})
	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "QQ（OneBot）发送失败：" + fetchFailedText; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw != nil {
		t.Errorf("Raw = %v, want nil: the catch branch returns no raw", *result.Raw)
	}
}

// TestNumberSemantics pins `Number(accountId)` as the JSON group_id.
func TestNumberSemantics(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"123456", "123456"},
		{"0123456", "123456"},
		{" 42 ", "42"},
		{"", "0"},       // Number of the empty string is 0
		{"   ", "0"},    // Number of whitespace-only is 0
		{"abc", "null"}, // NaN serialises as null
		{"12.5", "12.5"},
		{"1e3", "1000"}, // exponent literals parse like JS
		{"Infinity", "null"},
	}
	for _, testCase := range cases {
		encoded, err := json.Marshal(jsNumberFromString(testCase.in))
		if err != nil {
			t.Fatalf("marshal %q: %v", testCase.in, err)
		}
		if string(encoded) != testCase.want {
			t.Errorf("Number(%q) marshals to %s, want %s", testCase.in, encoded, testCase.want)
		}
	}
}

// TestGroupIDNullWhenNotNumeric pins the practical consequence: a non-numeric
// account id reaches OneBot as JSON null rather than throwing.
func TestGroupIDNullWhenNotNumeric(t *testing.T) {
	server, captured := startServer(t, http.StatusOK, `{"retcode":0}`)
	result := New().Send(context.Background(), map[string]string{
		"url": server.URL, "account_id": "qq-abc", "target_type": "group",
	}, channels.Message{Content: stringPtr("hi")}, channels.SendContext{})
	if !result.Success {
		t.Fatalf("Success = false, want true (message %q)", result.Message)
	}
	request := <-captured
	if value, present := request.body["group_id"]; !present || value != nil {
		t.Errorf("body.group_id = %#v, want JSON null for a non-numeric id", value)
	}
}

// TestType pins the registry key.
func TestType(t *testing.T) {
	if got := New().Type(); got != channels.TypeOneBot {
		t.Errorf("Type() = %q, want %q", got, channels.TypeOneBot)
	}
}

// TestEncodeJSONMatchesStringify pins the JSON.stringify behaviours the port
// depends on: no HTML escaping, no trailing newline, declaration order.
func TestEncodeJSONMatchesStringify(t *testing.T) {
	encoded, err := encodeJSON(privateBody{
		MessageType: "private",
		UserID:      "1",
		Message:     "a<b>&c 中文",
		AutoEscape:  false,
	})
	if err != nil {
		t.Fatalf("encodeJSON: %v", err)
	}
	if want := `{"message_type":"private","user_id":"1","message":"a<b>&c 中文","auto_escape":false}`; string(encoded) != want {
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

// TestInvalidURL pins the URL-parse copy: a bare path never reaches the
// transport in Node (ERR_INVALID_URL).
func TestInvalidURL(t *testing.T) {
	result := New().Send(context.Background(), map[string]string{"url": "/relative", "account_id": "1"},
		channels.Message{Content: stringPtr("hi")}, channels.SendContext{})
	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "QQ（OneBot）发送失败：" + failedToParseURLPrefix + "/relative/send_msg"; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
}
