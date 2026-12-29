// Package test is the 微信测试号 (WeChat test-account template message) channel
// adapter.
//
// Node counterpart: apps/api/src/channels/test/test.adapter.ts
// (TestWechatAdapter), plus the shared helpers in
// apps/api/src/channels/adapter.base.ts (missingConfigMessage, renderText) and
// apps/api/src/channels/token-cache.ts (cacheKey / getCachedToken / putToken /
// invalidateToken).
//
// The Node adapter is a two-step upstream protocol:
//
//  1. GET https://api.weixin.qq.com/cgi-bin/token?grant_type=client_credential
//     &appid=<app_id>&secret=<secret> — returns access_token + expires_in;
//  2. POST https://api.weixin.qq.com/cgi-bin/message/template/send?access_token=
//     <token> with a template payload — returns errcode 0 on success.
//
// The access token is cached per (type, app_id, secret), and a send whose
// errcode is one of 40001/40014/42001 (token gone) drops the cache entry,
// fetches a fresh token and retries once (test.adapter.ts:69-85). Every failure
// after the missing-config guard carries a latency measurement
// (withLatency, adapter.base.ts:143-147), which the channel-test endpoint
// surfaces verbatim as latency_ms.
//
// Texts are copied from Node character for character, including the full-width
// colon in the error prefixes.
package test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/channelutil"
)

// Upstream endpoints (test.adapter.ts:13-14). They are package variables rather
// than constants so the tests can point them at an httptest server; production
// code never writes them.
var (
	tokenURL = "https://api.weixin.qq.com/cgi-bin/token"
	sendURL  = "https://api.weixin.qq.com/cgi-bin/message/template/send"
	// httpClient is the transport every request goes through. Node relies on
	// the global fetch; an injectable client keeps the tests hermetic.
	httpClient = &http.Client{}
)

// Error copy, verbatim from test.adapter.ts:82/88 and :90/102.
const (
	missingSuffix    = "，请在通道设置中补全"
	missingPrefix    = "缺少 "
	tokenFailedText  = "微信测试号获取令牌失败："
	sendFailedText   = "微信测试号发送失败："
	upstreamErrText  = "微信测试号返回错误："
	tokenGrantType   = "client_credential"
	defaultExpiresIn = 7200
	// requestTimeout mirrors the 10_000ms AbortController in
	// adapter.base.ts:50-97.
	requestTimeout = 10 * time.Second
	// bodyExcerptLimit / messageExcerptLimit mirror the two `slice` calls in
	// test.adapter.ts:79-88 (raw keeps 500 characters, the error text 200).
	bodyExcerptLimit    = 500
	messageExcerptLimit = 200
)

// invalidTokenCodes mirrors INVALID_TOKEN_CODES (test.adapter.ts:17): upstream
// answers meaning "the access token is gone", which are answered with one
// refresh-and-retry instead of a user-visible failure.
var invalidTokenCodes = map[float64]bool{40001: true, 40014: true, 42001: true}

// adapter implements channels.Adapter for the `test` channel type. It is
// stateless: the token cache is package level, matching the module-level cache
// Node keeps in token-cache.ts.
type adapter struct{}

// New returns the test adapter. The constructor is the registration contract:
// internal/modules/push/adapters.go calls it once (line 71).
func New() channels.Adapter { return adapter{} }

// Type implements channels.Adapter.
func (adapter) Type() string { return channels.TypeTest }

// Send implements channels.Adapter, mirroring test.adapter.ts:41-93.
//
// The missing-config guard runs before the latency window (test.adapter.ts:42-43),
// so that result has no LatencyMS — exactly like Node returning before
// withLatency is entered.
func (adapter) Send(ctx context.Context, cfg map[string]string, msg channels.Message, sc channels.SendContext) channels.Result {
	if missing := missingConfigMessage(cfg); missing != "" {
		return channels.Result{Success: false, Message: missing}
	}

	// test.adapter.ts:45 `ctx.overrideTo?.trim() || cfg.account_id?.trim()`.
	toUser := strings.TrimSpace(valueOrEmpty(sc.OverrideTo))
	if toUser == "" {
		toUser = strings.TrimSpace(cfg["account_id"])
	}
	key := cacheKey(channels.TypeTest, cfg["app_id"], cfg["secret"])

	started := now()
	result := sendTemplate(ctx, cfg, msg, toUser, key)
	latency := now().Sub(started).Milliseconds()
	result.LatencyMS = &latency
	return result
}

// sendTemplate is the body of Node's withLatency callback (test.adapter.ts:48-92):
// resolve a token, post the template message, and translate one invalid-token
// answer into a single retry. Every return inside Node's try block becomes a
// Result here; the two error branches of Node's catch are propagated as
// sendFailedText + error.
func sendTemplate(ctx context.Context, cfg map[string]string, msg channels.Message, toUser, key string) channels.Result {
	token := getCachedToken(key)
	if token == "" {
		fetched, result := fetchToken(ctx, cfg, key)
		if result != nil {
			return *result
		}
		token = fetched
	}

	body := templateBody{
		ToUser:     toUser,
		TemplateID: cfg["template_id"],
		Data: templateData{
			Title:       templateValue{Value: valueOrEmpty(msg.Title)},
			Description: templateValue{Value: valueOrEmpty(msg.Description)},
			Content:     templateValue{Value: valueOrEmpty(msg.Content)},
			Text:        templateValue{Value: channelutil.RenderText(msg)},
		},
	}
	// test.adapter.ts:67 `if (msg.url) body.url = msg.url` — falsy (absent or
	// empty) URLs are omitted from the payload, not sent as "".
	if url := valueOrEmpty(msg.URL); url != "" {
		body.URL = url
	}

	firstBody, firstJSON, err := httpPostJSON(ctx, sendURL+"?access_token="+token, body)
	if err != nil {
		return failure(sendFailedText + err.Error())
	}

	// test.adapter.ts:70-88: `errcode === 0` is a strict comparison, so only a
	// JSON number 0 counts as success (a missing errcode, or the string "0",
	// falls through to the failure branch).
	code, hasCode := errcodeOf(firstJSON)
	if hasCode && code != 0 && invalidTokenCodes[code] {
		invalidateToken(key)
		fetched, result := fetchToken(ctx, cfg, key)
		if result != nil {
			return *result
		}
		token = fetched

		retryBody, retryJSON, err := httpPostJSON(ctx, sendURL+"?access_token="+token, body)
		if err != nil {
			return failure(sendFailedText + err.Error())
		}
		if retryCode, ok := errcodeOf(retryJSON); ok && retryCode == 0 {
			return success(retryBody)
		}
		return upstreamFailure(retryBody)
	}
	if hasCode && code == 0 {
		return success(firstBody)
	}
	return upstreamFailure(firstBody)
}

// fetchToken mirrors test.adapter.ts:95-105. It reports either a token with
// its expiry, a user-facing failure message, or a transport error (which Node
// lets escape to send's catch, hence the sendFailedText prefix at the call
// site).
func fetchToken(ctx context.Context, cfg map[string]string, key string) (string, *channels.Result) {
	requestURL := tokenURL + "?grant_type=" + tokenGrantType +
		"&appid=" + encodeURIComponent(cfg["app_id"]) +
		"&secret=" + encodeURIComponent(cfg["secret"])

	parsed, err := httpGetJSON(ctx, requestURL)
	if err != nil {
		result := failure(sendFailedText + err.Error())
		return "", &result
	}

	// test.adapter.ts:101 `if (json?.errcode !== 0)` — strict, so only a JSON
	// number 0 passes; a non-JSON body (json === null) fails here.
	if code, ok := errcodeOf(parsed); !ok || code != 0 {
		result := failure(tokenFailedText + sliceJS(jsonStringify(parsed), messageExcerptLimit))
		return "", &result
	}

	object, _ := parsed.(map[string]any)
	token, _ := object["access_token"].(string)
	expiresIn := float64(defaultExpiresIn)
	if value, ok := object["expires_in"].(float64); ok {
		expiresIn = value
	}
	putToken(key, token, expiresIn)
	return token, nil
}

// missingConfigMessage mirrors missingConfigMessage in adapter.base.ts:134-140:
// every required field whose trimmed value is empty contributes its label to
// `缺少 <labels joined by 、>，请在通道设置中补全`, in schema order.
//
// The field list comes from the shared registry (the same descriptor the API
// uses to render the form and the same one validateFields reads), so the labels
// cannot drift from the config schema. Node builds the same list from
// this.configSchema.
func missingConfigMessage(cfg map[string]string) string {
	descriptor, ok := channels.Get(channels.TypeTest)
	if !ok {
		// Unreachable: registry_test.go pins all 16 descriptors in both
		// directions. Returning "" keeps the adapter usable if that ever
		// changes, and the empty-config failure then shows up upstream instead.
		return ""
	}
	var labels []string
	for _, field := range descriptor.ConfigSchema.Fields {
		if !field.Required {
			continue
		}
		if strings.TrimSpace(cfg[field.Key]) != "" {
			continue
		}
		labels = append(labels, field.Label)
	}
	if len(labels) == 0 {
		return ""
	}
	return missingPrefix + strings.Join(labels, "、") + missingSuffix
}

// templateBody is the POST payload of test.adapter.ts:57-67. Structs are used
// instead of maps so the JSON member order matches the Node object literal
// (touser, template_id, data, url) byte for byte.
type templateBody struct {
	ToUser     string       `json:"touser"`
	TemplateID string       `json:"template_id"`
	Data       templateData `json:"data"`
	URL        string       `json:"url,omitempty"`
}

type templateData struct {
	Title       templateValue `json:"title"`
	Description templateValue `json:"description"`
	Content     templateValue `json:"content"`
	Text        templateValue `json:"text"`
}

type templateValue struct {
	Value string `json:"value"`
}

// success builds the success result of test.adapter.ts:79/87: raw keeps the
// first 500 characters of the upstream body, message stays empty.
func success(body string) channels.Result {
	raw := sliceJS(body, bodyExcerptLimit)
	return channels.Result{Success: true, Raw: &raw}
}

// upstreamFailure builds test.adapter.ts:80-84/88: the error text embeds the
// first 200 characters of the upstream body, raw keeps the first 500.
func upstreamFailure(body string) channels.Result {
	raw := sliceJS(body, bodyExcerptLimit)
	return channels.Result{Success: false, Message: upstreamErrText + sliceJS(body, messageExcerptLimit), Raw: &raw}
}

func failure(message string) channels.Result {
	return channels.Result{Success: false, Message: message}
}

// ---------------------------------------------------------------------------
// HTTP helpers — the Go counterparts of httpGetJson / httpPostJson in
// adapter.base.ts:50-97.
// ---------------------------------------------------------------------------

func httpGetJSON(ctx context.Context, requestURL string) (any, error) {
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return parseJSON(string(text)), nil
}

func httpPostJSON(ctx context.Context, requestURL string, body any) (string, any, error) {
	payload := []byte(jsonStringify(body))
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, requestURL, bytes.NewReader(payload))
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", nil, err
	}
	return string(text), parseJSON(string(text)), nil
}

// parseJSON mirrors JSON.parse with the fallback adapter.base.ts:66-70 uses: an
// unparseable body becomes null rather than an error.
func parseJSON(text string) any {
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		return nil
	}
	return value
}

// jsonStringify mirrors JSON.stringify for the payloads this adapter sends and
// quotes: no HTML escaping of <, > and &, no trailing newline.
func jsonStringify(value any) string {
	if value == nil {
		return "null"
	}
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "null"
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// errcodeOf extracts a numeric errcode the way `(json as {errcode?: number})?.errcode`
// does: only a JSON number is returned, and `ok` is false when the body was not
// an object or the member was absent.
func errcodeOf(value any) (float64, bool) {
	object, ok := value.(map[string]any)
	if !ok {
		return 0, false
	}
	code, ok := object["errcode"].(float64)
	return code, ok
}

// valueOrEmpty is Node's `x ?? ”` for the message fields.
func valueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// sliceJS mirrors JavaScript's String.prototype.slice for a start-0 cut: the
// limit counts UTF-16 code units, not bytes or runes. Cutting a surrogate pair
// in half yields U+FFFD here where Node keeps a lone surrogate; upstream
// answers are ASCII/BMP JSON, so that branch is not reachable in practice.
func sliceJS(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	units := utf16.Encode([]rune(s))
	if len(units) <= limit {
		return s
	}
	return string(utf16.Decode(units[:limit]))
}

// encodeURIComponent mirrors the JS function for the two config values in the
// token URL (test.adapter.ts:98). QueryEscape differs only for a handful of
// punctuation characters (!'()*~) that never appear in WeChat app ids or
// secrets, so the escaped URL is identical where it matters.
func encodeURIComponent(value string) string {
	return strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
}

// tokenCacheTTL mirrors token-cache.ts putToken: TTL is expiresIn - 300s with a
// 60s floor, so a token is refreshed five minutes before WeChat expires it.
// The comparison is written as !(ttl >= 60) so a non-numeric expiry (NaN, which
// Node's Math.max also turns into NaN) lands on the floor instead of producing
// an undefined duration.
func tokenCacheTTL(expiresIn float64) time.Duration {
	ttl := math.Floor(expiresIn) - 300
	if !(ttl >= 60) { // also catches NaN
		ttl = 60
	}
	return time.Duration(ttl) * time.Second
}
