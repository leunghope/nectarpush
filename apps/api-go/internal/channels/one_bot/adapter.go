// Package one_bot is the QQ（OneBot） (OneBot 11 HTTP API) channel adapter.
//
// Node counterpart: apps/api/src/channels/one_bot/one_bot.adapter.ts
// (OneBotAdapter.send, 69 lines).
//
// Everything observable is reproduced: the missing-config message built from the
// schema's required fields in declaration order, the `overrideTo`/`account_id`
// trim, the `/send_msg` suffix rule, the optional Bearer header, the
// group/private body branch with `Number(accountId)` for group_id and a string
// user_id, `renderText` (the only adapter here that honours renderMode), the
// success predicate (HTTP 200 *and* `retcode === 0`), the
// `message ?? wording ?? body slice` fallback chain and the
// `QQ（OneBot）返回错误：` / `QQ（OneBot）发送失败：` copy.
//
// The T4.2 brief (and docs/go-migration-exec/stage-4.md before its 2026-11-25
// correction) described "send_private_msg/send_group_msg + group:xxx 前缀解析".
// The Node adapter uses neither: it always POSTs /send_msg and switches
// message_type inside the body (one_bot.adapter.ts:44-51). The Go port follows
// the source; the divergence is recorded in
// docs/qa-evidence/go-migration/t4.2-a-run.txt.
package one_bot

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/channelutil"
)

// Wire constants, verbatim from apps/api/src/channels/one_bot/one_bot.adapter.ts.
const (
	// urlLabel is the `url` field label; accountLabel is the `account_id` one.
	urlLabel     = "OneBot 服务地址"
	accountLabel = "QQ 号 / 群号"

	// missingSeparator mirrors the `、` join inside
	// `缺少 ${labels.join('、')}，请在通道设置中补全`.
	missingSeparator = "、"

	// returnedErrorPrefix mirrors `QQ（OneBot）返回错误：`.
	returnedErrorPrefix = "QQ（OneBot）返回错误："
	// sendFailedPrefix mirrors `QQ（OneBot）发送失败：`.
	sendFailedPrefix = "QQ（OneBot）发送失败："

	// rawLimit mirrors `r.body.slice(0, 500)`.
	rawLimit = 500
	// errorLimit mirrors `r.body.slice(0, 200)`.
	errorLimit = 200
	// sendMessagePath mirrors the `/send_msg` suffix rule.
	sendMessagePath = "/send_msg"

	// sendTimeout mirrors httpPostJson's 10_000 ms AbortController budget.
	sendTimeout = 10 * time.Second

	// fetchFailedText is undici's TypeError message for transport faults.
	fetchFailedText = "fetch failed"
	// abortedText is the AbortError message httpPostJson's timer produces.
	abortedText = "This operation was aborted"
	// failedToParseURLPrefix mirrors the TypeError fetch throws for a URL the
	// WHATWG parser rejects.
	failedToParseURLPrefix = "Failed to parse URL from "
)

// httpClient carries the same 10 s budget httpPostJson gives every fetch.
var httpClient = &http.Client{Timeout: sendTimeout}

// adapter is the stateless OneBot sender.
type adapter struct{}

// New returns the one_bot adapter. The constructor is the registration contract:
// internal/modules/push/adapters.go calls it once.
func New() channels.Adapter { return adapter{} }

// Type implements channels.Adapter.
func (adapter) Type() string { return channels.TypeOneBot }

// groupBody is the group branch. MessageType is the literal 'group';
// GroupID is a JSON number because the JS passes `Number(accountId)`.
type groupBody struct {
	MessageType string   `json:"message_type"`
	GroupID     jsNumber `json:"group_id"`
	Message     string   `json:"message"`
	AutoEscape  bool     `json:"auto_escape"`
}

// privateBody is the private branch. UserID stays a string: the JS passes
// `accountId` unchanged, so a QQ number with leading zeros survives.
type privateBody struct {
	MessageType string `json:"message_type"`
	UserID      string `json:"user_id"`
	Message     string `json:"message"`
	AutoEscape  bool   `json:"auto_escape"`
}

// jsNumber marshals a JavaScript `Number(accountId)` result: a finite integral
// value as an integer literal, anything else as `null` (JSON.stringify turns NaN
// and ±Infinity into null).
type jsNumber struct {
	value float64
	ok    bool
}

// MarshalJSON implements json.Marshaler.
func (n jsNumber) MarshalJSON() ([]byte, error) {
	if !n.ok || math.IsNaN(n.value) || math.IsInf(n.value, 0) {
		return []byte("null"), nil
	}
	if n.value == math.Trunc(n.value) && math.Abs(n.value) < 1e21 {
		return strconv.AppendInt(nil, int64(n.value), 10), nil
	}
	return strconv.AppendFloat(nil, n.value, 'g', -1, 64), nil
}

// Send implements channels.Adapter, in Node's order: missing-config check,
// recipient resolution, URL normalisation, then the post and its outcome.
func (adapter) Send(ctx context.Context, cfg map[string]string, msg channels.Message, sc channels.SendContext) channels.Result {
	// const missing = missingConfigMessage(this.configSchema, cfg)
	if missing := missingConfigMessage(cfg); missing != "" {
		return channels.Result{Success: false, Message: missing}
	}

	// accountId = ctx.overrideTo?.trim() || cfg.account_id?.trim()
	accountID := ""
	if sc.OverrideTo != nil {
		accountID = strings.TrimSpace(*sc.OverrideTo)
	}
	if accountID == "" {
		accountID = strings.TrimSpace(cfg["account_id"])
	}
	isGroup := cfg["target_type"] == "group"
	target := sendURL(cfg["url"])
	text := channelutil.RenderText(msg)

	payload, err := encodeJSON(bodyFor(isGroup, accountID, text))

	started := time.Now()
	if err != nil {
		return channels.Result{Success: false, Message: sendFailedPrefix + fetchFailedText, LatencyMS: elapsedMS(started)}
	}
	authorization := authorizationHeader(cfg["secret"])
	status, body, failure := postJSON(ctx, target, payload, authorization)
	if failure != "" {
		return channels.Result{Success: false, Message: sendFailedPrefix + failure, LatencyMS: elapsedMS(started)}
	}

	raw := truncate(body, rawLimit)
	if status == http.StatusOK && retcodeIsZero(body) {
		return channels.Result{Success: true, Raw: &raw, LatencyMS: elapsedMS(started)}
	}
	return channels.Result{
		Success:   false,
		Message:   returnedErrorPrefix + failureDetail(body),
		Raw:       &raw,
		LatencyMS: elapsedMS(started),
	}
}

// bodyFor builds the branch-specific body, keeping the member order the JS
// object literal declares.
func bodyFor(isGroup bool, accountID, text string) any {
	if isGroup {
		return groupBody{
			MessageType: "group",
			GroupID:     jsNumberFromString(accountID),
			Message:     text,
			AutoEscape:  false,
		}
	}
	return privateBody{
		MessageType: "private",
		UserID:      accountID,
		Message:     text,
		AutoEscape:  false,
	}
}

// jsNumberFromString reproduces JS `Number(x)`: an empty or whitespace-only
// string is 0, a decimal literal parses, and anything else is NaN (serialised as
// null). ParseFloat already accepts exponent and Infinity literals, so only JS's
// hex/octal/binary forms ("0x10", "0o17", "0b101") differ; real OneBot account ids
// are plain decimal digits.
func jsNumberFromString(raw string) jsNumber {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return jsNumber{value: 0, ok: true}
	}
	value, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		return jsNumber{}
	}
	return jsNumber{value: value, ok: true}
}

// missingConfigMessage mirrors missingConfigMessage(this.configSchema, cfg): the
// required fields are `url` (OneBot 服务地址) then `account_id` (QQ 号 / 群号),
// each tested with `!cfg[key]?.trim()`, and the labels are joined in declaration
// order.
func missingConfigMessage(cfg map[string]string) string {
	labels := make([]string, 0, 2)
	if strings.TrimSpace(cfg["url"]) == "" {
		labels = append(labels, urlLabel)
	}
	if strings.TrimSpace(cfg["account_id"]) == "" {
		labels = append(labels, accountLabel)
	}
	if len(labels) == 0 {
		return ""
	}
	return "缺少 " + strings.Join(labels, missingSeparator) + "，请在通道设置中补全"
}

// sendURL mirrors `base.replace(/\/+$/, ”)` followed by
// `base.endsWith('/send_msg') ? base : base + '/send_msg'`.
func sendURL(raw string) string {
	base := strings.TrimRight(raw, "/")
	if strings.HasSuffix(base, sendMessagePath) {
		return base
	}
	return base + sendMessagePath
}

// authorizationHeader mirrors `cfg.secret ? { authorization: 'Bearer ' + secret }
// : {}`: an empty secret adds no header at all.
func authorizationHeader(secret string) string {
	if secret == "" {
		return ""
	}
	return "Bearer " + secret
}

// retcodeIsZero mirrors `retcode === 0`: only the number zero passes, so a
// missing member, a string "0" or null all fail.
func retcodeIsZero(body string) bool {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &envelope); err != nil {
		return false
	}
	retcode, ok := envelope["retcode"]
	if !ok {
		return false
	}
	return jsonNumberEquals(retcode, 0)
}

// failureDetail mirrors `wording ?? r.body.slice(0, 200)` where the JS reads
// `json?.message ?? json?.wording` first: a non-empty result wins, otherwise the
// raw body excerpt is used.
func failureDetail(body string) string {
	if wording, ok := wordingFrom(body); ok {
		return wording
	}
	return truncate(body, errorLimit)
}

// wordingFrom mirrors the two chained reads:
//
//	const wording = (r.json as {message?: string})?.message
//	  ?? (r.json as {wording?: string})?.wording;
//
// `??` only falls through on null/undefined, so a member that is absent, JSON
// null or a non-object body all yield the fallback. A present non-string value
// is coerced by the template literal (${detail}); this port renders scalars the
// way String() would and treats arrays/objects as the fallback, which is the
// only place a JS value could stringify to something a Go string cannot hold.
func wordingFrom(body string) (string, bool) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &envelope); err != nil {
		return "", false
	}
	for _, key := range []string{"message", "wording"} {
		member, ok := envelope[key]
		if !ok {
			continue
		}
		if text, ok := jsonText(member); ok {
			// An empty string is a *present* value: `??` does not fall through
			// on it, so it must win over `wording` and over the body excerpt.
			return text, true
		}
	}
	return "", false
}

// jsonText renders a JSON member the way a JS template literal would for the
// scalars OneBot implementations actually return: a string as itself, a number
// in its shortest form, a boolean as true/false. Null/absent/object/array are
// not representable here and report ok=false so the caller falls through.
func jsonText(member json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(member)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	var text string
	if err := json.Unmarshal(trimmed, &text); err == nil {
		return text, true
	}
	var number json.Number
	if err := json.Unmarshal(trimmed, &number); err == nil {
		return string(number), true
	}
	var boolean bool
	if err := json.Unmarshal(trimmed, &boolean); err == nil {
		if boolean {
			return "true", true
		}
		return "false", true
	}
	return "", false
}

// jsonNumberEquals reports whether a JSON member is exactly the number want,
// using JS semantics: 0.0 equals 0 while "0", null and false do not.
func jsonNumberEquals(raw json.RawMessage, want float64) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var value float64
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return false
	}
	return value == want
}

// encodeJSON serialises the body the way JSON.stringify does: no HTML escaping
// and no trailing newline.
func encodeJSON(v any) ([]byte, error) { return channelutil.EncodeJSON(v) }

// postJSON is the Go counterpart of httpPostJson: POST a JSON body with the
// given headers, read the response as text, and treat any HTTP status as a
// normal result (only transport faults reject).
func postJSON(ctx context.Context, target string, payload []byte, authorization string) (status int, body, failure string) {
	parsed, parseFailure := parseTarget(target)
	if parseFailure != "" {
		return 0, "", parseFailure
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return 0, "", fetchFailedText
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return 0, "", failedToParseURLPrefix + target
	}
	request.Header.Set("content-type", "application/json")
	if authorization != "" {
		request.Header.Set("authorization", authorization)
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return 0, "", transportFailure(err)
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return 0, "", fetchFailedText
	}
	return response.StatusCode, string(raw), ""
}

// parseTarget applies the part of the WHATWG URL parser fetch requires before
// its transport runs: an absolute URL with a non-empty host.
func parseTarget(target string) (*url.URL, string) {
	parsed, err := url.Parse(target)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, failedToParseURLPrefix + target
	}
	return parsed, ""
}

// transportFailure maps a Go transport error onto the message Node's catch block
// would have produced.
func transportFailure(err error) string {
	if isTimeout(err) {
		return abortedText
	}
	return fetchFailedText
}

// isTimeout reports whether err is a deadline/timeout failure.
func isTimeout(err error) bool { return channelutil.IsTimeout(err) }

// truncate mirrors JS `String.prototype.slice(0, limit)`, counting UTF-16 code
// units. A cut inside a surrogate pair drops that character because a Go string
// cannot hold half a pair; for every BMP script (all Chinese text) it is exact.
func truncate(s string, limit int) string { return channelutil.JsSlice(s, limit) }

// elapsedMS returns the milliseconds since started, as withLatency does.
func elapsedMS(started time.Time) *int64 {
	ms := time.Since(started).Milliseconds()
	return &ms
}
