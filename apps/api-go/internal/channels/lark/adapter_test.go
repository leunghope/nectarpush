package lark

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

// Every expected body below is the literal output of the real Node adapter
// (apps/api/src/channels/lark/lark.adapter.ts) with Date.now frozen at
// 1700000000 s and fetch mocked; see docs/qa-evidence/go-migration/
// t4.2-b-run.txt. The signing members sit inside the JSON body — unlike
// DingTalk there is no query string and therefore no percent-encoding.

const (
	fixedLarkSeconds = int64(1700000000)
	larkSecret       = "lark-secret"
	larkWebhookPath  = "/open-apis/bot/v2/hook/abc"
	// larkSignedTail is appended by the adapter when a secret is configured.
	larkSignedTail = `,"timestamp":"1700000000","sign":"3K5KZdokND8ZKOA4MeLzCyzrEdEQGLkyTnklgWvOFGY="}`
)

func pointer(value string) *string { return &value }

func fixedClock() func() time.Time {
	return func() time.Time { return time.Unix(fixedLarkSeconds, 0) }
}

func senderWithClock() adapter { return adapter{now: fixedClock()} }

type upstreamRequest struct {
	RequestURI  string
	Method      string
	ContentType string
	Body        string
}

// newUpstream serves exactly one request from a random loopback port and
// records it, so no fixed port is ever bound.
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

// TestSendInteractiveCardMatchesNode is the reference case: a card holding one
// lark_md div, a single newline before the link, and the signature appended to
// the body with the webhook URL left untouched.
func TestSendInteractiveCardMatchesNode(t *testing.T) {
	server, takeRequest := newUpstream(t, http.StatusOK, `{"code":0,"msg":"success"}`)

	result := senderWithClock().Send(context.Background(),
		map[string]string{configKeyURL: server.URL + larkWebhookPath, configKeySecret: larkSecret},
		channels.Message{
			Title:   pointer("标题"),
			Content: pointer("内容"),
			URL:     pointer("https://example.com/x"),
		},
		channels.SendContext{},
	)

	request := takeRequest()
	if request.RequestURI != larkWebhookPath {
		t.Fatalf("request URI = %s, want %s (lark must not add query parameters)", request.RequestURI, larkWebhookPath)
	}
	if request.Method != http.MethodPost {
		t.Errorf("method = %s, want POST", request.Method)
	}
	if request.ContentType != "application/json" {
		t.Errorf("content-type = %q, want application/json", request.ContentType)
	}
	wantBody := `{"msg_type":"interactive","card":{"config":{"wide_screen_mode":true},"elements":[{"tag":"div","text":{"tag":"lark_md","content":"标题\n内容\n[查看详情](https://example.com/x)"}}]}` + larkSignedTail
	if request.Body != wantBody {
		t.Fatalf("body mismatch\n got: %s\nwant: %s", request.Body, wantBody)
	}

	if !result.Success {
		t.Fatalf("Send failed: %s", result.Message)
	}
	if result.Raw == nil || *result.Raw != `{"code":0,"msg":"success"}` {
		t.Errorf("raw = %v, want the response body", result.Raw)
	}
	if result.LatencyMS == nil {
		t.Error("latencyMs must be set after the HTTP exchange")
	}
}

// TestSendTextShapeMatchesNode covers the non-card branch: selection is
// `Boolean(msg.content)`, the title is joined above the body, the url is
// dropped, and an empty content string masks a non-empty description.
func TestSendTextShapeMatchesNode(t *testing.T) {
	t.Run("title only", func(t *testing.T) {
		server, takeRequest := newUpstream(t, http.StatusOK, `{"code":0}`)
		senderWithClock().Send(context.Background(),
			map[string]string{configKeyURL: server.URL + larkWebhookPath, configKeySecret: larkSecret},
			channels.Message{Title: pointer("只标题")},
			channels.SendContext{},
		)
		wantBody := `{"msg_type":"text","content":{"text":"只标题"}` + larkSignedTail
		if body := takeRequest().Body; body != wantBody {
			t.Fatalf("body mismatch\n got: %s\nwant: %s", body, wantBody)
		}
	})

	t.Run("title and description drop the url", func(t *testing.T) {
		server, takeRequest := newUpstream(t, http.StatusOK, `{"code":0}`)
		senderWithClock().Send(context.Background(),
			map[string]string{configKeyURL: server.URL + larkWebhookPath, configKeySecret: larkSecret},
			channels.Message{Title: pointer("T"), Description: pointer("D"), URL: pointer("https://example.com/ignored")},
			channels.SendContext{},
		)
		wantBody := `{"msg_type":"text","content":{"text":"T\nD"}` + larkSignedTail
		body := takeRequest().Body
		if body != wantBody {
			t.Fatalf("body mismatch\n got: %s\nwant: %s", body, wantBody)
		}
		if strings.Contains(body, "ignored") {
			t.Errorf("text shape must ignore msg.url, got %s", body)
		}
	})

	t.Run("empty content masks description", func(t *testing.T) {
		server, takeRequest := newUpstream(t, http.StatusOK, `{"code":0}`)
		senderWithClock().Send(context.Background(),
			map[string]string{configKeyURL: server.URL + larkWebhookPath, configKeySecret: larkSecret},
			channels.Message{Title: pointer("T"), Content: pointer(""), Description: pointer("D")},
			channels.SendContext{},
		)
		// content ?? description resolves to the empty content string, which
		// filter(Boolean) removes, leaving only the title.
		wantBody := `{"msg_type":"text","content":{"text":"T"}` + larkSignedTail
		if body := takeRequest().Body; body != wantBody {
			t.Fatalf("body mismatch\n got: %s\nwant: %s", body, wantBody)
		}
	})

	t.Run("content without title is a card", func(t *testing.T) {
		server, takeRequest := newUpstream(t, http.StatusOK, `{"code":0}`)
		senderWithClock().Send(context.Background(),
			map[string]string{configKeyURL: server.URL + larkWebhookPath},
			channels.Message{Content: pointer("C")},
			channels.SendContext{},
		)
		wantBody := `{"msg_type":"interactive","card":{"config":{"wide_screen_mode":true},"elements":[{"tag":"div","text":{"tag":"lark_md","content":"C"}}]}}`
		if body := takeRequest().Body; body != wantBody {
			t.Fatalf("body mismatch\n got: %s\nwant: %s", body, wantBody)
		}
	})
}

// TestSendDoesNotHTMLEscape pins the JSON.stringify-compatible encoder.
func TestSendDoesNotHTMLEscape(t *testing.T) {
	server, takeRequest := newUpstream(t, http.StatusOK, `{"code":0}`)

	senderWithClock().Send(context.Background(),
		map[string]string{configKeyURL: server.URL + larkWebhookPath, configKeySecret: larkSecret},
		channels.Message{Title: pointer("<b>&"), Content: pointer("x"), URL: pointer("https://e.com/?a=1&b=<2>")},
		channels.SendContext{},
	)

	wantBody := `{"msg_type":"interactive","card":{"config":{"wide_screen_mode":true},"elements":[{"tag":"div","text":{"tag":"lark_md","content":"<b>&\nx\n[查看详情](https://e.com/?a=1&b=<2>)"}}]}` + larkSignedTail
	if body := takeRequest().Body; body != wantBody {
		t.Fatalf("body mismatch\n got: %s\nwant: %s", body, wantBody)
	}
}

// TestSendEarlyExits covers both guards; neither reads the clock nor touches the
// network, and neither reports latency or a raw body.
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
		{"empty content masks description", map[string]string{configKeyURL: "unused"}, channels.Message{Content: pointer(""), Description: pointer("D")}, "消息内容为空"},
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

// TestSendResponseVerdicts mirrors
//
//	const code = json?.code ?? json?.StatusCode;
//	code === 0 || (code === undefined && status === 200)
func TestSendResponseVerdicts(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		body        string
		wantSuccess bool
		wantMessage string
	}{
		{"code zero", http.StatusOK, `{"code":0}`, true, ""},
		{"code zero with 500 status still succeeds", http.StatusInternalServerError, `{"code":0}`, true, ""},
		{"empty object with 200 falls back to status", http.StatusOK, `{}`, true, ""},
		{"empty object with 500 fails", http.StatusInternalServerError, `{}`, false, "飞书返回错误：{}"},
		{"non-json body with 200 succeeds", http.StatusOK, `not json`, true, ""},
		{"non-json body with 500 fails", http.StatusInternalServerError, `boom`, false, "飞书返回错误：boom"},
		{"null body with 200 succeeds", http.StatusOK, `null`, true, ""},
		{"array body with 500 fails", http.StatusInternalServerError, `[]`, false, "飞书返回错误：[]"},
		{"code string zero is not zero", http.StatusOK, `{"code":"0"}`, false, `飞书返回错误：{"code":"0"}`},
		{"null code falls through to StatusCode", http.StatusOK, `{"code":null,"StatusCode":0}`, true, ""},
		{"StatusCode 200 is not zero", http.StatusOK, `{"StatusCode":200}`, false, `飞书返回错误：{"StatusCode":200}`},
		{"code nonzero", http.StatusOK, `{"code":310000,"msg":"sign match fail"}`, false, `飞书返回错误：{"code":310000,"msg":"sign match fail"}`},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server, _ := newUpstream(t, test.status, test.body)

			result := senderWithClock().Send(context.Background(),
				map[string]string{configKeyURL: server.URL + larkWebhookPath, configKeySecret: larkSecret},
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

// TestSendTruncatesLikeJavaScriptSlice: raw to 500 UTF-16 units, failure
// message to 200.
func TestSendTruncatesLikeJavaScriptSlice(t *testing.T) {
	const verbose = 600
	server, _ := newUpstream(t, http.StatusInternalServerError, strings.Repeat("x", verbose))

	result := senderWithClock().Send(context.Background(),
		map[string]string{configKeyURL: server.URL + larkWebhookPath, configKeySecret: larkSecret},
		channels.Message{Content: pointer("x")},
		channels.SendContext{},
	)

	if result.Success {
		t.Fatal("expected failure for a 600-character non-JSON body")
	}
	if want := returnedErrorPrefix + strings.Repeat("x", messageLimit); result.Message != want {
		t.Fatalf("message = %d characters, want prefix plus %d", len(result.Message), messageLimit)
	}
	if result.Raw == nil || *result.Raw != strings.Repeat("x", rawLimit) {
		t.Fatalf("raw = %v, want %d characters", result.Raw, rawLimit)
	}
}

// TestSendTransportFailures pins the fetch-compatible failure text.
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
				if err := listener.Close(); err != nil {
					t.Fatalf("close listener: %v", err)
				}
				return "http://" + address + "/hook"
			},
			secret:      larkSecret,
			wantMessage: "飞书发送失败：fetch failed",
		},
		{
			// No signing happens in the URL, so the quoted URL is the raw
			// configured one even when a secret is present (verified against
			// the real adapter).
			name:        "unparseable url quotes the configured url",
			url:         func(*testing.T) string { return "not a url" },
			secret:      larkSecret,
			wantMessage: "飞书发送失败：Failed to parse URL from not a url",
		},
		{
			name:        "ftp is parsed but unsupported by fetch",
			url:         func(*testing.T) string { return "ftp://example.com/x" },
			secret:      larkSecret,
			wantMessage: "飞书发送失败：fetch failed",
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

// TestLarkSucceeded covers the tri-state code resolution directly.
func TestLarkSucceeded(t *testing.T) {
	tests := []struct {
		status int
		body   string
		want   bool
	}{
		{http.StatusOK, `{"code":0}`, true},
		{http.StatusInternalServerError, `{"code":0}`, true},
		{http.StatusOK, `{"code":null,"StatusCode":0}`, true},
		{http.StatusOK, `{}`, true},
		{http.StatusOK, `null`, true},
		{http.StatusOK, `not json`, true},
		{http.StatusInternalServerError, `{}`, false},
		{http.StatusInternalServerError, `not json`, false},
		{http.StatusOK, `{"code":"0"}`, false},
		{http.StatusOK, `{"StatusCode":200}`, false},
	}
	for _, test := range tests {
		if got := larkSucceeded(test.status, test.body); got != test.want {
			t.Errorf("larkSucceeded(%d, %s) = %v, want %v", test.status, test.body, got, test.want)
		}
	}
}

// TestBuildBodySelection pins the content-truthiness rule without the wire.
func TestBuildBodySelection(t *testing.T) {
	tests := []struct {
		name string
		msg  channels.Message
		card bool
	}{
		{"no content", channels.Message{Title: pointer("T")}, false},
		{"empty content", channels.Message{Title: pointer("T"), Content: pointer("")}, false},
		{"content", channels.Message{Content: pointer("C")}, true},
	}
	for _, test := range tests {
		payload := buildBody(test.msg, messageText(test.msg))
		if got := payload.Card != nil; got != test.card {
			t.Errorf("%s: card = %v, want %v", test.name, got, test.card)
		}
		if payload.Card != nil && payload.Content != nil {
			t.Errorf("%s: both card and content set", test.name)
		}
	}
}

// TestMarshalJSONStability guards the encoder configuration: no HTML escaping,
// no trailing newline, keys in struct order.
func TestMarshalJSONStability(t *testing.T) {
	encoded, err := marshalJSON(body{MsgType: "text", Content: &textContent{Text: "<&>"}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if want := `{"msg_type":"text","content":{"text":"<&>"}}`; string(encoded) != want {
		t.Fatalf("encoded = %s, want %s", encoded, want)
	}
	var roundTrip map[string]any
	if err := json.Unmarshal(encoded, &roundTrip); err != nil {
		t.Fatalf("encoded JSON is invalid: %v", err)
	}
}
