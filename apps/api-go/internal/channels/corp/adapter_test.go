package corp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

// str returns a pointer to value for the optional Message fields.
func str(value string) *string { return &value }

func newAdapter() *adapter { return New().(*adapter) }

type received struct {
	method      string
	contentType string
	body        string
	requests    int
}

// serve records the requests it receives and replies with status/body.
func serve(t *testing.T, status int, body string) (*httptest.Server, *received) {
	t.Helper()
	captured := &received{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		captured.requests++
		captured.method = r.Method
		captured.contentType = r.Header.Get("content-type")
		captured.body = string(payload)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server, captured
}

func TestTypeMatchesRegistryConstant(t *testing.T) {
	if got := newAdapter().Type(); got != channels.TypeCorp {
		t.Fatalf("Type() = %q, want %q", got, channels.TypeCorp)
	}
	if got := newAdapter().Type(); got != "corp" {
		t.Fatalf("Type() = %q, want the wire value \"corp\"", got)
	}
}

func TestSendMissingWebhookURL(t *testing.T) {
	result := newAdapter().Send(context.Background(), map[string]string{}, channels.Message{}, channels.SendContext{})
	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "缺少 Webhook 地址，请在通道设置中补全"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	// Returned before withLatency, so latencyMs is undefined rather than 0.
	if result.LatencyMS != nil {
		t.Fatalf("LatencyMS = %d, want nil", *result.LatencyMS)
	}
	if result.Raw != nil {
		t.Fatalf("Raw = %q, want nil", *result.Raw)
	}
}

func TestSendBlankURLCountsAsMissing(t *testing.T) {
	// `!cfg.url?.trim()`: whitespace-only counts as absent.
	result := newAdapter().Send(context.Background(), map[string]string{"url": "   "}, channels.Message{}, channels.SendContext{})
	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "缺少 Webhook 地址，请在通道设置中补全"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
}

func TestSendMarkdownPayload(t *testing.T) {
	server, captured := serve(t, http.StatusOK, `{"errcode":0,"errmsg":"ok"}`)
	result := newAdapter().Send(context.Background(), map[string]string{
		"url": server.URL,
	}, channels.Message{
		Title:   str("标题"),
		Content: str("正文"),
		URL:     str("https://example.com"),
	}, channels.SendContext{})

	if !result.Success {
		t.Fatalf("Success = false, Message = %q", result.Message)
	}
	if captured.method != http.MethodPost {
		t.Fatalf("method = %q, want POST", captured.method)
	}
	if captured.contentType != "application/json" {
		t.Fatalf("content-type = %q, want application/json", captured.contentType)
	}
	// renderText joins title, body and url with newlines; the payload is
	// compact JSON in Node's key insertion order.
	want := `{"msgtype":"markdown","markdown":{"content":"标题\n正文\nhttps://example.com"}}`
	if captured.body != want {
		t.Fatalf("body = %q, want %q", captured.body, want)
	}
	if result.Raw == nil || *result.Raw != `{"errcode":0,"errmsg":"ok"}` {
		t.Fatalf("Raw = %v, want the response body", result.Raw)
	}
	if result.LatencyMS == nil {
		t.Fatal("LatencyMS = nil, want a measurement")
	}
}

func TestSendMentionListDowngradesToText(t *testing.T) {
	// `mentioned.split('|').map(trim).filter(Boolean)`: blanks dropped, order kept.
	server, captured := serve(t, http.StatusOK, `{"errcode":0}`)
	result := newAdapter().Send(context.Background(), map[string]string{
		"url":       server.URL,
		"mentioned": "  alice | bob |  ",
	}, channels.Message{Content: str("正文")}, channels.SendContext{})

	if !result.Success {
		t.Fatalf("Success = false, Message = %q", result.Message)
	}
	want := `{"msgtype":"text","text":{"content":"正文","mentioned_list":["alice","bob"]}}`
	if captured.body != want {
		t.Fatalf("body = %q, want %q", captured.body, want)
	}
}

func TestSendBlankMentionStaysMarkdown(t *testing.T) {
	// `mentionedList.length` is 0 after filtering, so the markdown branch wins.
	server, captured := serve(t, http.StatusOK, `{"errcode":0}`)
	result := newAdapter().Send(context.Background(), map[string]string{
		"url":       server.URL,
		"mentioned": " | ",
	}, channels.Message{Content: str("正文")}, channels.SendContext{})

	if !result.Success {
		t.Fatalf("Success = false, Message = %q", result.Message)
	}
	want := `{"msgtype":"markdown","markdown":{"content":"正文"}}`
	if captured.body != want {
		t.Fatalf("body = %q, want %q", captured.body, want)
	}
}

func TestSendEscapesLikeJSONStringify(t *testing.T) {
	server, captured := serve(t, http.StatusOK, `{"errcode":0}`)
	result := newAdapter().Send(context.Background(), map[string]string{
		"url": server.URL,
	}, channels.Message{
		// Quote, backslash, newline, tab and a raw control byte, plus characters
		// encoding/json would escape but JSON.stringify does not (<, >, &).
		Content: str("a\"b\\c\nd\te\u0001f<g>&h"),
	}, channels.SendContext{})

	if !result.Success {
		t.Fatalf("Success = false, Message = %q", result.Message)
	}
	want := `{"msgtype":"markdown","markdown":{"content":"a\"b\\c\nd\te\u0001f<g>&h"}}`
	if captured.body != want {
		t.Fatalf("body = %q, want %q", captured.body, want)
	}
}

func TestSendRenderTextModes(t *testing.T) {
	cases := []struct {
		name string
		msg  channels.Message
		want string
	}{
		{
			name: "description falls back when content absent",
			msg:  channels.Message{Description: str("D")},
			want: `{"msgtype":"markdown","markdown":{"content":"D"}}`,
		},
		{
			name: "empty content beats description",
			msg:  channels.Message{Content: str(""), Description: str("D")},
			want: `{"msgtype":"markdown","markdown":{"content":""}}`,
		},
		{
			name: "code mode fences the body",
			msg:  channels.Message{Content: str("C"), RenderMode: channels.RenderCode},
			// Backticks are not escaped by JSON.stringify; only the newlines are.
			want: "{\"msgtype\":\"markdown\",\"markdown\":{\"content\":\"```\\nC\\n```\"}}",
		},
		{
			name: "code mode with empty body is not fenced",
			msg:  channels.Message{Content: str(""), RenderMode: channels.RenderCode, Description: str("")},
			want: `{"msgtype":"markdown","markdown":{"content":""}}`,
		},
		{
			name: "raw mode is not special-cased",
			msg:  channels.Message{Content: str("C"), RenderMode: channels.RenderRaw},
			want: `{"msgtype":"markdown","markdown":{"content":"C"}}`,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server, captured := serve(t, http.StatusOK, `{"errcode":0}`)
			result := newAdapter().Send(context.Background(), map[string]string{"url": server.URL}, testCase.msg, channels.SendContext{})
			if !result.Success {
				t.Fatalf("Success = false, Message = %q", result.Message)
			}
			if captured.body != testCase.want {
				t.Fatalf("body = %q, want %q", captured.body, testCase.want)
			}
		})
	}
}

func TestSendErrcodeFailure(t *testing.T) {
	server, _ := serve(t, http.StatusOK, `{"errcode":93000,"errmsg":"invalid webhook url"}`)
	result := newAdapter().Send(context.Background(), map[string]string{
		"url": server.URL,
	}, channels.Message{Content: str("C")}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false for a non-zero errcode")
	}
	want := `企业微信群机器人返回错误：{"errcode":93000,"errmsg":"invalid webhook url"}`
	if result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw == nil || *result.Raw != `{"errcode":93000,"errmsg":"invalid webhook url"}` {
		t.Fatalf("Raw = %v, want the response body", result.Raw)
	}
	if result.LatencyMS == nil {
		t.Fatal("LatencyMS = nil, want a measurement on failure too")
	}
}

func TestSendErrcodeUndefinedFails(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		// `?` short-circuits on every non-object JSON value.
		{"json object without errcode", `{"errmsg":"ok"}`},
		{"errcode as string", `{"errcode":"0"}`},
		{"json null", `null`},
		{"json array", `[]`},
		{"non-json body", `ok`},
		{"empty body", ``},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server, _ := serve(t, http.StatusOK, testCase.body)
			result := newAdapter().Send(context.Background(), map[string]string{"url": server.URL}, channels.Message{}, channels.SendContext{})
			if result.Success {
				t.Fatalf("Success = true, want false for body %q", testCase.body)
			}
			want := "企业微信群机器人返回错误：" + testCase.body
			if result.Message != want {
				t.Fatalf("Message = %q, want %q", result.Message, want)
			}
			if result.Raw == nil || *result.Raw != testCase.body {
				t.Fatalf("Raw = %v, want %q (an empty pointer is still a pointer)", result.Raw, testCase.body)
			}
		})
	}
}

func TestSendTruncatesMessageAndRaw(t *testing.T) {
	// slice(0,200) for the message, slice(0,500) for raw, both in UTF-16 units.
	body := strings.Repeat("汉", 600)
	server, _ := serve(t, http.StatusOK, body)
	result := newAdapter().Send(context.Background(), map[string]string{"url": server.URL}, channels.Message{}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false")
	}
	want := "企业微信群机器人返回错误：" + strings.Repeat("汉", 200)
	if result.Message != want {
		t.Fatalf("Message runes = %d, want %d", len([]rune(result.Message)), len([]rune(want)))
	}
	if got := len(utf16.Encode([]rune(*result.Raw))); got != 500 {
		t.Fatalf("raw UTF-16 units = %d, want 500", got)
	}
}

func TestSendTransportError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := server.URL
	server.Close()

	result := newAdapter().Send(context.Background(), map[string]string{"url": url}, channels.Message{}, channels.SendContext{})
	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "企业微信群机器人发送失败：fetch failed"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw != nil {
		t.Fatalf("Raw = %v, want nil on a transport error", result.Raw)
	}
	if result.LatencyMS == nil {
		t.Fatal("LatencyMS = nil, want a measurement")
	}
}

func TestSendTimeoutError(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})

	custom := &adapter{client: &http.Client{Timeout: 50 * time.Millisecond}}
	result := custom.Send(context.Background(), map[string]string{"url": server.URL}, channels.Message{}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "企业微信群机器人发送失败：The operation was aborted due to timeout"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
}

func TestSendUnparseableURL(t *testing.T) {
	result := newAdapter().Send(context.Background(), map[string]string{"url": "nope"}, channels.Message{}, channels.SendContext{})
	if result.Success {
		t.Fatal("Success = true, want false")
	}
	// The URL passes missingConfigMessage (!cfg.url is false) and fails inside the
	// withLatency closure, so latencyMs is present here — unlike the missing case.
	if want := "企业微信群机器人发送失败：Failed to parse URL from nope"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	if result.LatencyMS == nil {
		t.Fatal("LatencyMS = nil, want a measurement")
	}
}

func TestSendIgnoresOverrideTo(t *testing.T) {
	// CorpAdapter.send reads only (cfg, msg); the @mention comes from cfg.mentioned.
	// A per-message override must therefore not change the payload.
	server, captured := serve(t, http.StatusOK, `{"errcode":0}`)
	result := newAdapter().Send(context.Background(), map[string]string{
		"url":       server.URL,
		"mentioned": "alice",
	}, channels.Message{Content: str("C")}, channels.SendContext{OverrideTo: str("bob")})

	if !result.Success {
		t.Fatalf("Success = false, Message = %q", result.Message)
	}
	want := `{"msgtype":"text","text":{"content":"C","mentioned_list":["alice"]}}`
	if captured.body != want {
		t.Fatalf("body = %q, want %q", captured.body, want)
	}
}
