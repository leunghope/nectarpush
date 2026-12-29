// Package corp_app is the WeCom (企业微信) application-account adapter.
//
// Node counterpart: apps/api/src/channels/corp_app/corp_app.adapter.ts
// (CorpAppAdapter). Unlike corp, this channel needs an access token: it fetches
// one from gettoken, caches it (5 minutes short of the upstream lifetime), sends
// via message/send, and on an invalid-token errcode drops the cached token,
// refetches and retries once.
package corp_app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/channelutil"
)

// Upstream endpoints, verbatim from corp_app.adapter.ts:13-14.
const (
	defaultTokenURL = "https://qyapi.weixin.qq.com/cgi-bin/gettoken"
	defaultSendURL  = "https://qyapi.weixin.qq.com/cgi-bin/message/send"
)

// requestTimeout mirrors httpGetJson/httpPostJson's default timeoutMs of 10_000.
const requestTimeout = 10 * time.Second

// rawLimit / messageLimit mirror the slice(0, 500) / slice(0, 200) calls.
const (
	rawLimit     = 500
	messageLimit = 200
)

// defaultToUser is `'@all'` in the Node adapter.
const defaultToUser = "@all"

// defaultMessageType is `cfg.msg_type || 'markdown'`.
const defaultMessageType = "markdown"

// invalidTokenCodes mirrors INVALID_TOKEN_CODES = new Set([40001, 40014, 42001]).
var invalidTokenCodes = map[float64]struct{}{
	40001: {},
	40014: {},
	42001: {},
}

// configField mirrors the subset of ConfigField missingConfigMessage reads.
type configField struct {
	key      string
	label    string
	required bool
}

// configSchema mirrors CorpAppAdapter.configSchema (corp_app.adapter.ts:28-44);
// only the first three are required, so only they can be reported missing.
var configSchema = []configField{
	{key: "app_id", label: "CorpID", required: true},
	{key: "secret", label: "CorpSecret", required: true},
	{key: "account_id", label: "AgentID", required: true},
	{key: "to_user", label: "接收成员", required: false},
	{key: "msg_type", label: "消息类型", required: false},
}

// sharedCache is the process-wide cache backing New(), mirroring the Node
// module-level Map. Tests construct adapters with their own cache instead.
var sharedCache = channelutil.NewTokenCache()

// adapter holds the seams tests need: the cached-token store, a clock, the HTTP
// client and both endpoints. Production values are the Node constants.
type adapter struct {
	cache    *channelutil.TokenCache
	client   *http.Client
	now      func() time.Time
	tokenURL string
	sendURL  string
}

// New returns the corp_app adapter wired to the shared token cache.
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
func (adapter) Type() string { return channels.TypeCorpApp }

// Send implements channels.Adapter, following CorpAppAdapter.send:
//
//	missing config   -> 缺少 … (no latency)
//	cached token     -> reused without touching gettoken
//	token fetch fail -> 企业微信应用号获取令牌失败：… (inside withLatency)
//	invalid token    -> invalidate + refetch + one retry
func (a *adapter) Send(ctx context.Context, cfg map[string]string, msg channels.Message, sc channels.SendContext) channels.Result {
	if missing := missingConfigMessage(cfg); missing != "" {
		return channels.Result{Success: false, Message: missing}
	}

	toUser := ""
	if sc.OverrideTo != nil {
		toUser = strings.TrimSpace(*sc.OverrideTo)
	}
	if toUser == "" {
		toUser = strings.TrimSpace(cfg["to_user"])
	}
	if toUser == "" {
		toUser = defaultToUser
	}
	// `Number(cfg.account_id)`: a JSON null when the string is not numeric.
	agentID := jsNumber(cfg["account_id"])
	key := channelutil.CacheKey(channels.TypeCorpApp, cfg["app_id"], cfg["secret"])
	msgType := cfg["msg_type"]
	if msgType == "" {
		msgType = defaultMessageType
	}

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

		body := buildBody(msgType, msg, toUser, agentID)
		first := a.postJSON(ctx, a.sendEndpoint()+"?access_token="+token, body)
		if first.err != nil {
			return channels.Result{Success: false, Message: "企业微信应用号发送失败：" + fetchErrorText(first.err)}
		}

		errcode, hasErrcode := first.errcode()
		// `errcode !== 0 && errcode !== undefined && INVALID_TOKEN_CODES.has(errcode)`:
		// the Set rejects undefined and every non-number, so a string code takes the
		// plain-failure branch below rather than triggering a retry.
		if hasErrcode && errcode != 0 {
			if _, invalid := invalidTokenCodes[errcode]; invalid {
				a.tokenCache().Invalidate(key)
				got := a.fetchToken(ctx, cfg)
				if !got.ok {
					return channels.Result{Success: false, Message: got.message}
				}
				token = got.token
				a.tokenCache().Put(key, token, got.expiresIn, a.clock())

				retry := a.postJSON(ctx, a.sendEndpoint()+"?access_token="+token, body)
				if retry.err != nil {
					return channels.Result{Success: false, Message: "企业微信应用号发送失败：" + fetchErrorText(retry.err)}
				}
				if retryErrcode, retryOK := retry.errcode(); retryOK && retryErrcode == 0 {
					raw := channelutil.JsSlice(retry.body, rawLimit)
					return channels.Result{Success: true, Raw: &raw}
				}
				raw := channelutil.JsSlice(retry.body, rawLimit)
				return channels.Result{
					Success: false,
					Message: "企业微信应用号返回错误：" + channelutil.JsSlice(retry.body, messageLimit),
					Raw:     &raw,
				}
			}
		}

		if hasErrcode && errcode == 0 {
			raw := channelutil.JsSlice(first.body, rawLimit)
			return channels.Result{Success: true, Raw: &raw}
		}
		raw := channelutil.JsSlice(first.body, rawLimit)
		return channels.Result{
			Success: false,
			Message: "企业微信应用号返回错误：" + channelutil.JsSlice(first.body, messageLimit),
			Raw:     &raw,
		}
	})
}

// tokenResult is the union returned by fetchToken: either a token or a
// fully-formatted failure message.
type tokenResult struct {
	ok        bool
	token     string
	expiresIn float64
	message   string
}

// fetchToken mirrors CorpAppAdapter.fetchToken: GET gettoken and require
// errcode === 0. Note the failure text stringifies the *parsed* JSON, not the
// raw body, and reports 无响应体 when the body was not JSON (r.json == null).
func (a *adapter) fetchToken(ctx context.Context, cfg map[string]string) tokenResult {
	target := a.tokenEndpoint() +
		"?corpid=" + jsEncodeURIComponent(cfg["app_id"]) +
		"&corpsecret=" + jsEncodeURIComponent(cfg["secret"])
	reply := a.getJSON(ctx, target)
	if reply.err != nil {
		return tokenResult{message: "企业微信应用号发送失败：" + fetchErrorText(reply.err)}
	}

	object, isObject := reply.parsed.(map[string]any)
	errcode, hasErrcode := numberField(object, isObject, "errcode")
	if !hasErrcode || errcode != 0 {
		detail := "无响应体"
		if reply.parsed != nil {
			detail = channelutil.JsSlice(compactJSON(reply.body), messageLimit)
		}
		return tokenResult{message: "企业微信应用号获取令牌失败：" + detail}
	}

	// `json.access_token as string` is undefined when absent, and a template
	// literal renders undefined as "undefined" — kept for parity.
	token := "undefined"
	if value, ok := object["access_token"].(string); ok {
		token = value
	}
	// `json.expires_in ?? 7200`
	expiresIn := 7200.0
	if value, present := object["expires_in"]; present && value != nil {
		expiresIn = jsNumberValue(value)
	}
	return tokenResult{ok: true, token: token, expiresIn: expiresIn}
}

// buildBody mirrors CorpAppAdapter.buildBody. Keys follow Node's insertion
// order; agentid is emitted as a JS number or null (Number() of a non-numeric
// string), never as a string.
func buildBody(msgType string, msg channels.Message, toUser string, agentID float64) string {
	var builder strings.Builder
	builder.WriteString(`{"touser":`)
	builder.WriteString(channelutil.JsQuote(toUser))
	builder.WriteString(`,"agentid":`)
	builder.WriteString(jsNumberString(agentID))
	builder.WriteString(`,"msgtype":`)

	switch msgType {
	case "textcard":
		title := "NectarPush"
		if msg.Title != nil && *msg.Title != "" {
			title = *msg.Title
		}
		description := joinTruthy(msg.Description, msg.Content, msg.URL)
		link := ""
		if msg.URL != nil {
			link = *msg.URL
		}
		builder.WriteString(`"textcard","textcard":{"title":`)
		builder.WriteString(channelutil.JsQuote(title))
		builder.WriteString(`,"description":`)
		builder.WriteString(channelutil.JsQuote(description))
		builder.WriteString(`,"url":`)
		builder.WriteString(channelutil.JsQuote(link))
		builder.WriteString(`}}`)
	case "text":
		builder.WriteString(`"text","text":{"content":`)
		builder.WriteString(channelutil.JsQuote(channelutil.RenderText(msg)))
		builder.WriteString(`}}`)
	default:
		// Anything other than textcard/text renders as markdown, including an
		// explicitly empty or unknown msg_type.
		builder.WriteString(`"markdown","markdown":{"content":`)
		builder.WriteString(channelutil.JsQuote(channelutil.RenderText(msg)))
		builder.WriteString(`}}`)
	}
	return builder.String()
}

// joinTruthy mirrors `[a, b, c].filter(Boolean).join('\n')`: nil and empty
// strings are dropped, everything else joined with a newline.
func joinTruthy(values ...*string) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		if value != nil && *value != "" {
			parts = append(parts, *value)
		}
	}
	return strings.Join(parts, "\n")
}

// httpJSONReply is the subset of httpPostJson/httpGetJson this adapter reads.
type httpJSONReply struct {
	status   int
	body     string
	parsed   any
	parsedOK bool
	err      error
}

// errcode implements `(json as {errcode?: number})?.errcode` under JS strict
// comparison: only a JSON number counts, so `"40001"` is not a token error.
func (r httpJSONReply) errcode() (float64, bool) {
	object, isObject := r.parsed.(map[string]any)
	return numberField(object, isObject, "errcode")
}

// numberField reads a numeric field from a decoded JSON object.
func numberField(object map[string]any, isObject bool, key string) (float64, bool) {
	if !isObject {
		return 0, false
	}
	value, ok := object[key].(float64)
	return value, ok
}

// getJSON mirrors httpGetJson: GET, read the body, parse it but never fail on a
// non-JSON payload (Node reports json=null instead of throwing).
func (a *adapter) getJSON(ctx context.Context, target string) httpJSONReply {
	if !isParseableURL(target) {
		return httpJSONReply{err: urlParseError{target: target}}
	}
	requestCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, target, nil)
	if err != nil {
		return httpJSONReply{err: urlParseError{target: target}}
	}

	response, err := a.do(request)
	if err != nil {
		return httpJSONReply{err: err}
	}
	defer func() { _ = response.Body.Close() }()
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		return httpJSONReply{err: err}
	}
	return decodeJSONReply(response.StatusCode, payload)
}

// postJSON mirrors httpPostJson: POST with content-type application/json and a
// JSON.stringify'd body.
func (a *adapter) postJSON(ctx context.Context, target, body string) httpJSONReply {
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

	response, err := a.do(request)
	if err != nil {
		return httpJSONReply{err: err}
	}
	defer func() { _ = response.Body.Close() }()
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		return httpJSONReply{err: err}
	}
	return decodeJSONReply(response.StatusCode, payload)
}

// decodeJSONReply parses the body without surfacing parse failures.
func decodeJSONReply(status int, payload []byte) httpJSONReply {
	reply := httpJSONReply{status: status, body: string(payload)}
	var decoded any
	if err := json.Unmarshal(payload, &decoded); err == nil {
		reply.parsed = decoded
		reply.parsedOK = true
	}
	return reply
}

// do runs the request with the injected client, defaulting when absent.
func (a *adapter) do(request *http.Request) (*http.Response, error) {
	client := a.client
	if client == nil {
		client = &http.Client{}
	}
	return client.Do(request)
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

// tokenEndpoint returns the injected token endpoint, defaulting to gettoken.
func (a *adapter) tokenEndpoint() string {
	if a.tokenURL != "" {
		return a.tokenURL
	}
	return defaultTokenURL
}

// sendEndpoint returns the injected send endpoint, defaulting to message/send.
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

// jsEncodeURIComponent mirrors encodeURIComponent: UTF-8 percent-encoding that
// leaves A-Za-z0-9-_.!~*'() alone and uses uppercase hex.
func jsEncodeURIComponent(value string) string { return channelutil.EncodeURIComponent(value) }

// jsNumber mirrors Number(string): trimmed decimal, hex, Infinity and empty
// string are all handled the way V8 does; anything else is NaN.
func jsNumber(value string) float64 { return jsNumberStringValue(value) }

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

// jsNumberStringValue mirrors Number(s) for a string.
//
// Notable cases: "" -> 0, "0x10" -> 16, "1_000" -> NaN (Go's ParseFloat would
// accept underscores in some forms), "Infinity" -> +Inf, " 12 " -> 12.
func jsNumberStringValue(value string) float64 { return channelutil.NumberStringValue(value) }

// jsNumberString renders a float64 the way JSON.stringify renders a JS number,
// or null for NaN/±Infinity.
func jsNumberString(value float64) string {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return "null"
	}
	if value == 0 {
		// Covers -0: String(-0) and JSON.stringify(-0) are both "0".
		return "0"
	}
	sign := ""
	if value < 0 {
		sign = "-"
		value = -value
	}
	// Shortest round-tripping digits, then place the decimal point per
	// Number::toString (ECMA-262 §6.1.6.1.20).
	scientific := strconv.FormatFloat(value, 'e', -1, 64)
	mantissa, exponentText, _ := strings.Cut(scientific, "e")
	digits := strings.Replace(mantissa, ".", "", 1)
	exponent, err := strconv.Atoi(exponentText)
	if err != nil {
		return sign + mantissa
	}
	n := exponent + 1
	k := len(digits)
	switch {
	case k <= n && n <= 21:
		return sign + digits + strings.Repeat("0", n-k)
	case 0 < n && n <= 21:
		return sign + digits[:n] + "." + digits[n:]
	case -6 < n && n <= 0:
		return sign + "0." + strings.Repeat("0", -n) + digits
	default:
		exponentText = strconv.Itoa(n - 1)
		if n-1 >= 0 {
			exponentText = "+" + exponentText
		}
		if k == 1 {
			return sign + digits + "e" + exponentText
		}
		return sign + digits[:1] + "." + digits[1:] + "e" + exponentText
	}
}

// compactJSON reproduces JSON.stringify's whitespace-free rendering of an
// already-validated JSON text, preserving key order (which encoding/json would
// lose). String contents are copied verbatim, so escapes and number spellings
// are not normalised — see the deviations section of the run evidence.
func compactJSON(text string) string {
	var builder strings.Builder
	builder.Grow(len(text))
	inString := false
	escaped := false
	for index := 0; index < len(text); index++ {
		char := text[index]
		switch {
		case inString:
			builder.WriteByte(char)
			if escaped {
				escaped = false
				continue
			}
			switch char {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
		case char == '"':
			inString = true
			builder.WriteByte(char)
		case char == ' ', char == '\t', char == '\n', char == '\r':
			// Insignificant outside a string.
		default:
			builder.WriteByte(char)
		}
	}
	return builder.String()
}
