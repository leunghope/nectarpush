package test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

func strPtr(s string) *string { return &s }

// ---------------------------------------------------------------------------
// Stub upstream: one httptest server serving both WeChat endpoints, replacing
// tokenURL/sendURL for the duration of a test. Responses are scripted per call
// (the last entry repeats), which is what the invalid-token retry needs.
// ---------------------------------------------------------------------------

type stubUpstream struct {
	tokenResponses []string
	sendResponses  []string

	tokenCalls   int
	sendCalls    int
	tokenQueries []url.Values
	sendQueries  []url.Values
	sendMethods  []string
	sendHeaders  []http.Header
	sendBodies   []string
}

func newStub(t *testing.T, tokenResponses, sendResponses []string) *stubUpstream {
	t.Helper()
	stub := &stubUpstream{tokenResponses: tokenResponses, sendResponses: sendResponses}

	originalTokenURL, originalSendURL := tokenURL, sendURL
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/token":
			stub.tokenCalls++
			stub.tokenQueries = append(stub.tokenQueries, r.URL.Query())
			stub.respond(w, stub.tokenResponses, stub.tokenCalls-1)
		case "/cgi-bin/message/template/send":
			stub.sendCalls++
			stub.sendQueries = append(stub.sendQueries, r.URL.Query())
			stub.sendMethods = append(stub.sendMethods, r.Method)
			stub.sendHeaders = append(stub.sendHeaders, r.Header.Clone())
			body, _ := io.ReadAll(r.Body)
			stub.sendBodies = append(stub.sendBodies, string(body))
			stub.respond(w, stub.sendResponses, stub.sendCalls-1)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	tokenURL = server.URL + "/cgi-bin/token"
	sendURL = server.URL + "/cgi-bin/message/template/send"
	t.Cleanup(func() {
		tokenURL, sendURL = originalTokenURL, originalSendURL
	})
	clearTokenCache()
	t.Cleanup(clearTokenCache)
	return stub
}

func (s *stubUpstream) respond(w http.ResponseWriter, responses []string, index int) {
	if len(responses) == 0 {
		http.Error(w, "no scripted response", http.StatusInternalServerError)
		return
	}
	if index >= len(responses) {
		index = len(responses) - 1
	}
	_, _ = io.WriteString(w, responses[index])
}

const (
	// Node's own fixture (apps/api/test/draft-channels.spec.ts:184) includes
	// errcode 0, because fetchToken compares with strict equality
	// (test.adapter.ts:101 `if (json?.errcode !== 0)`). See
	// TestSendTokenResponseWithoutErrcode for that rule's consequence.
	tokenOK  = `{"errcode":0,"access_token":"TOKEN-1","expires_in":7200}`
	sendOK   = `{"errcode":0,"errmsg":"ok"}`
	tokenOK2 = `{"errcode":0,"access_token":"TOKEN-2","expires_in":7200}`
)

func baseConfig() map[string]string {
	return map[string]string{
		"app_id":      "app-1",
		"secret":      "s3cret",
		"account_id":  "openid-1",
		"template_id": "tpl-1",
	}
}

// withFakeClock freezes the package clock so token TTL behaviour can be tested
// without sleeping (Node's cache has a 60s floor).
func withFakeClock(t *testing.T) *time.Time {
	t.Helper()
	current := time.Unix(1_700_000_000, 0)
	original := now
	now = func() time.Time { return current }
	t.Cleanup(func() { now = original })
	return &current
}

// TestType pins the registry key. Node: test.adapter.ts:21 `readonly type = 'test'`.
func TestType(t *testing.T) {
	if got := New().Type(); got != channels.TypeTest {
		t.Fatalf("Type() = %q, want %q", got, channels.TypeTest)
	}
}

// TestSendMissingConfig covers test.adapter.ts:42-43: the guard runs before the
// latency window, so the result carries no LatencyMS and no request is made.
func TestSendMissingConfig(t *testing.T) {
	stub := newStub(t, []string{tokenOK}, []string{sendOK})

	result := New().Send(context.Background(), map[string]string{}, channels.Message{}, channels.SendContext{})

	const want = "缺少 AppID、AppSecret、接收者 OpenID、模板 ID，请在通道设置中补全"
	if result.Success {
		t.Error("Success = true, want false")
	}
	if result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if result.LatencyMS != nil {
		t.Errorf("LatencyMS = %d, want nil (Node returns before withLatency)", *result.LatencyMS)
	}
	if result.Raw != nil {
		t.Errorf("Raw = %q, want nil", *result.Raw)
	}
	if stub.tokenCalls != 0 || stub.sendCalls != 0 {
		t.Errorf("upstream calls = %d/%d, want 0/0", stub.tokenCalls, stub.sendCalls)
	}
}

// TestSendMissingConfigPartial pins both the label order (schema order) and the
// whitespace rule: a value that is only spaces counts as missing, like Node's
// `!cfg[key]?.trim()`.
func TestSendMissingConfigPartial(t *testing.T) {
	newStub(t, []string{tokenOK}, []string{sendOK})

	cfg := map[string]string{"app_id": "app-1", "secret": "   ", "template_id": "tpl-1"}
	result := New().Send(context.Background(), cfg, channels.Message{}, channels.SendContext{})

	const want = "缺少 AppSecret、接收者 OpenID，请在通道设置中补全"
	if result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
}

// TestSendSuccess covers the happy path of test.adapter.ts:48-88: token fetch,
// template POST, errcode 0, raw excerpt, measured latency.
func TestSendSuccess(t *testing.T) {
	stub := newStub(t, []string{tokenOK}, []string{sendOK})

	result := New().Send(context.Background(), baseConfig(), channels.Message{
		Title:       strPtr("标题"),
		Description: strPtr("描述"),
		Content:     strPtr("正文"),
		URL:         strPtr("https://example.com/x"),
		RenderMode:  channels.RenderMarkdown,
	}, channels.SendContext{})

	if !result.Success {
		t.Fatalf("Success = false, want true (message %q)", result.Message)
	}
	if result.Message != "" {
		t.Errorf("Message = %q, want empty on success", result.Message)
	}
	if result.Raw == nil || *result.Raw != sendOK {
		t.Errorf("Raw = %v, want %q", result.Raw, sendOK)
	}
	if result.LatencyMS == nil {
		t.Fatal("LatencyMS = nil, want the measured round trip")
	}
	if *result.LatencyMS < 0 {
		t.Errorf("LatencyMS = %d, want >= 0", *result.LatencyMS)
	}

	// Token request: GET with the three documented query members
	// (test.adapter.ts:98).
	if stub.tokenCalls != 1 {
		t.Fatalf("token calls = %d, want 1", stub.tokenCalls)
	}
	query := stub.tokenQueries[0]
	if got := query.Get("grant_type"); got != "client_credential" {
		t.Errorf("grant_type = %q, want client_credential", got)
	}
	if got := query.Get("appid"); got != "app-1" {
		t.Errorf("appid = %q, want app-1", got)
	}
	if got := query.Get("secret"); got != "s3cret" {
		t.Errorf("secret = %q, want s3cret", got)
	}

	// Send request: POST, token in the query, JSON content type, payload with
	// Node's member order and the rendered text helper output.
	if stub.sendCalls != 1 {
		t.Fatalf("send calls = %d, want 1", stub.sendCalls)
	}
	if stub.sendMethods[0] != http.MethodPost {
		t.Errorf("method = %q, want POST", stub.sendMethods[0])
	}
	if got := stub.sendQueries[0].Get("access_token"); got != "TOKEN-1" {
		t.Errorf("access_token = %q, want TOKEN-1", got)
	}
	if got := stub.sendHeaders[0].Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	const wantBody = `{"touser":"openid-1","template_id":"tpl-1","data":{"title":{"value":"标题"},"description":{"value":"描述"},"content":{"value":"正文"},"text":{"value":"标题\n正文\nhttps://example.com/x"}},"url":"https://example.com/x"}`
	if got := stub.sendBodies[0]; got != wantBody {
		t.Errorf("body\n got: %s\nwant: %s", got, wantBody)
	}
}

// TestSendBodyRenderModes pins the renderText half of the payload
// (adapter.base.ts:100-108) and the `if (msg.url)` omission rule
// (test.adapter.ts:67).
func TestSendBodyRenderModes(t *testing.T) {
	tests := []struct {
		name     string
		message  channels.Message
		wantText string
		wantURL  bool
	}{
		{
			name:     "markdown joins title, body and url with newlines",
			message:  channels.Message{Title: strPtr("t"), Content: strPtr("c"), URL: strPtr("u"), RenderMode: channels.RenderMarkdown},
			wantText: "t\nc\nu",
			wantURL:  true,
		},
		{
			name:     "code mode fences the body",
			message:  channels.Message{Title: strPtr("t"), Content: strPtr("c"), RenderMode: channels.RenderCode},
			wantText: "t\n```\nc\n```",
		},
		{
			name:     "raw mode does not fence",
			message:  channels.Message{Content: strPtr("c"), RenderMode: channels.RenderRaw},
			wantText: "c",
		},
		{
			name:     "description fallback when content is absent",
			message:  channels.Message{Description: strPtr("d"), RenderMode: channels.RenderMarkdown},
			wantText: "d",
		},
		{
			name:     "empty content does not fall back (?? not ||)",
			message:  channels.Message{Title: strPtr("t"), Content: strPtr(""), Description: strPtr("d"), RenderMode: channels.RenderMarkdown},
			wantText: "t",
		},
		{
			name:     "all parts absent renders empty",
			message:  channels.Message{RenderMode: channels.RenderMarkdown},
			wantText: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stub := newStub(t, []string{tokenOK}, []string{sendOK})
			result := New().Send(context.Background(), baseConfig(), tc.message, channels.SendContext{})
			if !result.Success {
				t.Fatalf("Success = false, want true (message %q)", result.Message)
			}
			var payload struct {
				URL  string `json:"url"`
				Data struct {
					Text struct {
						Value string `json:"value"`
					} `json:"text"`
				} `json:"data"`
			}
			if err := json.Unmarshal([]byte(stub.sendBodies[0]), &payload); err != nil {
				t.Fatalf("payload is not JSON: %v", err)
			}
			if payload.Data.Text.Value != tc.wantText {
				t.Errorf("data.text.value = %q, want %q", payload.Data.Text.Value, tc.wantText)
			}
			if hasURL := payload.URL != ""; hasURL != tc.wantURL {
				t.Errorf("url present = %v, want %v (%q)", hasURL, tc.wantURL, payload.URL)
			}
		})
	}
}

// TestSendOverrideTo pins test.adapter.ts:45: a trimmed overrideTo wins over
// account_id, and a whitespace-only override falls back.
func TestSendOverrideTo(t *testing.T) {
	tests := []struct {
		name       string
		overrideTo *string
		want       string
	}{
		{name: "override wins", overrideTo: strPtr("  openid-2  "), want: "openid-2"},
		{name: "blank override falls back", overrideTo: strPtr("   "), want: "openid-1"},
		{name: "absent override falls back", overrideTo: nil, want: "openid-1"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stub := newStub(t, []string{tokenOK}, []string{sendOK})
			New().Send(context.Background(), baseConfig(), channels.Message{Content: strPtr("c")}, channels.SendContext{OverrideTo: tc.overrideTo})

			var payload struct {
				ToUser string `json:"touser"`
			}
			if err := json.Unmarshal([]byte(stub.sendBodies[0]), &payload); err != nil {
				t.Fatalf("payload is not JSON: %v", err)
			}
			if payload.ToUser != tc.want {
				t.Errorf("touser = %q, want %q", payload.ToUser, tc.want)
			}
		})
	}
}

// TestSendUpstreamError covers the non-zero errcode branch
// (test.adapter.ts:86-88): the message embeds the body, raw keeps it too.
func TestSendUpstreamError(t *testing.T) {
	const body = `{"errcode":47003,"errmsg":"argument invalid!"}`
	stub := newStub(t, []string{tokenOK}, []string{body})

	result := New().Send(context.Background(), baseConfig(), channels.Message{Content: strPtr("c")}, channels.SendContext{})

	if result.Success {
		t.Error("Success = true, want false")
	}
	if want := "微信测试号返回错误：" + body; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw == nil || *result.Raw != body {
		t.Errorf("Raw = %v, want %q", result.Raw, body)
	}
	if result.LatencyMS == nil {
		t.Error("LatencyMS = nil, want a measurement (withLatency wraps the failure too)")
	}
	if stub.tokenCalls != 1 || stub.sendCalls != 1 {
		t.Errorf("upstream calls = %d/%d, want 1/1", stub.tokenCalls, stub.sendCalls)
	}
}

// TestSendInvalidTokenRetries covers test.adapter.ts:71-79: an invalid-token
// errcode drops the cache entry, fetches a new token and retries once. The
// second send must use the fresh token, and the fresh token must stay cached
// for the next call.
func TestSendInvalidTokenRetries(t *testing.T) {
	stub := newStub(t,
		[]string{tokenOK, tokenOK2},
		[]string{`{"errcode":40001,"errmsg":"invalid credential"}`, sendOK},
	)

	result := New().Send(context.Background(), baseConfig(), channels.Message{Content: strPtr("c")}, channels.SendContext{})
	if !result.Success {
		t.Fatalf("Success = false, want true (message %q)", result.Message)
	}
	if result.Raw == nil || *result.Raw != sendOK {
		t.Errorf("Raw = %v, want the retry body %q", result.Raw, sendOK)
	}
	if stub.tokenCalls != 2 {
		t.Errorf("token calls = %d, want 2 (invalidate + refetch)", stub.tokenCalls)
	}
	if stub.sendCalls != 2 {
		t.Fatalf("send calls = %d, want 2", stub.sendCalls)
	}
	if got := stub.sendQueries[0].Get("access_token"); got != "TOKEN-1" {
		t.Errorf("first access_token = %q, want TOKEN-1", got)
	}
	if got := stub.sendQueries[1].Get("access_token"); got != "TOKEN-2" {
		t.Errorf("retry access_token = %q, want TOKEN-2", got)
	}

	// The refreshed token is cached: a third send reuses it.
	third := New().Send(context.Background(), baseConfig(), channels.Message{Content: strPtr("c")}, channels.SendContext{})
	if !third.Success {
		t.Fatalf("third Success = false, want true (message %q)", third.Message)
	}
	if stub.tokenCalls != 2 {
		t.Errorf("token calls after third send = %d, want 2 (cached)", stub.tokenCalls)
	}
	if got := stub.sendQueries[2].Get("access_token"); got != "TOKEN-2" {
		t.Errorf("third access_token = %q, want TOKEN-2", got)
	}
}

// TestSendInvalidTokenRetryFails covers the retry's failure branch
// (test.adapter.ts:80-84): the message and raw both come from the retry body.
func TestSendInvalidTokenRetryFails(t *testing.T) {
	const retryBody = `{"errcode":40001,"errmsg":"still invalid"}`
	stub := newStub(t,
		[]string{tokenOK, tokenOK2},
		[]string{`{"errcode":40001,"errmsg":"invalid credential"}`, retryBody},
	)

	result := New().Send(context.Background(), baseConfig(), channels.Message{Content: strPtr("c")}, channels.SendContext{})

	if result.Success {
		t.Error("Success = true, want false")
	}
	if want := "微信测试号返回错误：" + retryBody; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw == nil || *result.Raw != retryBody {
		t.Errorf("Raw = %v, want %q", result.Raw, retryBody)
	}
	if stub.tokenCalls != 2 || stub.sendCalls != 2 {
		t.Errorf("upstream calls = %d/%d, want 2/2", stub.tokenCalls, stub.sendCalls)
	}
}

// TestSendTokenFetchFailure covers test.adapter.ts:101-103: a non-zero errcode
// on the token endpoint is a user-facing failure with the JSON body excerpt.
func TestSendTokenFetchFailure(t *testing.T) {
	const body = `{"errcode":40013,"errmsg":"invalid appid"}`
	stub := newStub(t, []string{body}, []string{sendOK})

	result := New().Send(context.Background(), baseConfig(), channels.Message{Content: strPtr("c")}, channels.SendContext{})

	if result.Success {
		t.Error("Success = true, want false")
	}
	if want := "微信测试号获取令牌失败：" + body; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw != nil {
		t.Errorf("Raw = %q, want nil (token failures carry no raw)", *result.Raw)
	}
	if result.LatencyMS == nil {
		t.Error("LatencyMS = nil, want a measurement")
	}
	if stub.sendCalls != 0 {
		t.Errorf("send calls = %d, want 0", stub.sendCalls)
	}
}

// TestSendTokenFetchNonJSON pins JSON.stringify(null) === "null" for the
// unparseable body case (adapter.base.ts:66-70 + test.adapter.ts:102).
func TestSendTokenFetchNonJSON(t *testing.T) {
	newStub(t, []string{"gateway error"}, []string{sendOK})

	result := New().Send(context.Background(), baseConfig(), channels.Message{Content: strPtr("c")}, channels.SendContext{})

	if want := "微信测试号获取令牌失败：null"; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
}

// TestSendTokenResponseWithoutErrcode pins a surprising Node rule: fetchToken
// requires `errcode === 0` (test.adapter.ts:101, strict equality), so a token
// response that carries access_token but no errcode is treated as a failure.
// Node's fixtures always send errcode 0 (draft-channels.spec.ts:184), so this
// Go port reproduces the rule bit-for-bit rather than "fixing" it — the
// real-endpoint consequence is recorded as a risk in the evidence file.
func TestSendTokenResponseWithoutErrcode(t *testing.T) {
	const body = `{"access_token":"TOKEN-1","expires_in":7200}`
	stub := newStub(t, []string{body}, []string{sendOK})

	result := New().Send(context.Background(), baseConfig(), channels.Message{Content: strPtr("c")}, channels.SendContext{})

	if result.Success {
		t.Error("Success = true, want false (Node requires errcode === 0)")
	}
	if want := "微信测试号获取令牌失败：" + body; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if stub.sendCalls != 0 {
		t.Errorf("send calls = %d, want 0", stub.sendCalls)
	}
}

// TestSendNonJSONResponse pins the missing-errcode failure branch: a body that
// is not a JSON object never satisfies `errcode === 0`.
func TestSendNonJSONResponse(t *testing.T) {
	newStub(t, []string{tokenOK}, []string{"oops"})

	result := New().Send(context.Background(), baseConfig(), channels.Message{Content: strPtr("c")}, channels.SendContext{})

	if result.Success {
		t.Error("Success = true, want false")
	}
	if want := "微信测试号返回错误：oops"; result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw == nil || *result.Raw != "oops" {
		t.Errorf("Raw = %v, want oops", result.Raw)
	}
}

// TestSendTruncatesRawAndMessage pins the two slice limits: raw keeps 500
// characters, the error message 200 (test.adapter.ts:82-83).
func TestSendTruncatesRawAndMessage(t *testing.T) {
	body := strings.Repeat("a", 600)
	newStub(t, []string{tokenOK}, []string{body})

	result := New().Send(context.Background(), baseConfig(), channels.Message{Content: strPtr("c")}, channels.SendContext{})

	if result.Raw == nil || len(*result.Raw) != 500 {
		t.Errorf("Raw length = %d, want 500", len(*result.Raw))
	}
	if want := "微信测试号返回错误：" + strings.Repeat("a", 200); result.Message != want {
		t.Errorf("Message length = %d, want the 200-character excerpt (%d)", len(result.Message), len(want))
	}
}

// TestSendTransportErrors covers both Node catch paths (test.adapter.ts:89-91):
// a network failure gets the 微信测试号发送失败 prefix whether it happens while
// fetching the token or while posting the message.
func TestSendTransportErrors(t *testing.T) {
	t.Run("token request", func(t *testing.T) {
		newStub(t, []string{tokenOK}, []string{sendOK})
		// A port nothing listens on: connection refused, no fixed port taken.
		tokenURL = "http://127.0.0.1:1/cgi-bin/token"

		result := New().Send(context.Background(), baseConfig(), channels.Message{Content: strPtr("c")}, channels.SendContext{})

		if result.Success {
			t.Error("Success = true, want false")
		}
		if !strings.HasPrefix(result.Message, "微信测试号发送失败：") {
			t.Errorf("Message = %q, want the 微信测试号发送失败： prefix", result.Message)
		}
		if result.LatencyMS == nil {
			t.Error("LatencyMS = nil, want a measurement")
		}
	})

	t.Run("send request", func(t *testing.T) {
		stub := newStub(t, []string{tokenOK}, []string{sendOK})
		sendURL = "http://127.0.0.1:1/cgi-bin/message/template/send"

		result := New().Send(context.Background(), baseConfig(), channels.Message{Content: strPtr("c")}, channels.SendContext{})

		if result.Success {
			t.Error("Success = true, want false")
		}
		if !strings.HasPrefix(result.Message, "微信测试号发送失败：") {
			t.Errorf("Message = %q, want the 微信测试号发送失败： prefix", result.Message)
		}
		if stub.sendCalls != 0 {
			t.Errorf("stub send calls = %d, want 0 (the URL no longer points at it)", stub.sendCalls)
		}
	})
}

// TestTokenCacheReuse pins the cache short-circuit: the second send must not
// hit the token endpoint (test.adapter.ts:50-56).
func TestTokenCacheReuse(t *testing.T) {
	stub := newStub(t, []string{tokenOK}, []string{sendOK})

	for i := 0; i < 2; i++ {
		result := New().Send(context.Background(), baseConfig(), channels.Message{Content: strPtr("c")}, channels.SendContext{})
		if !result.Success {
			t.Fatalf("send %d: Success = false (message %q)", i, result.Message)
		}
	}

	if stub.tokenCalls != 1 {
		t.Errorf("token calls = %d, want 1 (second send uses the cache)", stub.tokenCalls)
	}
	if stub.sendCalls != 2 {
		t.Errorf("send calls = %d, want 2", stub.sendCalls)
	}
}

// TestTokenCacheExpiry pins putToken's TTL floor: expires_in 7200 gives a
// 6900s TTL, so the token is refetched once the clock passes it.
func TestTokenCacheExpiry(t *testing.T) {
	clock := withFakeClock(t)
	stub := newStub(t, []string{tokenOK, tokenOK2}, []string{sendOK})

	if result := New().Send(context.Background(), baseConfig(), channels.Message{Content: strPtr("c")}, channels.SendContext{}); !result.Success {
		t.Fatalf("first send: Success = false (message %q)", result.Message)
	}
	if stub.tokenCalls != 1 {
		t.Fatalf("token calls = %d, want 1", stub.tokenCalls)
	}

	// Still inside the TTL: cached.
	*clock = clock.Add(6899 * time.Second)
	New().Send(context.Background(), baseConfig(), channels.Message{Content: strPtr("c")}, channels.SendContext{})
	if stub.tokenCalls != 1 {
		t.Errorf("token calls after 6899s = %d, want 1 (still cached)", stub.tokenCalls)
	}

	// Past the TTL: refetched.
	*clock = clock.Add(2 * time.Second)
	New().Send(context.Background(), baseConfig(), channels.Message{Content: strPtr("c")}, channels.SendContext{})
	if stub.tokenCalls != 2 {
		t.Errorf("token calls after expiry = %d, want 2", stub.tokenCalls)
	}
	if got := stub.sendQueries[2].Get("access_token"); got != "TOKEN-2" {
		t.Errorf("access_token after refresh = %q, want TOKEN-2", got)
	}
}

// TestCacheKey pins token-cache.ts cacheKey: type + appId + ':' + the first 16
// hex characters of sha256(secret).
func TestCacheKey(t *testing.T) {
	// sha256("s3cret") = 1ec1c26b50d5d3c5... (first 16 hex characters).
	if got, want := cacheKey("test", "app-1", "s3cret"), "testapp-1:1ec1c26b50d5d3c5"; got != want {
		t.Errorf("cacheKey = %q, want %q", got, want)
	}
}

// TestTokenCacheTTL pins expiresIn handling: floor(expiresIn) - 300 with a 60s
// floor (token-cache.ts putToken).
func TestTokenCacheTTL(t *testing.T) {
	tests := []struct {
		expiresIn float64
		want      time.Duration
	}{
		{expiresIn: 7200, want: 6900 * time.Second},
		{expiresIn: 3600, want: 3300 * time.Second},
		{expiresIn: 300, want: 60 * time.Second},
		{expiresIn: 59, want: 60 * time.Second},
		{expiresIn: 0, want: 60 * time.Second},
	}

	for _, tc := range tests {
		if got := tokenCacheTTL(tc.expiresIn); got != tc.want {
			t.Errorf("tokenCacheTTL(%v) = %v, want %v", tc.expiresIn, got, tc.want)
		}
	}
}
