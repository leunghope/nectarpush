package corp_app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/channelutil"
)

// baseTime is a fixed clock for the token-cache counters below. It used to be
// declared in token_cache_test.go, which moved to internal/channels/channelutil
// with the cache implementation (TD-04).
var baseTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// str returns a pointer to value for the optional Message fields.
func str(value string) *string { return &value }

// okToken is the upstream gettoken success payload for the second and later
// calls; the first call uses whatever a test supplies.
const (
	tokenOneBody = `{"errcode":0,"access_token":"TOKEN1","expires_in":7200}`
	tokenTwoBody = `{"errcode":0,"access_token":"TOKEN2","expires_in":7200}`
	okSendBody   = `{"errcode":0,"errmsg":"ok"}`
)

// counters records what both endpoints saw, so the table can assert the upstream
// call counts (the core proof that the token cache is actually used).
type counters struct {
	mu         sync.Mutex
	tokenCalls int
	sendCalls  int
	tokenURLs  []string
	sendBodies []string
	sendTokens []string
	sendMethod []string
	now        time.Time
}

func (c *counters) tokenCallsCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tokenCalls
}

func (c *counters) sendCallsCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sendCalls
}

// harness builds an adapter pointed at two httptest servers (random ports) with
// an injected cache and a frozen clock, so cases cannot pollute each other.
func harness(t *testing.T, tokenBodies, sendBodies []string) (*adapter, *counters) {
	t.Helper()
	counts := &counters{now: baseTime}

	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		counts.mu.Lock()
		counts.tokenCalls++
		call := counts.tokenCalls
		counts.tokenURLs = append(counts.tokenURLs, r.URL.String())
		counts.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(pickBody(tokenBodies, call)))
	}))
	t.Cleanup(tokenServer.Close)

	sendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		counts.mu.Lock()
		counts.sendCalls++
		call := counts.sendCalls
		counts.sendBodies = append(counts.sendBodies, string(payload))
		counts.sendTokens = append(counts.sendTokens, r.URL.Query().Get("access_token"))
		counts.sendMethod = append(counts.sendMethod, r.Method)
		counts.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(pickBody(sendBodies, call)))
	}))
	t.Cleanup(sendServer.Close)

	return &adapter{
		cache:    channelutil.NewTokenCache(),
		client:   &http.Client{},
		now:      func() time.Time { return counts.now },
		tokenURL: tokenServer.URL,
		sendURL:  sendServer.URL,
	}, counts
}

// pickBody returns the nth body, repeating the last one.
func pickBody(bodies []string, call int) string {
	if len(bodies) == 0 {
		return ""
	}
	if call-1 < len(bodies) {
		return bodies[call-1]
	}
	return bodies[len(bodies)-1]
}

// config is a complete corp_app config.
func config() map[string]string {
	return map[string]string{
		"app_id":     "1000002",
		"secret":     "s3cret",
		"account_id": "1000002",
	}
}

func TestTypeMatchesRegistryConstant(t *testing.T) {
	if got := New().Type(); got != channels.TypeCorpApp {
		t.Fatalf("Type() = %q, want %q", got, channels.TypeCorpApp)
	}
	if got := New().Type(); got != "corp_app" {
		t.Fatalf("Type() = %q, want the wire value \"corp_app\"", got)
	}
}

func TestSendMissingConfig(t *testing.T) {
	_, counts := harness(t, []string{tokenOneBody}, []string{okSendBody})
	result := New().Send(context.Background(), map[string]string{}, channels.Message{}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false")
	}
	// All three required labels, in schema order, joined with 、.
	want := "缺少 CorpID、CorpSecret、AgentID，请在通道设置中补全"
	if result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	if result.LatencyMS != nil {
		t.Fatalf("LatencyMS = %d, want nil (missing config returns before withLatency)", *result.LatencyMS)
	}
	if counts.tokenCallsCount() != 0 || counts.sendCallsCount() != 0 {
		t.Fatalf("upstream called %d/%d times for a missing config", counts.tokenCallsCount(), counts.sendCallsCount())
	}
}

func TestSendPartialMissingConfig(t *testing.T) {
	// `!cfg[f.key]?.trim()`: a whitespace-only secret counts as missing.
	a, _ := harness(t, []string{tokenOneBody}, []string{okSendBody})
	result := a.Send(context.Background(), map[string]string{
		"app_id": "1000002", "secret": "   ",
	}, channels.Message{}, channels.SendContext{})
	want := "缺少 CorpSecret、AgentID，请在通道设置中补全"
	if result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
}

// TestTokenCacheFirstFetchReuseAndExpiry is the required three-case proof:
// fetch once, reuse on the second send (upstream token endpoint still called
// once), and refetch only after the entry expires.
func TestTokenCacheFirstFetchReuseAndExpiry(t *testing.T) {
	a, counts := harness(t, []string{tokenOneBody, tokenTwoBody}, []string{okSendBody})
	cfg := config()

	// Case 1: cold cache -> exactly one gettoken call, one message/send.
	first := a.Send(context.Background(), cfg, channels.Message{Content: str("C")}, channels.SendContext{})
	if !first.Success {
		t.Fatalf("first send failed: %q", first.Message)
	}
	if got := counts.tokenCallsCount(); got != 1 {
		t.Fatalf("token endpoint calls after the first send = %d, want 1", got)
	}
	if got := counts.sendCallsCount(); got != 1 {
		t.Fatalf("send endpoint calls after the first send = %d, want 1", got)
	}
	if counts.sendTokens[0] != "TOKEN1" {
		t.Fatalf("first send used token %q, want TOKEN1", counts.sendTokens[0])
	}

	// Case 2: warm cache -> still one gettoken call, second message/send.
	second := a.Send(context.Background(), cfg, channels.Message{Content: str("C")}, channels.SendContext{})
	if !second.Success {
		t.Fatalf("second send failed: %q", second.Message)
	}
	if got := counts.tokenCallsCount(); got != 1 {
		t.Fatalf("token endpoint calls after the second send = %d, want 1 (cache hit)", got)
	}
	if got := counts.sendCallsCount(); got != 2 {
		t.Fatalf("send endpoint calls after the second send = %d, want 2", got)
	}
	if counts.sendTokens[1] != "TOKEN1" {
		t.Fatalf("second send used token %q, want the cached TOKEN1", counts.sendTokens[1])
	}

	// The cached entry stays valid until ttl = 7200 - 300 = 6900s.
	counts.now = counts.now.Add(6899 * time.Second)
	if third := a.Send(context.Background(), cfg, channels.Message{Content: str("C")}, channels.SendContext{}); !third.Success {
		t.Fatalf("third send failed: %q", third.Message)
	}
	if got := counts.tokenCallsCount(); got != 1 {
		t.Fatalf("token endpoint calls 1s before expiry = %d, want 1", got)
	}

	// Case 3: at expiresAt the entry is stale -> refetch, then send with it.
	counts.now = counts.now.Add(1 * time.Second)
	fourth := a.Send(context.Background(), cfg, channels.Message{Content: str("C")}, channels.SendContext{})
	if !fourth.Success {
		t.Fatalf("fourth send failed: %q", fourth.Message)
	}
	if got := counts.tokenCallsCount(); got != 2 {
		t.Fatalf("token endpoint calls after expiry = %d, want 2 (refetch)", got)
	}
	if counts.sendTokens[3] != "TOKEN2" {
		t.Fatalf("send after expiry used token %q, want the refetched TOKEN2", counts.sendTokens[3])
	}
}

func TestInvalidTokenRefetchesAndRetriesOnce(t *testing.T) {
	a, counts := harness(t, []string{tokenOneBody, tokenTwoBody}, []string{
		`{"errcode":40001,"errmsg":"invalid credential"}`,
		okSendBody,
	})

	result := a.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{})
	if !result.Success {
		t.Fatalf("Success = false, Message = %q", result.Message)
	}
	if got := counts.tokenCallsCount(); got != 2 {
		t.Fatalf("token endpoint calls = %d, want 2 (invalidate -> refetch)", got)
	}
	if got := counts.sendCallsCount(); got != 2 {
		t.Fatalf("send endpoint calls = %d, want 2 (one retry)", got)
	}
	if counts.sendTokens[0] != "TOKEN1" || counts.sendTokens[1] != "TOKEN2" {
		t.Fatalf("tokens used = %v, want [TOKEN1 TOKEN2]", counts.sendTokens)
	}
	if result.Raw == nil || *result.Raw != okSendBody {
		t.Fatalf("Raw = %v, want the retry body", result.Raw)
	}

	// The retry's token is cached too: a following send must not refetch.
	before := counts.tokenCallsCount()
	if next := a.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{}); !next.Success {
		t.Fatalf("follow-up send failed: %q", next.Message)
	}
	if got := counts.tokenCallsCount(); got != before {
		t.Fatalf("token endpoint calls grew from %d to %d: the retry token was not cached", before, got)
	}
	if counts.sendTokens[2] != "TOKEN2" {
		t.Fatalf("follow-up send used token %q, want TOKEN2", counts.sendTokens[2])
	}
}

func TestRetryFailureUsesRetryBody(t *testing.T) {
	a, counts := harness(t, []string{tokenOneBody, tokenTwoBody}, []string{
		`{"errcode":40014,"errmsg":"invalid access_token"}`,
		`{"errcode":45009,"errmsg":"api freq out of limit"}`,
	})

	result := a.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{})
	if result.Success {
		t.Fatal("Success = true, want false")
	}
	// Note: the retry branch reports the *retry* body, not the first one.
	want := `企业微信应用号返回错误：{"errcode":45009,"errmsg":"api freq out of limit"}`
	if result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw == nil || *result.Raw != `{"errcode":45009,"errmsg":"api freq out of limit"}` {
		t.Fatalf("Raw = %v, want the retry body", result.Raw)
	}
	if counts.sendCallsCount() != 2 {
		t.Fatalf("send endpoint calls = %d, want 2", counts.sendCallsCount())
	}
}

func TestInvalidTokenRefetchFailureStops(t *testing.T) {
	a, counts := harness(t, []string{
		tokenOneBody,
		`{"errcode":40013,"errmsg":"invalid corpid"}`,
	}, []string{`{"errcode":42001,"errmsg":"access_token expired"}`})

	result := a.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{})
	if result.Success {
		t.Fatal("Success = true, want false")
	}
	want := `企业微信应用号获取令牌失败：{"errcode":40013,"errmsg":"invalid corpid"}`
	if result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	if got := counts.sendCallsCount(); got != 1 {
		t.Fatalf("send endpoint calls = %d, want 1 (no retry without a token)", got)
	}
}

func TestTokenFetchFailureMessage(t *testing.T) {
	a, counts := harness(t, []string{`{"errcode":40013,"errmsg":"invalid corpid"}`}, []string{okSendBody})
	result := a.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{})

	if result.Success {
		t.Fatal("Success = true, want false")
	}
	want := `企业微信应用号获取令牌失败：{"errcode":40013,"errmsg":"invalid corpid"}`
	if result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	if counts.sendCallsCount() != 0 {
		t.Fatalf("send endpoint calls = %d, want 0 without a token", counts.sendCallsCount())
	}
	// Inside withLatency, unlike a missing-config failure.
	if result.LatencyMS == nil {
		t.Fatal("LatencyMS = nil, want a measurement")
	}
}

func TestTokenFetchWithoutResponseBody(t *testing.T) {
	// `r.json == null` covers both a non-JSON body and a literal JSON null.
	for _, body := range []string{"oops", "null", ""} {
		t.Run(body, func(t *testing.T) {
			a, _ := harness(t, []string{body}, []string{okSendBody})
			result := a.Send(context.Background(), config(), channels.Message{}, channels.SendContext{})
			if want := "企业微信应用号获取令牌失败：无响应体"; result.Message != want {
				t.Fatalf("Message = %q, want %q", result.Message, want)
			}
		})
	}
}

func TestTokenFetchErrorUsesCompactedJSON(t *testing.T) {
	// The message stringifies the *parsed* JSON, so insignificant whitespace is
	// gone: JSON.stringify drops it, and so must this adapter.
	a, _ := harness(t, []string{"{ \"errcode\" : 40013 , \"errmsg\" : \"invalid corpid\" }"}, []string{okSendBody})
	result := a.Send(context.Background(), config(), channels.Message{}, channels.SendContext{})
	want := `企业微信应用号获取令牌失败：{"errcode":40013,"errmsg":"invalid corpid"}`
	if result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
}

func TestTokenFetchErrorTruncatesTo200UTF16Units(t *testing.T) {
	// body.slice(0, 200) on the JSON.stringify'd detail.
	message := strings.Repeat("汉", 300)
	a, _ := harness(t, []string{`{"errcode":40013,"errmsg":"` + message + `"}`}, []string{okSendBody})
	result := a.Send(context.Background(), config(), channels.Message{}, channels.SendContext{})

	prefix := "企业微信应用号获取令牌失败："
	if !strings.HasPrefix(result.Message, prefix) {
		t.Fatalf("Message = %q, want prefix %q", result.Message, prefix)
	}
	detail := strings.TrimPrefix(result.Message, prefix)
	if units := len(utf16.Encode([]rune(detail))); units != 200 {
		t.Fatalf("detail UTF-16 units = %d, want 200", units)
	}
}

func TestTokenRequestShape(t *testing.T) {
	a, counts := harness(t, []string{tokenOneBody}, []string{okSendBody})
	if result := a.Send(context.Background(), map[string]string{
		"app_id":     "corp id&x",
		"secret":     "s/cret?",
		"account_id": "1000002",
	}, channels.Message{}, channels.SendContext{}); !result.Success {
		t.Fatalf("send failed: %q", result.Message)
	}
	if len(counts.tokenURLs) != 1 {
		t.Fatalf("token endpoint calls = %d, want 1", len(counts.tokenURLs))
	}
	// encodeURIComponent leaves the query delimiters encoded and uses uppercase hex.
	want := "/?corpid=corp%20id%26x&corpsecret=s%2Fcret%3F"
	if counts.tokenURLs[0] != want {
		t.Fatalf("token request URL = %q, want %q", counts.tokenURLs[0], want)
	}
	if counts.sendMethod[0] != http.MethodPost {
		t.Fatalf("send method = %q, want POST", counts.sendMethod[0])
	}
}

func TestSendMissingAccessTokenIsUndefinedLiteral(t *testing.T) {
	// `json.access_token as string` is undefined when absent and a template
	// literal renders it as "undefined"; kept for parity with Node.
	a, counts := harness(t, []string{`{"errcode":0,"expires_in":7200}`}, []string{okSendBody})
	if result := a.Send(context.Background(), config(), channels.Message{}, channels.SendContext{}); !result.Success {
		t.Fatalf("send failed: %q", result.Message)
	}
	if counts.sendTokens[0] != "undefined" {
		t.Fatalf("access_token = %q, want %q", counts.sendTokens[0], "undefined")
	}
}

func TestBuildBodyMarkdown(t *testing.T) {
	a, counts := harness(t, []string{tokenOneBody}, []string{okSendBody})
	if result := a.Send(context.Background(), config(), channels.Message{
		Title:   str("标题"),
		Content: str("正文"),
		URL:     str("https://example.com"),
	}, channels.SendContext{}); !result.Success {
		t.Fatalf("send failed: %q", result.Message)
	}
	// Key order is Node's insertion order: touser, agentid, msgtype, markdown.
	want := `{"touser":"@all","agentid":1000002,"msgtype":"markdown","markdown":{"content":"标题\n正文\nhttps://example.com"}}`
	if got := counts.sendBodies[0]; got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
}

func TestBuildBodyText(t *testing.T) {
	a, counts := harness(t, []string{tokenOneBody}, []string{okSendBody})
	cfg := config()
	cfg["msg_type"] = "text"
	if result := a.Send(context.Background(), cfg, channels.Message{Content: str("C")}, channels.SendContext{}); !result.Success {
		t.Fatalf("send failed: %q", result.Message)
	}
	want := `{"touser":"@all","agentid":1000002,"msgtype":"text","text":{"content":"C"}}`
	if got := counts.sendBodies[0]; got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
}

func TestBuildBodyTextcard(t *testing.T) {
	cases := []struct {
		name string
		msg  channels.Message
		want string
	}{
		{
			name: "all fields and a title",
			msg: channels.Message{
				Title:       str("标题"),
				Description: str("描述"),
				Content:     str("正文"),
				URL:         str("https://example.com"),
			},
			want: `{"touser":"@all","agentid":1000002,"msgtype":"textcard","textcard":{"title":"标题","description":"描述\n正文\nhttps://example.com","url":"https://example.com"}}`,
		},
		{
			// `msg.title || 'NectarPush'` and `msg.url || ''`.
			name: "empty title falls back and empty url stays empty",
			msg:  channels.Message{Title: str(""), URL: str("")},
			want: `{"touser":"@all","agentid":1000002,"msgtype":"textcard","textcard":{"title":"NectarPush","description":"","url":""}}`,
		},
		{
			// filter(Boolean) drops absent fields; empty content still wins over description.
			name: "description is dropped when content is an empty string",
			msg:  channels.Message{Description: str("D"), Content: str("")},
			want: `{"touser":"@all","agentid":1000002,"msgtype":"textcard","textcard":{"title":"NectarPush","description":"D","url":""}}`,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			a, counts := harness(t, []string{tokenOneBody}, []string{okSendBody})
			cfg := config()
			cfg["msg_type"] = "textcard"
			if result := a.Send(context.Background(), cfg, testCase.msg, channels.SendContext{}); !result.Success {
				t.Fatalf("send failed: %q", result.Message)
			}
			if got := counts.sendBodies[0]; got != testCase.want {
				t.Fatalf("body = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestMessageTypeFallback(t *testing.T) {
	cases := []struct{ name, msgType, fragment string }{
		{"empty falls back to markdown", "", `"msgtype":"markdown"`},
		{"unknown falls back to markdown", "foo", `"msgtype":"markdown"`},
		{"text is honoured", "text", `"msgtype":"text"`},
		{"textcard is honoured", "textcard", `"msgtype":"textcard"`},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			a, counts := harness(t, []string{tokenOneBody}, []string{okSendBody})
			cfg := config()
			cfg["msg_type"] = testCase.msgType
			if result := a.Send(context.Background(), cfg, channels.Message{Content: str("C")}, channels.SendContext{}); !result.Success {
				t.Fatalf("send failed: %q", result.Message)
			}
			if !strings.Contains(counts.sendBodies[0], testCase.fragment) {
				t.Fatalf("body = %q, want it to contain %q", counts.sendBodies[0], testCase.fragment)
			}
		})
	}
}

func TestAgentIDNumberSemantics(t *testing.T) {
	// `Number(cfg.account_id)` then JSON.stringify: non-numeric strings become
	// null, and the decimal rendering follows JS rather than Go's %g. Goldens
	// produced with node (String(Number(x))).
	cases := []struct{ accountID, want string }{
		{"1000002", "1000002"},
		{"1e21", "1e+21"},
		{"0.0000001", "1e-7"},
		{"12.5", "12.5"},
		{"0x10", "16"},
		{"0b101", "5"},
		{"0o17", "15"},
		{"0B101", "5"},
		{"abc", "null"},
		{"1_000", "null"},
		{" 12 ", "12"},
		{"-0", "0"},
		{"Infinity", "null"},
		{"1e-6", "0.000001"},
		{"1234567890123456789012", "1.2345678901234568e+21"},
	}
	// One adapter (and therefore one cached token) for the whole table.
	a, counts := harness(t, []string{tokenOneBody}, []string{okSendBody})
	for index, testCase := range cases {
		cfg := config()
		cfg["account_id"] = testCase.accountID
		if result := a.Send(context.Background(), cfg, channels.Message{}, channels.SendContext{}); !result.Success {
			t.Fatalf("case %q: send failed: %q", testCase.accountID, result.Message)
		}
		want := `"agentid":` + testCase.want + `,`
		if got := counts.sendBodies[index]; !strings.Contains(got, want) {
			t.Fatalf("account_id %q -> body %q, want it to contain %q", testCase.accountID, got, want)
		}
	}
}

func TestToUserPrecedence(t *testing.T) {
	cases := []struct {
		name       string
		toUser     string
		overrideTo *string
		want       string
	}{
		{"override wins and is trimmed", "alice", str("  carol  "), "carol"},
		{"blank override falls back to config", " alice ", str("   "), "alice"},
		{"config is trimmed", " alice | bob ", nil, "alice | bob"},
		{"nothing configured defaults to @all", "", nil, "@all"},
		{"blank config defaults to @all", "   ", nil, "@all"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			a, counts := harness(t, []string{tokenOneBody}, []string{okSendBody})
			cfg := config()
			cfg["to_user"] = testCase.toUser
			if result := a.Send(context.Background(), cfg, channels.Message{}, channels.SendContext{OverrideTo: testCase.overrideTo}); !result.Success {
				t.Fatalf("send failed: %q", result.Message)
			}
			want := `{"touser":` + channelutil.JsQuote(testCase.want) + `,`
			if got := counts.sendBodies[0]; !strings.HasPrefix(got, want) {
				t.Fatalf("body = %q, want prefix %q", got, want)
			}
		})
	}
}

func TestSendTransportError(t *testing.T) {
	a, _ := harness(t, []string{tokenOneBody}, []string{okSendBody})
	// Point the send endpoint at a closed listener: the token fetch still succeeds,
	// so the failure happens inside the send request.
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	a.sendURL = closed.URL
	closed.Close()

	result := a.Send(context.Background(), config(), channels.Message{}, channels.SendContext{})
	if result.Success {
		t.Fatal("Success = true, want false")
	}
	if want := "企业微信应用号发送失败：fetch failed"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	if result.LatencyMS == nil {
		t.Fatal("LatencyMS = nil, want a measurement")
	}
}

func TestTokenFetchTransportError(t *testing.T) {
	a, _ := harness(t, []string{tokenOneBody}, []string{okSendBody})
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	a.tokenURL = closed.URL
	closed.Close()

	result := a.Send(context.Background(), config(), channels.Message{}, channels.SendContext{})
	if want := "企业微信应用号发送失败：fetch failed"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
}

func TestSendErrcodeZeroOnlySucceeds(t *testing.T) {
	// `errcode === 0` strictly: "0", 0.5, missing and non-object bodies all fail.
	cases := []struct{ name, body string }{
		{"string zero", `{"errcode":"0"}`},
		{"missing errcode", `{"errmsg":"ok"}`},
		{"json null", `null`},
		{"non-json", `ok`},
		{"empty", ``},
		{"infinite-ish", `{"errcode":1e999}`},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			a, _ := harness(t, []string{tokenOneBody}, []string{testCase.body})
			result := a.Send(context.Background(), config(), channels.Message{}, channels.SendContext{})
			if result.Success {
				t.Fatalf("Success = true for body %q", testCase.body)
			}
			if result.Raw == nil || *result.Raw != testCase.body {
				t.Fatalf("Raw = %v, want %q", result.Raw, testCase.body)
			}
		})
	}
}

func TestSendTruncatesMessageAndRaw(t *testing.T) {
	body := strings.Repeat("汉", 600)
	a, _ := harness(t, []string{tokenOneBody}, []string{body})
	result := a.Send(context.Background(), config(), channels.Message{}, channels.SendContext{})

	want := "企业微信应用号返回错误：" + strings.Repeat("汉", 200)
	if result.Message != want {
		t.Fatalf("Message runes = %d, want %d", len([]rune(result.Message)), len([]rune(want)))
	}
	if got := len(utf16.Encode([]rune(*result.Raw))); got != 500 {
		t.Fatalf("raw UTF-16 units = %d, want 500", got)
	}
}

func TestNewSharesTheProcessCache(t *testing.T) {
	// New() must hand out the package-level cache, otherwise every delivery would
	// refetch a token. Compare pointers rather than behaviour to keep this cheap.
	first, ok := New().(*adapter)
	if !ok {
		t.Fatal("New() did not return *adapter")
	}
	second, ok := New().(*adapter)
	if !ok {
		t.Fatal("New() did not return *adapter")
	}
	if first.cache != second.cache {
		t.Fatal("New() built a fresh cache per adapter, want the shared one")
	}
	if first.cache != sharedCache {
		t.Fatal("New() cache is not the package-level sharedCache")
	}
}
