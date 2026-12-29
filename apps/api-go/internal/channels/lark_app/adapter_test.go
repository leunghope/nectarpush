package lark_app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/channelutil"
)

// str returns a pointer to value for the optional Message fields.
func str(value string) *string { return &value }

const (
	tokenOneBody = `{"code":0,"tenant_access_token":"TOKEN1","expire":7200}`
	tokenTwoBody = `{"code":0,"tenant_access_token":"TOKEN2","expire":7200}`
	okSendBody   = `{"code":0,"msg":"ok"}`
)

// baseTime is the frozen clock all harnesses start from.
var baseTime = time.Date(2026, 5, 4, 12, 0, 0, 0, time.UTC)

// counters records what both upstream endpoints saw, so tests can assert call
// counts (the proof that the token cache is actually used) and request shapes.
type counters struct {
	mu  sync.Mutex
	now time.Time

	tokenCalls  int
	tokenMethod []string
	tokenPath   []string
	tokenQuery  []string
	tokenBody   []string

	sendCalls  int
	sendMethod []string
	sendPath   []string
	sendQuery  []string
	sendAuth   []string
	sendType   []string
	sendBody   []string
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
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read token request body: %v", err)
		}
		counts.mu.Lock()
		counts.tokenCalls++
		call := counts.tokenCalls
		counts.tokenMethod = append(counts.tokenMethod, r.Method)
		counts.tokenPath = append(counts.tokenPath, r.URL.Path)
		counts.tokenQuery = append(counts.tokenQuery, r.URL.RawQuery)
		counts.tokenBody = append(counts.tokenBody, string(payload))
		counts.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(pickBody(tokenBodies, call)))
	}))
	t.Cleanup(tokenServer.Close)

	sendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read send request body: %v", err)
		}
		counts.mu.Lock()
		counts.sendCalls++
		call := counts.sendCalls
		counts.sendMethod = append(counts.sendMethod, r.Method)
		counts.sendPath = append(counts.sendPath, r.URL.Path)
		counts.sendQuery = append(counts.sendQuery, r.URL.RawQuery)
		counts.sendAuth = append(counts.sendAuth, r.Header.Get("authorization"))
		counts.sendType = append(counts.sendType, r.Header.Get("content-type"))
		counts.sendBody = append(counts.sendBody, string(payload))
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

// config is a complete lark_app config.
func config() map[string]string {
	return map[string]string{
		"app_id":     "cli_x",
		"secret":     "s3cret",
		"receive_id": "chat1",
	}
}

func TestTypeMatchesRegistryConstant(t *testing.T) {
	if got := New().Type(); got != channels.TypeLarkApp {
		t.Fatalf("Type() = %q, want %q", got, channels.TypeLarkApp)
	}
	if got := New().Type(); got != "lark_app" {
		t.Fatalf("Type() = %q, want %q", got, "lark_app")
	}
}

func TestSendMissingConfig(t *testing.T) {
	cases := []struct {
		name string
		cfg  map[string]string
		want string
	}{
		{"empty", map[string]string{}, "缺少 App ID、App Secret、接收 ID，请在通道设置中补全"},
		{"blank secret", map[string]string{"app_id": "a", "secret": "  "}, "缺少 App Secret、接收 ID，请在通道设置中补全"},
		{"blank receive", map[string]string{"app_id": "a", "secret": "b", "receive_id": "\t"}, "缺少 接收 ID，请在通道设置中补全"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			subject, counts := harness(t, []string{tokenOneBody}, []string{okSendBody})
			result := subject.Send(context.Background(), testCase.cfg, channels.Message{Content: str("C")}, channels.SendContext{})
			if result.Success {
				t.Fatalf("Success = true, want false")
			}
			if result.Message != testCase.want {
				t.Fatalf("Message = %q, want %q", result.Message, testCase.want)
			}
			if result.LatencyMS != nil {
				t.Fatalf("LatencyMS = %d, want nil (missing config is outside withLatency)", *result.LatencyMS)
			}
			if result.Raw != nil {
				t.Fatalf("Raw = %q, want nil", *result.Raw)
			}
			if counts.tokenCallsCount() != 0 || counts.sendCallsCount() != 0 {
				t.Fatalf("upstream calls = %d/%d, want 0/0", counts.tokenCallsCount(), counts.sendCallsCount())
			}
		})
	}
}

// TestTokenCacheFirstFetchReuseAndExpiry is the required three-part proof:
// first send fetches, second send reuses (token endpoint still called once),
// and after the TTL the token is refetched.
//
// expires_in 7200 -> ttl = max(60, 7200-300) = 6900s.
func TestTokenCacheFirstFetchReuseAndExpiry(t *testing.T) {
	subject, counts := harness(t, []string{tokenOneBody, tokenTwoBody}, []string{okSendBody})
	cfg := config()
	message := channels.Message{Content: str("C")}

	first := subject.Send(context.Background(), cfg, message, channels.SendContext{})
	if !first.Success {
		t.Fatalf("first send failed: %s", first.Message)
	}
	if counts.tokenCallsCount() != 1 || counts.sendCallsCount() != 1 {
		t.Fatalf("after first send: token/send = %d/%d, want 1/1", counts.tokenCallsCount(), counts.sendCallsCount())
	}
	if got := counts.sendAuth[0]; got != "Bearer TOKEN1" {
		t.Fatalf("first authorization = %q, want %q", got, "Bearer TOKEN1")
	}

	// Second send: identical credentials must hit the cache.
	counts.mu.Lock()
	counts.now = baseTime.Add(6899 * time.Second)
	counts.mu.Unlock()
	second := subject.Send(context.Background(), cfg, message, channels.SendContext{})
	if !second.Success {
		t.Fatalf("second send failed: %s", second.Message)
	}
	if counts.tokenCallsCount() != 1 {
		t.Fatalf("token endpoint calls = %d after reuse, want 1 (cache must serve it)", counts.tokenCallsCount())
	}
	if counts.sendCallsCount() != 2 {
		t.Fatalf("send calls = %d, want 2", counts.sendCallsCount())
	}
	if got := counts.sendAuth[1]; got != "Bearer TOKEN1" {
		t.Fatalf("second authorization = %q, want re-used %q", got, "Bearer TOKEN1")
	}

	// Exactly at expiresAt the cache treats the entry as expired (Date.now() >= expiresAt).
	counts.mu.Lock()
	counts.now = baseTime.Add(6900 * time.Second)
	counts.mu.Unlock()
	third := subject.Send(context.Background(), cfg, message, channels.SendContext{})
	if !third.Success {
		t.Fatalf("third send failed: %s", third.Message)
	}
	if counts.tokenCallsCount() != 2 {
		t.Fatalf("token endpoint calls = %d after expiry, want 2", counts.tokenCallsCount())
	}
	if got := counts.sendAuth[2]; got != "Bearer TOKEN2" {
		t.Fatalf("third authorization = %q, want refreshed %q", got, "Bearer TOKEN2")
	}
}

// TestTokenExpiryFromExpireField proves `json.expire ?? 7200` is honoured:
// expire 100 -> ttl = max(60, 100-300) = 60s.
func TestTokenExpiryFromExpireField(t *testing.T) {
	shortBody := `{"code":0,"tenant_access_token":"TOKEN1","expire":100}`
	subject, counts := harness(t, []string{shortBody, tokenTwoBody}, []string{okSendBody})
	cfg := config()
	message := channels.Message{Content: str("C")}

	subject.Send(context.Background(), cfg, message, channels.SendContext{})

	counts.mu.Lock()
	counts.now = baseTime.Add(59 * time.Second)
	counts.mu.Unlock()
	subject.Send(context.Background(), cfg, message, channels.SendContext{})
	if counts.tokenCallsCount() != 1 {
		t.Fatalf("token calls = %d at +59s, want 1", counts.tokenCallsCount())
	}

	counts.mu.Lock()
	counts.now = baseTime.Add(60 * time.Second)
	counts.mu.Unlock()
	subject.Send(context.Background(), cfg, message, channels.SendContext{})
	if counts.tokenCallsCount() != 2 {
		t.Fatalf("token calls = %d at +60s, want 2", counts.tokenCallsCount())
	}
}

// TestInvalidTokenRefetchesAndRetriesOnce covers code 99991663.
func TestInvalidTokenRefetchesAndRetriesOnce(t *testing.T) {
	sendBodies := []string{`{"code":99991663,"msg":"invalid access token"}`, okSendBody}
	subject, counts := harness(t, []string{tokenOneBody, tokenTwoBody}, sendBodies)
	cfg := config()
	message := channels.Message{Content: str("C")}

	result := subject.Send(context.Background(), cfg, message, channels.SendContext{})
	if !result.Success {
		t.Fatalf("send failed: %s", result.Message)
	}
	if got, want := counts.tokenCallsCount(), 2; got != want {
		t.Fatalf("token calls = %d, want %d", got, want)
	}
	if got, want := counts.sendCallsCount(), 2; got != want {
		t.Fatalf("send calls = %d, want %d", got, want)
	}
	if got := counts.sendAuth; got[0] != "Bearer TOKEN1" || got[1] != "Bearer TOKEN2" {
		t.Fatalf("authorization sequence = %v, want [Bearer TOKEN1 Bearer TOKEN2]", got)
	}
	if result.Raw == nil || *result.Raw != okSendBody {
		t.Fatalf("Raw = %v, want %q", result.Raw, okSendBody)
	}

	// The refreshed token is cached: a further send must not refetch.
	again := subject.Send(context.Background(), cfg, message, channels.SendContext{})
	if !again.Success {
		t.Fatalf("follow-up send failed: %s", again.Message)
	}
	if counts.tokenCallsCount() != 2 {
		t.Fatalf("token calls = %d after follow-up, want 2", counts.tokenCallsCount())
	}
	if got := counts.sendAuth[2]; got != "Bearer TOKEN2" {
		t.Fatalf("follow-up authorization = %q, want %q", got, "Bearer TOKEN2")
	}
}

// TestRetryFailureUsesRetryBody asserts the second response's body is reported.
func TestRetryFailureUsesRetryBody(t *testing.T) {
	sendBodies := []string{`{"code":99991663,"msg":"expired"}`, `{"code":230002,"msg":"bad receive_id"}`}
	subject, counts := harness(t, []string{tokenOneBody, tokenTwoBody}, sendBodies)

	result := subject.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{})
	if result.Success {
		t.Fatalf("Success = true, want false")
	}
	want := "飞书自建应用返回错误：" + sendBodies[1]
	if result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	if result.Raw == nil || *result.Raw != sendBodies[1] {
		t.Fatalf("Raw = %v, want %q", result.Raw, sendBodies[1])
	}
	if result.LatencyMS == nil {
		t.Fatalf("LatencyMS = nil, want a value")
	}
	if counts.sendCallsCount() != 2 {
		t.Fatalf("send calls = %d, want 2 (single retry only)", counts.sendCallsCount())
	}
}

// TestInvalidTokenRefetchFailureStops asserts a failed refetch aborts the retry.
func TestInvalidTokenRefetchFailureStops(t *testing.T) {
	tokenBodies := []string{tokenOneBody, `{"code":10003,"msg":"invalid param"}`}
	sendBodies := []string{`{"code":99991663,"msg":"expired"}`}
	subject, counts := harness(t, tokenBodies, sendBodies)

	result := subject.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{})
	if result.Success {
		t.Fatalf("Success = true, want false")
	}
	if want := "飞书自建应用获取令牌失败：" + tokenBodies[1]; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	if counts.sendCallsCount() != 1 {
		t.Fatalf("send calls = %d, want 1 (no retry when refetch fails)", counts.sendCallsCount())
	}
	if result.LatencyMS == nil {
		t.Fatalf("LatencyMS = nil, want a value")
	}
}

// TestTokenFetchFailureUsesRawBody pins the raw-body failure text (corp_app
// stringifies JSON instead — the two adapters differ here).
func TestTokenFetchFailureUsesRawBody(t *testing.T) {
	tokenBodies := []string{`{ "code": 10003, "msg": "invalid param" }`}
	subject, counts := harness(t, tokenBodies, []string{okSendBody})

	result := subject.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{})
	if result.Success {
		t.Fatalf("Success = true, want false")
	}
	// The raw body is reported verbatim, whitespace included.
	want := "飞书自建应用获取令牌失败：" + tokenBodies[0]
	if result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	if counts.sendCallsCount() != 0 {
		t.Fatalf("send calls = %d, want 0", counts.sendCallsCount())
	}
	if result.LatencyMS == nil {
		t.Fatalf("LatencyMS = nil, want a value (token fetch is inside withLatency)")
	}
}

// TestTokenFetchNonJSONBody covers `json?.code !== 0` when JSON.parse fails.
func TestTokenFetchNonJSONBody(t *testing.T) {
	subject, _ := harness(t, []string{"oops"}, []string{okSendBody})
	result := subject.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{})
	if want := "飞书自建应用获取令牌失败：oops"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	if result.Success {
		t.Fatalf("Success = true, want false")
	}
}

// TestTokenFetchWithoutTokenUsesUndefinedLiteral mirrors `as string` on a
// missing field, which the header template renders as "Bearer undefined".
func TestTokenFetchWithoutTokenUsesUndefinedLiteral(t *testing.T) {
	subject, counts := harness(t, []string{`{"code":0,"expire":7200}`}, []string{okSendBody})
	result := subject.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{})
	if !result.Success {
		t.Fatalf("send failed: %s", result.Message)
	}
	if got := counts.sendAuth[0]; got != "Bearer undefined" {
		t.Fatalf("authorization = %q, want %q", got, "Bearer undefined")
	}
}

func TestTokenRequestShape(t *testing.T) {
	subject, counts := harness(t, []string{tokenOneBody}, []string{okSendBody})
	subject.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{})

	if got := counts.tokenMethod[0]; got != http.MethodPost {
		t.Fatalf("token method = %q, want POST", got)
	}
	if got := counts.tokenPath[0]; got != "/" {
		t.Fatalf("token path = %q, want /", got)
	}
	if got := counts.tokenQuery[0]; got != "" {
		t.Fatalf("token query = %q, want empty", got)
	}
	// Field order and names are app_id / app_secret, and secret is *not* trimmed.
	want := `{"app_id":"cli_x","app_secret":"s3cret"}`
	if got := counts.tokenBody[0]; got != want {
		t.Fatalf("token body = %q, want %q", got, want)
	}
}

func TestSendRequestShape(t *testing.T) {
	subject, counts := harness(t, []string{tokenOneBody}, []string{okSendBody})
	cfg := config()
	cfg["receive_id_type"] = "open_id"
	subject.Send(context.Background(), cfg, channels.Message{Content: str("C")}, channels.SendContext{})

	if got := counts.sendMethod[0]; got != http.MethodPost {
		t.Fatalf("send method = %q, want POST", got)
	}
	if got := counts.sendPath[0]; got != "/" {
		t.Fatalf("send path = %q, want /", got)
	}
	if got := counts.sendQuery[0]; got != "receive_id_type=open_id" {
		t.Fatalf("send query = %q, want %q", got, "receive_id_type=open_id")
	}
	if got := counts.sendType[0]; got != "application/json" {
		t.Fatalf("content-type = %q, want application/json", got)
	}
	if got := counts.sendAuth[0]; got != "Bearer TOKEN1" {
		t.Fatalf("authorization = %q, want %q", got, "Bearer TOKEN1")
	}
}

// TestReceiveIDTypeIsEncoded asserts encodeURIComponent on the query value.
func TestReceiveIDTypeIsEncoded(t *testing.T) {
	subject, counts := harness(t, []string{tokenOneBody}, []string{okSendBody})
	cfg := config()
	cfg["receive_id_type"] = "a b+c"
	subject.Send(context.Background(), cfg, channels.Message{Content: str("C")}, channels.SendContext{})
	if want := "receive_id_type=a%20b%2Bc"; counts.sendQuery[0] != want {
		t.Fatalf("query = %q, want %q", counts.sendQuery[0], want)
	}
}

// TestDefaults pins `cfg.receive_id_type || 'chat_id'` and `cfg.msg_type || 'text'`.
func TestDefaults(t *testing.T) {
	subject, counts := harness(t, []string{tokenOneBody}, []string{okSendBody})
	subject.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{})

	if got := counts.sendQuery[0]; got != "receive_id_type=chat_id" {
		t.Fatalf("query = %q, want %q", got, "receive_id_type=chat_id")
	}
	want := `{"receive_id":"chat1","msg_type":"text","content":"{\"text\":\"C\"}"}`
	if got := counts.sendBody[0]; got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
}

// TestReceiveIDPrecedence covers `ctx.overrideTo?.trim() || cfg.receive_id?.trim()`.
func TestReceiveIDPrecedence(t *testing.T) {
	cases := []struct {
		name       string
		overrideTo *string
		receiveID  string
		wantBody   string
	}{
		{
			name:       "override wins",
			overrideTo: str("  ou_1  "),
			receiveID:  "chat1",
			wantBody:   `{"receive_id":"ou_1","msg_type":"text","content":"{\"text\":\"C\"}"}`,
		},
		{
			name:       "blank override falls back",
			overrideTo: str("   "),
			receiveID:  "  chat2  ",
			wantBody:   `{"receive_id":"chat2","msg_type":"text","content":"{\"text\":\"C\"}"}`,
		},
		{
			name:      "no override",
			receiveID: "chat1",
			wantBody:  `{"receive_id":"chat1","msg_type":"text","content":"{\"text\":\"C\"}"}`,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			subject, counts := harness(t, []string{tokenOneBody}, []string{okSendBody})
			cfg := config()
			cfg["receive_id"] = testCase.receiveID
			subject.Send(context.Background(), cfg, channels.Message{Content: str("C")}, channels.SendContext{OverrideTo: testCase.overrideTo})
			if got := counts.sendBody[0]; got != testCase.wantBody {
				t.Fatalf("body = %q, want %q", got, testCase.wantBody)
			}
		})
	}
}

func TestBuildBodyText(t *testing.T) {
	cases := []struct {
		name    string
		message channels.Message
		want    string
	}{
		{
			name:    "title description url",
			message: channels.Message{Title: str("T"), Description: str("D"), URL: str("U")},
			want:    `{"receive_id":"chat1","msg_type":"text","content":"{\"text\":\"T\\nD\\nU\"}"}`,
		},
		{
			name:    "escapes quotes backslash newline",
			message: channels.Message{Content: str("a\"b\\c\nd")},
			want:    `{"receive_id":"chat1","msg_type":"text","content":"{\"text\":\"a\\\"b\\\\c\\nd\"}"}`,
		},
		{
			name:    "code render mode",
			message: channels.Message{Content: str("x"), RenderMode: channels.RenderCode},
			want:    "{\"receive_id\":\"chat1\",\"msg_type\":\"text\",\"content\":\"{\\\"text\\\":\\\"```\\\\nx\\\\n```\\\"}\"}",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := buildBody("text", testCase.message, "chat1"); got != testCase.want {
				t.Fatalf("buildBody = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestBuildBodyInteractive(t *testing.T) {
	cases := []struct {
		name    string
		message channels.Message
		want    string
	}{
		{
			name:    "with title appends header after elements",
			message: channels.Message{Title: str("T"), Description: str("D"), URL: str("U")},
			want:    `{"receive_id":"chat1","msg_type":"interactive","content":"{\"config\":{\"wide_screen_mode\":true,\"enable_forward\":true},\"elements\":[{\"tag\":\"div\",\"text\":{\"tag\":\"lark_md\",\"content\":\"T\\nD\\nU\"}}],\"header\":{\"title\":{\"tag\":\"plain_text\",\"content\":\"T\"}}}"}`,
		},
		{
			name:    "without title omits header",
			message: channels.Message{Content: str("plain")},
			want:    `{"receive_id":"chat1","msg_type":"interactive","content":"{\"config\":{\"wide_screen_mode\":true,\"enable_forward\":true},\"elements\":[{\"tag\":\"div\",\"text\":{\"tag\":\"lark_md\",\"content\":\"plain\"}}]}"}`,
		},
		{
			name:    "empty title is falsy",
			message: channels.Message{Title: str(""), Content: str("plain")},
			want:    `{"receive_id":"chat1","msg_type":"interactive","content":"{\"config\":{\"wide_screen_mode\":true,\"enable_forward\":true},\"elements\":[{\"tag\":\"div\",\"text\":{\"tag\":\"lark_md\",\"content\":\"plain\"}}]}"}`,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := buildBody("interactive", testCase.message, "chat1"); got != testCase.want {
				t.Fatalf("buildBody = %q, want %q", got, testCase.want)
			}
		})
	}
}

// TestMessageTypeSelection asserts msg_type is forwarded (empty -> text).
func TestMessageTypeSelection(t *testing.T) {
	subject, counts := harness(t, []string{tokenOneBody}, []string{okSendBody})
	cfg := config()
	cfg["msg_type"] = "interactive"
	subject.Send(context.Background(), cfg, channels.Message{Content: str("C")}, channels.SendContext{})
	if !strings.Contains(counts.sendBody[0], `"msg_type":"interactive"`) {
		t.Fatalf("body = %q, want interactive", counts.sendBody[0])
	}
}

// TestRenderText pins the shared template helper.
func TestRenderText(t *testing.T) {
	cases := []struct {
		name    string
		message channels.Message
		want    string
	}{
		{"title content url", channels.Message{Title: str("T"), Content: str("C"), URL: str("U")}, "T\nC\nU"},
		{"description fallback", channels.Message{Description: str("D")}, "D"},
		{"content wins over description", channels.Message{Content: str("C"), Description: str("D")}, "C"},
		{"empty content shadows description", channels.Message{Content: str(""), Description: str("D")}, ""},
		{"code mode", channels.Message{Content: str("C"), RenderMode: channels.RenderCode}, "```\nC\n```"},
		{"code mode empty body", channels.Message{Content: str(""), RenderMode: channels.RenderCode}, ""},
		{"all empty", channels.Message{Title: str(""), Content: str(""), URL: str("")}, ""},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := channelutil.RenderText(testCase.message); got != testCase.want {
				t.Fatalf("renderText = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestSendTransportError(t *testing.T) {
	subject, _ := harness(t, []string{tokenOneBody}, []string{okSendBody})
	subject.sendURL = "http://127.0.0.1:1/nope"
	result := subject.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{})
	if result.Success {
		t.Fatalf("Success = true, want false")
	}
	if want := "飞书自建应用发送失败：fetch failed"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
}

func TestTokenFetchTransportError(t *testing.T) {
	subject, _ := harness(t, []string{tokenOneBody}, []string{okSendBody})
	subject.tokenURL = "http://127.0.0.1:1/nope"
	result := subject.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{})
	if result.Success {
		t.Fatalf("Success = true, want false")
	}
	if want := "飞书自建应用发送失败：fetch failed"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
}

// TestUnparseableURL pins fetch()'s pre-flight TypeError text.
func TestUnparseableURL(t *testing.T) {
	subject, _ := harness(t, []string{tokenOneBody}, []string{okSendBody})
	subject.sendURL = "://bad"
	result := subject.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{})
	// The query string is part of the URL fetch() reports.
	if want := "飞书自建应用发送失败：Failed to parse URL from ://bad?receive_id_type=chat_id"; result.Message != want {
		t.Fatalf("Message = %q, want %q", result.Message, want)
	}
	if result.Success {
		t.Fatalf("Success = true, want false")
	}
}

// TestSendTruncatesMessageAndRaw pins slice(0,200) / slice(0,500).
func TestSendTruncatesMessageAndRaw(t *testing.T) {
	body := `{"code":1,"msg":"` + strings.Repeat("x", 600) + `"}`
	subject, _ := harness(t, []string{tokenOneBody}, []string{body})
	result := subject.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{})

	if result.Success {
		t.Fatalf("Success = true, want false")
	}
	if want := "飞书自建应用返回错误：" + body[:200]; result.Message != want {
		t.Fatalf("Message length/mismatch: len=%d", len(result.Message))
	}
	if result.Raw == nil || *result.Raw != body[:500] {
		t.Fatalf("Raw mismatch: len=%d", len(*result.Raw))
	}
}

// TestSendCodeZeroOnlySucceeds asserts strict `code === 0`.
func TestSendCodeZeroOnlySucceeds(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"zero", `{"code":0}`, true},
		{"nonzero", `{"code":1}`, false},
		{"missing", `{"msg":"ok"}`, false},
		{"string zero", `{"code":"0"}`, false},
		{"non json", `ok`, false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			subject, _ := harness(t, []string{tokenOneBody}, []string{testCase.body})
			result := subject.Send(context.Background(), config(), channels.Message{Content: str("C")}, channels.SendContext{})
			if result.Success != testCase.want {
				t.Fatalf("Success = %v, want %v (body %q)", result.Success, testCase.want, testCase.body)
			}
		})
	}
}

// TestNewSharesTheProcessCache documents that New() wires the package cache.
func TestNewSharesTheProcessCache(t *testing.T) {
	first, ok := New().(*adapter)
	if !ok {
		t.Fatalf("New() did not return *adapter")
	}
	second, ok := New().(*adapter)
	if !ok {
		t.Fatalf("New() did not return *adapter")
	}
	if first.cache != second.cache || first.cache != sharedCache {
		t.Fatalf("New() must share the process-wide cache")
	}
}

// TestJSSlice pins UTF-16 semantics.
func TestJSSlice(t *testing.T) {
	cases := []struct {
		value string
		limit int
		want  string
	}{
		{"abcdef", 3, "abc"},
		{"abc", 10, "abc"},
		{"abc", 0, ""},
		{"中文", 1, "中"},
		{"中文", 2, "中文"},
		// A 2-unit emoji cannot be represented once split, so it is dropped
		// rather than emitted as a lone surrogate (documented deviation).
		{"a😀b", 2, "a"},
		{"a😀b", 3, "a😀"},
	}
	for _, testCase := range cases {
		if got := channelutil.JsSlice(testCase.value, testCase.limit); got != testCase.want {
			t.Fatalf("channelutil.JsSlice(%q, %d) = %q, want %q", testCase.value, testCase.limit, got, testCase.want)
		}
	}
}

// TestEncodeURIComponent pins the unreserved set and uppercase hex.
func TestEncodeURIComponent(t *testing.T) {
	cases := []struct{ value, want string }{
		{"chat_id", "chat_id"},
		{"a b", "a%20b"},
		{"a+b", "a%2Bb"},
		{"中文", "%E4%B8%AD%E6%96%87"},
		{"-_.!~*'()", "-_.!~*'()"},
		{"/", "%2F"},
	}
	for _, testCase := range cases {
		if got := jsEncodeURIComponent(testCase.value); got != testCase.want {
			t.Fatalf("jsEncodeURIComponent(%q) = %q, want %q", testCase.value, got, testCase.want)
		}
	}
}
