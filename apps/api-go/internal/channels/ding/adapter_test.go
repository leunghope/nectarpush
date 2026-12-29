package ding

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

// Every expected URL and body below was printed by the real Node adapter
// (apps/api/src/channels/ding/ding.adapter.ts) with Date.now frozen and fetch
// mocked, then pasted here verbatim — see docs/qa-evidence/go-migration/
// t4.2-b-run.txt for the transcript. They are byte-exact on purpose: the sign
// query parameter and the JSON key order both matter upstream.

const (
	fixedDingMillis = int64(1700000000123)
	dingSecret      = "SECtest123"
	dingWebhook     = "https://oapi.dingtalk.com/robot/send?access_token=abc"
	// signedDingQuery is what Node appends to dingWebhook for fixedDingMillis.
	signedDingQuery = "&timestamp=1700000000123&sign=evdVqagxBPBx5NCX3x%2BvYp1Vcj8mjZ96XVUN2WJ7jjc%3D"
)

func pointer(value string) *string { return &value }

func fixedClock() func() time.Time {
	return func() time.Time { return time.UnixMilli(fixedDingMillis) }
}

type upstreamRequest struct {
	RequestURI  string
	Method      string
	ContentType string
	Body        string
}

// newUpstream starts an httptest server (random port, never a fixed one) that
// records the single request it serves and replies with the given status/body.
func newUpstream(t *testing.T, status int, responseBody string) (*httptest.Server, func() upstreamRequest) {
	t.Helper()
	requests := make(chan upstreamRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading upstream request body: %v", err)
		}
		requests <- upstreamRequest{
			RequestURI:  r.RequestURI,
			Method:      r.Method,
			ContentType: r.Header.Get("content-type"),
			Body:        string(body),
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(responseBody))
	}))
	t.Cleanup(server.Close)
	return server, func() upstreamRequest {
		t.Helper()
		select {
		case request := <-requests:
			return request
		case <-time.After(5 * time.Second):
			t.Fatal("upstream received no request")
			return upstreamRequest{}
		}
	}
}

// TestSendMarkdownBodyMatchesNode covers the signed markdown shape with an
// @all mention, exactly as Node emits it.
func TestSendMarkdownBodyMatchesNode(t *testing.T) {
	server, takeRequest := newUpstream(t, http.StatusOK, `{"errcode":0,"errmsg":"ok"}`)

	sender := adapter{now: fixedClock()}
	result := sender.Send(context.Background(),
		map[string]string{configKeyURL: server.URL + "/robot/send?access_token=abc", configKeySecret: dingSecret},
		channels.Message{
			Title:       pointer("标题"),
			Description: pointer("描述"),
			Content:     pointer("内容"),
			URL:         pointer("https://example.com/x"),
		},
		channels.SendContext{OverrideTo: pointer("@all")},
	)

	request := takeRequest()
	if want := "/robot/send?access_token=abc" + signedDingQuery; request.RequestURI != want {
		t.Fatalf("signed URL mismatch\n got: %s\nwant: %s", request.RequestURI, want)
	}
	if request.Method != http.MethodPost {
		t.Errorf("method = %s, want POST", request.Method)
	}
	if request.ContentType != "application/json" {
		t.Errorf("content-type = %q, want application/json", request.ContentType)
	}
	wantBody := `{"msgtype":"markdown","markdown":{"title":"标题","text":"内容\n\n[查看详情](https://example.com/x)"},"at":{"isAtAll":true,"atMobiles":[]}}`
	if request.Body != wantBody {
		t.Fatalf("body mismatch\n got: %s\nwant: %s", request.Body, wantBody)
	}

	if !result.Success {
		t.Fatalf("Send failed: %s", result.Message)
	}
	if result.Raw == nil || *result.Raw != `{"errcode":0,"errmsg":"ok"}` {
		t.Errorf("raw = %v, want the response body", result.Raw)
	}
	if result.LatencyMS == nil || *result.LatencyMS < 0 {
		t.Errorf("latencyMs = %v, want a measurement", result.LatencyMS)
	}
}

// TestSendTextBodyMatchesNode covers the unsigned text shape: no secret leaves
// the URL untouched, a URL with "?" keeps it and appends "&", and the title is
// joined above the text.
func TestSendTextBodyMatchesNode(t *testing.T) {
	t.Run("signed URL with existing query", func(t *testing.T) {
		server, takeRequest := newUpstream(t, http.StatusOK, `{"errcode":0}`)

		result := adapter{now: fixedClock()}.Send(context.Background(),
			map[string]string{configKeyURL: server.URL + "/robot/send?access_token=abc", configKeySecret: dingSecret},
			channels.Message{Title: pointer("只标题"), Description: pointer("描述")},
			channels.SendContext{},
		)

		request := takeRequest()
		if want := "/robot/send?access_token=abc" + signedDingQuery; request.RequestURI != want {
			t.Fatalf("signed URL mismatch\n got: %s\nwant: %s", request.RequestURI, want)
		}
		wantBody := `{"msgtype":"text","text":{"content":"只标题\n描述"},"at":{"isAtAll":false,"atMobiles":[]}}`
		if request.Body != wantBody {
			t.Fatalf("body mismatch\n got: %s\nwant: %s", request.Body, wantBody)
		}
		if !result.Success || result.LatencyMS == nil {
			t.Fatalf("result = %+v, want success with latency", result)
		}
	})

	t.Run("no secret keeps the URL and uses ?", func(t *testing.T) {
		server, takeRequest := newUpstream(t, http.StatusOK, `{"errcode":0}`)

		adapter{now: func() time.Time { t.Fatal("clock must not be read without a secret"); return time.Time{} }}.Send(
			context.Background(),
			map[string]string{configKeyURL: server.URL + "/hook"},
			channels.Message{Title: pointer("T"), Description: pointer("D")},
			channels.SendContext{},
		)

		request := takeRequest()
		if want := "/hook"; request.RequestURI != want {
			t.Fatalf("request URI = %s, want untouched %s", request.RequestURI, want)
		}
	})
}

// TestSendTitleOnlyIsDuplicated pins a quirk of the Node text shape: when only
// a title exists it becomes both the prefix and the text, so the content is
// "只标题\n只标题". Verified against the real adapter.
func TestSendTitleOnlyIsDuplicated(t *testing.T) {
	server, takeRequest := newUpstream(t, http.StatusOK, `{"errcode":0}`)

	adapter{now: fixedClock()}.Send(context.Background(),
		map[string]string{configKeyURL: server.URL, configKeySecret: dingSecret},
		channels.Message{Title: pointer("只标题")},
		channels.SendContext{},
	)

	wantBody := `{"msgtype":"text","text":{"content":"只标题\n只标题"},"at":{"isAtAll":false,"atMobiles":[]}}`
	if body := takeRequest().Body; body != wantBody {
		t.Fatalf("body mismatch\n got: %s\nwant: %s", body, wantBody)
	}
}

// TestSendDoesNotHTMLEscape is the reason marshalJSON disables HTML escaping:
// JSON.stringify leaves <, > and & alone, and a URL usually contains &.
func TestSendDoesNotHTMLEscape(t *testing.T) {
	server, takeRequest := newUpstream(t, http.StatusOK, `{"errcode":0}`)

	adapter{now: fixedClock()}.Send(context.Background(),
		map[string]string{configKeyURL: server.URL, configKeySecret: dingSecret},
		channels.Message{Title: pointer("<b>&"), Content: pointer("x"), URL: pointer("https://e.com/?a=1&b=<2>")},
		channels.SendContext{},
	)

	wantBody := `{"msgtype":"markdown","markdown":{"title":"<b>&","text":"x\n\n[查看详情](https://e.com/?a=1&b=<2>)"},"at":{"isAtAll":false,"atMobiles":[]}}`
	if body := takeRequest().Body; body != wantBody {
		t.Fatalf("body mismatch\n got: %s\nwant: %s", body, wantBody)
	}
}

// TestSendMentionParsing covers the trim, @all and separator rules, including
// the full-width bar that is deliberately NOT a separator.
func TestSendMentionParsing(t *testing.T) {
	tests := []struct {
		name       string
		overrideTo *string
		wantAt     string
	}{
		{"trimmed @all", pointer("  @all  "), `{"isAtAll":true,"atMobiles":[]}`},
		{"empty string", pointer(""), `{"isAtAll":false,"atMobiles":[]}`},
		{"nil", nil, `{"isAtAll":false,"atMobiles":[]}`},
		{"mixed separators, full-width bar stays", pointer("13800000000|13900000000，14000000000,14100000000"), `{"isAtAll":false,"atMobiles":["13800000000","13900000000","14000000000","14100000000"]}`},
		{"full-width bar is not a separator", pointer("138，139｜140"), `{"isAtAll":false,"atMobiles":["138","139｜140"]}`},
		{"only separators yield an empty array", pointer("||，,"), `{"isAtAll":false,"atMobiles":[]}`},
		{"not exactly @all", pointer("@all,bot"), `{"isAtAll":false,"atMobiles":["@all","bot"]}`},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			at, err := json.Marshal(mentionTarget(test.overrideTo))
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(at) != test.wantAt {
				t.Fatalf("at = %s, want %s", at, test.wantAt)
			}
		})
	}
}

// TestSendEarlyExits: both guards return before any clock read, signing or HTTP
// call, and carry no latency or raw body.
func TestSendEarlyExits(t *testing.T) {
	tests := []struct {
		name        string
		cfg         map[string]string
		msg         channels.Message
		wantMessage string
	}{
		{"nil config", nil, channels.Message{Content: pointer("x")}, "缺少 Webhook 地址"},
		{"empty url", map[string]string{configKeyURL: ""}, channels.Message{Content: pointer("x")}, "缺少 Webhook 地址"},
		{"no text at all", map[string]string{configKeyURL: "unused"}, channels.Message{}, "消息内容为空"},
		{"empty content masks title", map[string]string{configKeyURL: "unused"}, channels.Message{Title: pointer("T"), Content: pointer("")}, "消息内容为空"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			sender := adapter{now: func() time.Time { t.Fatal("clock must not be read on an early exit"); return time.Time{} }}
			result := sender.Send(context.Background(), test.cfg, test.msg, channels.SendContext{})
			if result.Success || result.Message != test.wantMessage {
				t.Fatalf("result = %+v, want failure %q", result, test.wantMessage)
			}
			if result.LatencyMS != nil || result.Raw != nil {
				t.Errorf("early exit must not set latencyMs/raw: %+v", result)
			}
		})
	}
}

// TestSendWhitespaceTextIsNotEmpty pins `if (!text)`: a whitespace-only body is
// truthy in JavaScript and is sent untouched, so it must not be trimmed.
func TestSendWhitespaceTextIsNotEmpty(t *testing.T) {
	server, takeRequest := newUpstream(t, http.StatusOK, `{"errcode":0}`)

	senderWithClock().Send(context.Background(),
		map[string]string{configKeyURL: server.URL, configKeySecret: dingSecret},
		channels.Message{Description: pointer("   ")},
		channels.SendContext{},
	)

	wantBody := `{"msgtype":"text","text":{"content":"   "},"at":{"isAtAll":false,"atMobiles":[]}}`
	if body := takeRequest().Body; body != wantBody {
		t.Fatalf("body mismatch\n got: %s\nwant: %s", body, wantBody)
	}
}

func senderWithClock() adapter { return adapter{now: fixedClock()} }

// TestSendResponseVerdicts mirrors `errcode === 0` exactly: only a JSON number
// zero succeeds, regardless of the HTTP status; a missing, null, string or
// non-object body fails and is echoed with the 钉钉返回错误 prefix.
func TestSendResponseVerdicts(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		body        string
		wantSuccess bool
		wantMessage string
	}{
		{"errcode zero", http.StatusOK, `{"errcode":0}`, true, ""},
		{"errcode zero with 500 status still succeeds", http.StatusInternalServerError, `{"errcode":0}`, true, ""},
		{"errcode nonzero", http.StatusOK, `{"errcode":310000,"errmsg":"sign not match"}`, false, `钉钉返回错误：{"errcode":310000,"errmsg":"sign not match"}`},
		{"errcode string zero is not zero", http.StatusOK, `{"errcode":"0"}`, false, `钉钉返回错误：{"errcode":"0"}`},
		{"errcode null", http.StatusOK, `{"errcode":null}`, false, `钉钉返回错误：{"errcode":null}`},
		{"body null", http.StatusOK, `null`, false, `钉钉返回错误：null`},
		{"body not json", http.StatusInternalServerError, `oops`, false, `钉钉返回错误：oops`},
		{"body array", http.StatusOK, `[0]`, false, `钉钉返回错误：[0]`},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server, _ := newUpstream(t, test.status, test.body)

			result := senderWithClock().Send(context.Background(),
				map[string]string{configKeyURL: server.URL, configKeySecret: dingSecret},
				channels.Message{Content: pointer("x")},
				channels.SendContext{},
			)

			if result.Success != test.wantSuccess {
				t.Fatalf("success = %v, want %v (message %q)", result.Success, test.wantSuccess, result.Message)
			}
			if test.wantMessage != "" && result.Message != test.wantMessage {
				t.Fatalf("message = %q, want %q", result.Message, test.wantMessage)
			}
			if result.LatencyMS == nil {
				t.Error("latencyMs must be set once HTTP completed")
			}
			if result.Raw == nil || *result.Raw != test.body {
				t.Errorf("raw = %v, want body %q", result.Raw, test.body)
			}
		})
	}
}

// TestSendTruncatesLikeJavaScriptSlice: raw is cut to 500 UTF-16 code units and
// the error message to 200, both with Node's String.slice semantics.
func TestSendTruncatesLikeJavaScriptSlice(t *testing.T) {
	const verbose = 600
	server, _ := newUpstream(t, http.StatusInternalServerError, strings.Repeat("x", verbose))

	result := senderWithClock().Send(context.Background(),
		map[string]string{configKeyURL: server.URL, configKeySecret: dingSecret},
		channels.Message{Content: pointer("x")},
		channels.SendContext{},
	)

	if result.Success {
		t.Fatal("expected failure for a 600-character non-JSON body")
	}
	if want := returnedErrorPrefix + strings.Repeat("x", messageLimit); result.Message != want {
		t.Fatalf("message = %d characters, want prefix plus %d", len(result.Message), messageLimit)
	}
	if result.Raw == nil {
		t.Fatal("raw must be set")
	}
	if want := strings.Repeat("x", rawLimit); *result.Raw != want {
		t.Fatalf("raw length = %d, want %d", len(*result.Raw), rawLimit)
	}
}

// TestSendTransportFailures pins Node's e.message text, which becomes part of
// the user-visible failure message.
func TestSendTransportFailures(t *testing.T) {
	tests := []struct {
		name        string
		url         func(t *testing.T) string
		secret      string
		wantMessage string
	}{
		{
			name: "connection refused becomes fetch failed",
			url: func(t *testing.T) string {
				t.Helper()
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatalf("listen: %v", err)
				}
				address := listener.Addr().String()
				// Close immediately: the port is released and nothing listens,
				// so the dial is refused. No fixed port is involved.
				if err := listener.Close(); err != nil {
					t.Fatalf("close listener: %v", err)
				}
				return "http://" + address + "/hook"
			},
			secret:      dingSecret,
			wantMessage: "钉钉发送失败：fetch failed",
		},
		{
			// Node signs first and then hands the signed string to fetch, so a
			// parse failure quotes the URL *with* the appended query when a
			// secret is configured (verified against the real adapter).
			name:        "unparseable url keeps Node's TypeError text without secret",
			url:         func(*testing.T) string { return "not a url" },
			wantMessage: "钉钉发送失败：Failed to parse URL from not a url",
		},
		{
			name:        "unparseable url quotes the signed url when a secret is set",
			url:         func(*testing.T) string { return "not a url" },
			secret:      dingSecret,
			wantMessage: "钉钉发送失败：Failed to parse URL from not a url?timestamp=1700000000123&sign=evdVqagxBPBx5NCX3x%2BvYp1Vcj8mjZ96XVUN2WJ7jjc%3D",
		},
		{
			name:        "relative url is rejected by the WHATWG parser",
			url:         func(*testing.T) string { return "//example.com/x" },
			wantMessage: "钉钉发送失败：Failed to parse URL from //example.com/x",
		},
		{
			name:        "relative url with secret quotes the signed url",
			url:         func(*testing.T) string { return "//example.com/x" },
			secret:      dingSecret,
			wantMessage: "钉钉发送失败：Failed to parse URL from //example.com/x?timestamp=1700000000123&sign=evdVqagxBPBx5NCX3x%2BvYp1Vcj8mjZ96XVUN2WJ7jjc%3D",
		},
		{
			name:        "ftp is parsed but unsupported by fetch",
			url:         func(*testing.T) string { return "ftp://example.com/x" },
			secret:      dingSecret,
			wantMessage: "钉钉发送失败：fetch failed",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := map[string]string{configKeyURL: test.url(t)}
			if test.secret != "" {
				config[configKeySecret] = test.secret
			}
			result := senderWithClock().Send(context.Background(),
				config,
				channels.Message{Content: pointer("x")},
				channels.SendContext{},
			)
			if result.Success {
				t.Fatal("expected failure")
			}
			if result.Message != test.wantMessage {
				t.Fatalf("message = %q, want %q", result.Message, test.wantMessage)
			}
			if result.Raw != nil {
				t.Errorf("raw must stay nil on a transport failure, got %v", *result.Raw)
			}
			if result.LatencyMS == nil {
				t.Error("latencyMs should still be reported")
			}
		})
	}
}

// TestTruncateUTF16MatchesJavaScriptSlice pins the code-unit rule, including
// the surrogate-pair boundary (Go strings cannot hold a lone surrogate, so the
// slice steps back to the last whole rune).
func TestTruncateUTF16MatchesJavaScriptSlice(t *testing.T) {
	tests := []struct {
		input string
		limit int
		want  string
	}{
		{"01234567890123456789abc", 20, "01234567890123456789"},
		{"短", 20, "短"},
		{"😀😀", 1, ""},   // slice(0,1) would be half a surrogate pair
		{"😀😀", 2, "😀"},  // one whole astral character
		{"a😀b", 2, "a"}, // boundary lands inside the pair
		{"a😀b", 3, "a😀"},
		{"", 5, ""},
		{"x", 0, ""},
	}
	for _, test := range tests {
		if got := truncateUTF16(test.input, test.limit); got != test.want {
			t.Errorf("truncateUTF16(%q, %d) = %q, want %q", test.input, test.limit, got, test.want)
		}
	}
}

// TestErrcodeIsZero covers the JSON-number rule directly.
func TestErrcodeIsZero(t *testing.T) {
	tests := []struct {
		body string
		want bool
	}{
		{`{"errcode":0}`, true},
		{`{"errcode":0.0}`, true},
		{`{"errcode":-0}`, true},
		{`{"errcode":1}`, false},
		{`{"errcode":"0"}`, false},
		{`{"errcode":null}`, false},
		{`{}`, false},
		{`null`, false},
		{`not json`, false},
	}
	for _, test := range tests {
		if got := errcodeIsZero(test.body); got != test.want {
			t.Errorf("errcodeIsZero(%s) = %v, want %v", test.body, got, test.want)
		}
	}
}
