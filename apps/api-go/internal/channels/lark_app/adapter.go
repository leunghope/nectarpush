// Package lark_app is the Feishu (飞书) self-built-application adapter.
//
// Node counterpart: apps/api/src/channels/lark_app/lark_app.adapter.ts
// (LarkAppAdapter). It exchanges app credentials for a tenant_access_token,
// caches it, posts an IM message with a Bearer header, and on token-invalid code
// 99991663 drops the token, refetches and retries once.
package lark_app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/channelutil"
)

// Upstream endpoints, verbatim from lark_app.adapter.ts:13-14.
const (
	defaultTokenURL = "https://open.feishu.cn/open-apis/auth/v3/tenant_access_token/internal"
	defaultSendURL  = "https://open.feishu.cn/open-apis/im/v1/messages"
)

// requestTimeout mirrors httpPostJson's default timeoutMs of 10_000.
const requestTimeout = 10 * time.Second

// rawLimit / messageLimit mirror the slice(0, 500) / slice(0, 200) calls.
const (
	rawLimit     = 500
	messageLimit = 200
)

// invalidTokenCode mirrors INVALID_TOKEN_CODE = 99991663.
const invalidTokenCode = 99991663

// Defaults for the optional selects, mirroring `cfg.x || 'default'`.
const (
	defaultReceiveIDType = "chat_id"
	defaultMsgType       = "text"
)

// configField mirrors the subset of ConfigField missingConfigMessage reads.
type configField struct {
	key      string
	label    string
	required bool
}

// configSchema mirrors LarkAppAdapter.configSchema (lark_app.adapter.ts:27-43).
var configSchema = []configField{
	{key: "app_id", label: "App ID", required: true},
	{key: "secret", label: "App Secret", required: true},
	{key: "receive_id_type", label: "接收 ID 类型", required: false},
	{key: "receive_id", label: "接收 ID", required: true},
	{key: "msg_type", label: "消息类型", required: false},
}

// sharedCache is the process-wide cache backing New(), mirroring the Node
// module-level Map. Tests construct adapters with their own cache instead.
var sharedCache = channelutil.NewTokenCache()

// adapter holds the seams tests need.
type adapter struct {
	cache    *channelutil.TokenCache
	client   *http.Client
	now      func() time.Time
	tokenURL string
	sendURL  string
}

// New returns the lark_app adapter wired to the shared token cache.
func New() channels.Adapter {
	return &adapter{
		cache:    sharedCache,
		client:   &http.Client{},
		now:      time.Now,
		tokenURL: defaultTokenURL,
		sendURL:  defaultSendURL,
	}
}

// Type implements channels.Adapter.
func (adapter) Type() string { return channels.TypeLarkApp }

// Send implements channels.Adapter, following LarkAppAdapter.send:
//
//	missing config  -> 缺少 … (no latency)
//	cached token    -> reused without touching the token endpoint
//	code 99991663   -> invalidate + refetch + one retry
func (a *adapter) Send(ctx context.Context, cfg map[string]string, msg channels.Message, sc channels.SendContext) channels.Result {
	if missing := missingConfigMessage(cfg); missing != "" {
		return channels.Result{Success: false, Message: missing}
	}

	// `ctx.overrideTo?.trim() || cfg.receive_id?.trim()` — no literal default;
	// receive_id is required, so this is always non-empty here.
	receiveID := ""
	if sc.OverrideTo != nil {
		receiveID = strings.TrimSpace(*sc.OverrideTo)
	}
	if receiveID == "" {
		receiveID = strings.TrimSpace(cfg["receive_id"])
	}
	receiveIDType := cfg["receive_id_type"]
	if receiveIDType == "" {
		receiveIDType = defaultReceiveIDType
	}
	msgType := cfg["msg_type"]
	if msgType == "" {
		msgType = defaultMsgType
	}
	key := channelutil.CacheKey(channels.TypeLarkApp, cfg["app_id"], cfg["secret"])
	sendURL := a.sendEndpoint() + "?receive_id_type=" + jsEncodeURIComponent(receiveIDType)

	return channelutil.WithLatency(func() channels.Result {
		token, cached := a.tokenCache().Get(key, a.clock())
		if !cached {
			got := a.fetchToken(ctx, cfg)
			if !got.ok {
				return channels.Result{Success: false, Message: got.message}
			}
			token = got.token
			a.tokenCache().Put(key, token, got.expiresIn, a.clock())
		}

		body := buildBody(msgType, msg, receiveID)
		first := a.postJSON(ctx, sendURL, body, "Bearer "+token)
		if first.err != nil {
			return channels.Result{Success: false, Message: "飞书自建应用发送失败：" + fetchErrorText(first.err)}
		}

		code, hasCode := first.code()
		// `code !== 0 && code === INVALID_TOKEN_CODE` reduces to the second test.
		if hasCode && code == invalidTokenCode {
			a.tokenCache().Invalidate(key)
			got := a.fetchToken(ctx, cfg)
			if !got.ok {
				return channels.Result{Success: false, Message: got.message}
			}
			token = got.token
			a.tokenCache().Put(key, token, got.expiresIn, a.clock())

			retry := a.postJSON(ctx, sendURL, body, "Bearer "+token)
			if retry.err != nil {
				return channels.Result{Success: false, Message: "飞书自建应用发送失败：" + fetchErrorText(retry.err)}
			}
			if retryCode, retryOK := retry.code(); retryOK && retryCode == 0 {
				raw := channelutil.JsSlice(retry.body, rawLimit)
				return channels.Result{Success: true, Raw: &raw}
			}
			raw := channelutil.JsSlice(retry.body, rawLimit)
			return channels.Result{
				Success: false,
				Message: "飞书自建应用返回错误：" + channelutil.JsSlice(retry.body, messageLimit),
				Raw:     &raw,
			}
		}

		if hasCode && code == 0 {
			raw := channelutil.JsSlice(first.body, rawLimit)
			return channels.Result{Success: true, Raw: &raw}
		}
		raw := channelutil.JsSlice(first.body, rawLimit)
		return channels.Result{
			Success: false,
			Message: "飞书自建应用返回错误：" + channelutil.JsSlice(first.body, messageLimit),
			Raw:     &raw,
		}
	})
}

// tokenResult is the union returned by fetchToken.
type tokenResult struct {
	ok        bool
	token     string
	expiresIn float64
	message   string
}

// fetchToken mirrors LarkAppAdapter.fetchToken: POST {app_id, app_secret} and
// require code === 0. Unlike corp_app the failure text uses the *raw* body.
func (a *adapter) fetchToken(ctx context.Context, cfg map[string]string) tokenResult {
	// JSON.stringify({ app_id, app_secret }): app_secret comes from cfg.secret.
	body := `{"app_id":` + channelutil.JsQuote(cfg["app_id"]) + `,"app_secret":` + channelutil.JsQuote(cfg["secret"]) + `}`
	reply := a.postJSON(ctx, a.tokenEndpoint(), body, "")
	if reply.err != nil {
		return tokenResult{message: "飞书自建应用发送失败：" + fetchErrorText(reply.err)}
	}

	object, isObject := reply.parsed.(map[string]any)
	code, hasCode := numberField(object, isObject, "code")
	if !hasCode || code != 0 {
		return tokenResult{message: "飞书自建应用获取令牌失败：" + channelutil.JsSlice(reply.body, messageLimit)}
	}

	// `json.tenant_access_token as string` is undefined when absent; the header
	// template then renders "Bearer undefined" — kept for parity.
	token := "undefined"
	if value, ok := object["tenant_access_token"].(string); ok {
		token = value
	}
	// `json.expire ?? 7200`
	expiresIn := 7200.0
	if value, present := object["expire"]; present && value != nil {
		expiresIn = jsNumberValue(value)
	}
	return tokenResult{ok: true, token: token, expiresIn: expiresIn}
}

// buildBody mirrors LarkAppAdapter.buildBody.
//
// For interactive messages the card is JSON-stringified into the `content`
// *string* field, so its quotes are escaped twice on the wire; header is
// appended after elements, matching Node's insertion order.
func buildBody(msgType string, msg channels.Message, receiveID string) string {
	text := channelutil.RenderText(msg)
	if msgType == "interactive" {
		card := `{"config":{"wide_screen_mode":true,"enable_forward":true},"elements":[{"tag":"div","text":{"tag":"lark_md","content":` +
			channelutil.JsQuote(text) + `}}]`
		if msg.Title != nil && *msg.Title != "" {
			card += `,"header":{"title":{"tag":"plain_text","content":` + channelutil.JsQuote(*msg.Title) + `}}`
		}
		card += `}`
		return `{"receive_id":` + channelutil.JsQuote(receiveID) + `,"msg_type":"interactive","content":` + channelutil.JsQuote(card) + `}`
	}
	// `content: JSON.stringify({ text: channelutil.RenderText(msg) })`
	content := `{"text":` + channelutil.JsQuote(text) + `}`
	return `{"receive_id":` + channelutil.JsQuote(receiveID) + `,"msg_type":"text","content":` + channelutil.JsQuote(content) + `}`
}

// httpJSONReply is the subset of httpPostJson this adapter reads.
type httpJSONReply struct {
	status   int
	body     string
	parsed   any
	parsedOK bool
	err      error
}

// code implements `(json as {code?: number})?.code` under JS strict comparison.
func (r httpJSONReply) code() (float64, bool) {
	object, isObject := r.parsed.(map[string]any)
	return numberField(object, isObject, "code")
}

// numberField reads a numeric field from a decoded JSON object.
func numberField(object map[string]any, isObject bool, key string) (float64, bool) {
	if !isObject {
		return 0, false
	}
	value, ok := object[key].(float64)
	return value, ok
}

// postJSON mirrors httpPostJson: POST JSON, optional extra header, read body text
// and parse it without failing on a non-JSON payload.
func (a *adapter) postJSON(ctx context.Context, target, body, authorization string) httpJSONReply {
	if !isParseableURL(target) {
		return httpJSONReply{err: urlParseError{target: target}}
	}
	requestCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, target, strings.NewReader(body))
	if err != nil {
		return httpJSONReply{err: urlParseError{target: target}}
	}
	request.Header.Set("content-type", "application/json")
	if authorization != "" {
		// Header names are case-insensitive; Node sends `authorization`.
		request.Header.Set("authorization", authorization)
	}

	client := a.client
	if client == nil {
		client = &http.Client{}
	}
	response, err := client.Do(request)
	if err != nil {
		return httpJSONReply{err: err}
	}
	defer func() { _ = response.Body.Close() }()
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		return httpJSONReply{err: err}
	}

	reply := httpJSONReply{status: response.StatusCode, body: string(payload)}
	var decoded any
	if err := json.Unmarshal(payload, &decoded); err == nil {
		reply.parsed = decoded
		reply.parsedOK = true
	}
	return reply
}

// isParseableURL mirrors fetch()'s pre-flight failure on an unparseable URL.
func isParseableURL(target string) bool {
	parsed, err := url.Parse(target)
	return err == nil && parsed.IsAbs()
}

// tokenCache returns the injected cache, falling back to the shared one.
func (a *adapter) tokenCache() *channelutil.TokenCache {
	if a.cache != nil {
		return a.cache
	}
	return sharedCache
}

// clock returns the injected clock, defaulting to time.Now.
func (a *adapter) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

// tokenEndpoint returns the injected token endpoint.
func (a *adapter) tokenEndpoint() string {
	if a.tokenURL != "" {
		return a.tokenURL
	}
	return defaultTokenURL
}

// sendEndpoint returns the injected send endpoint.
func (a *adapter) sendEndpoint() string {
	if a.sendURL != "" {
		return a.sendURL
	}
	return defaultSendURL
}

// missingConfigMessage mirrors missingConfigMessage() in adapter.base.ts:75-81.
func missingConfigMessage(cfg map[string]string) string {
	missing := make([]string, 0, len(configSchema))
	for _, schemaField := range configSchema {
		if schemaField.required && strings.TrimSpace(cfg[schemaField.key]) == "" {
			missing = append(missing, schemaField.label)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return "缺少 " + strings.Join(missing, "、") + "，请在通道设置中补全"
}

// urlParseError is a URL that fetch() refuses before issuing a request.
type urlParseError struct{ target string }

// Error renders Node's TypeError text.
func (e urlParseError) Error() string { return "Failed to parse URL from " + e.target }

// fetchErrorText renders a transport error the way Node's fetch reports it.
func fetchErrorText(err error) string {
	var parseError urlParseError
	if errors.As(err, &parseError) {
		return parseError.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "The operation was aborted due to timeout"
	}
	var netError net.Error
	if errors.As(err, &netError) && netError.Timeout() {
		return "The operation was aborted due to timeout"
	}
	return "fetch failed"
}

// jsEncodeURIComponent mirrors encodeURIComponent.
func jsEncodeURIComponent(value string) string { return channelutil.EncodeURIComponent(value) }

// jsNumberValue mirrors Number(value) for an already-decoded JSON value.
func jsNumberValue(value any) float64 {
	switch decoded := value.(type) {
	case float64:
		return decoded
	case string:
		return jsNumberStringValue(decoded)
	case bool:
		if decoded {
			return 1
		}
		return 0
	case nil:
		return 0
	default:
		return math.NaN()
	}
}

// jsNumberStringValue mirrors Number(s) for a string (see corp_app for notes).
func jsNumberStringValue(value string) float64 { return channelutil.NumberStringValue(value) }
