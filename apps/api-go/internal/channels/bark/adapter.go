// Package bark is the Bark (Bark iOS push) channel adapter.
//
// Node counterpart: apps/api/src/channels/bark/bark.adapter.ts (BarkAdapter.send,
// 47 lines) — a plain `fetch` POST to `<base>/push`, not httpPostJson.
//
// Everything observable is reproduced: the base-URL trim, the JSON body
// `{title, body, url?, device_key}` in that member order, the title/body
// fallbacks, the conditional `url` member, the exact
// `application/json; charset=utf-8` content-type, the success predicate
// (2xx *and* a body whose `code` is absent/unparsable or exactly 200), the
// `Bark 返回 <status>：<text slice 200>` / `Bark 发送失败：<err>` copy and the
// 500-unit raw excerpt.
//
// The T4.2 brief (and docs/go-migration-exec/stage-4.md before its 2026-11-25
// correction) described "URL 拼接 <server>/<push内容> 路径编码 + level/icon
// 查询参数". The Node adapter does none of that: it posts a JSON body and never
// calls encodeURIComponent (bark.adapter.ts:20-46), and the Go port follows the
// source. The divergence is recorded in
// docs/qa-evidence/go-migration/t4.2-a-run.txt.
package bark

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/channelutil"
)

// Wire constants, verbatim from apps/api/src/channels/bark/bark.adapter.ts.
const (
	// missingSecret mirrors `缺少 Push Key`.
	missingSecret = "缺少 Push Key"
	// returnedErrorPrefix mirrors the template's `Bark 返回 ` (status follows).
	returnedErrorPrefix = "Bark 返回 "
	// sendFailedPrefix mirrors `Bark 发送失败：`.
	sendFailedPrefix = "Bark 发送失败："

	// defaultTitle mirrors `title: msg.title || 'NectarPush'`.
	defaultTitle = "NectarPush"
	// defaultBody mirrors `body: body || msg.title || 'NectarPush 消息'`.
	defaultBody = "NectarPush 消息"
	// defaultBase mirrors `cfg.url || 'https://api.day.app'`.
	defaultBase = "https://api.day.app"

	// rawLimit mirrors `text.slice(0, 500)`.
	rawLimit = 500
	// errorLimit mirrors `text.slice(0, 200)`.
	errorLimit = 200

	// sendTimeout mirrors AbortSignal.timeout(10_000).
	sendTimeout = 10 * time.Second

	// fetchFailedText is undici's TypeError message for transport faults.
	fetchFailedText = "fetch failed"
	// abortedText is the DOMException message AbortSignal.timeout produces. Note
	// it differs from the AbortController text httpPostJson adapters report.
	abortedText = "The operation was aborted due to timeout"
	// failedToParseURLPrefix mirrors the TypeError fetch throws for a URL the
	// WHATWG parser rejects.
	failedToParseURLPrefix = "Failed to parse URL from "
)

// httpClient carries the same 10 s budget AbortSignal.timeout gives the fetch.
var httpClient = &http.Client{Timeout: sendTimeout}

// adapter is the stateless Bark sender.
type adapter struct{}

// New returns the bark adapter. The constructor is the registration contract:
// internal/modules/push/adapters.go calls it once.
func New() channels.Adapter { return adapter{} }

// Type implements channels.Adapter.
func (adapter) Type() string { return channels.TypeBark }

// pushBody is the POST body. A struct, not a map, because JSON.stringify emits
// members in declaration order: title, body, url?, device_key. URL is a pointer
// with omitempty because Node spreads `...(msg.url ? { url: msg.url } : {})`.
type pushBody struct {
	Title     string  `json:"title"`
	Body      string  `json:"body"`
	URL       *string `json:"url,omitempty"`
	DeviceKey string  `json:"device_key"`
}

// Send implements channels.Adapter: guard the push key, resolve the base URL and
// the title/body fallbacks, POST the JSON body, then translate the outcome.
func (adapter) Send(ctx context.Context, cfg map[string]string, msg channels.Message, sc channels.SendContext) channels.Result {
	// if (!cfg.secret) return { success: false, message: '缺少 Push Key' }
	secret := cfg["secret"]
	if secret == "" {
		return channels.Result{Success: false, Message: missingSecret}
	}

	// Nothing before withLatency touches the network, but Node builds the
	// payload before it too; only the fetch is measured.
	target := barkBase(cfg) + "/push"
	payload, err := encodeJSON(pushBody{
		Title:     messageTitle(msg),
		Body:      messageBody(msg),
		URL:       messageURL(msg),
		DeviceKey: secret,
	})

	started := time.Now()
	if err != nil {
		return channels.Result{Success: false, Message: sendFailedPrefix + fetchFailedText, LatencyMS: elapsedMS(started)}
	}
	status, text, failure := postJSON(ctx, target, payload)
	if failure != "" {
		return channels.Result{Success: false, Message: sendFailedPrefix + failure, LatencyMS: elapsedMS(started)}
	}

	raw := truncate(text, rawLimit)
	if isSuccessStatus(status) && barkCodeAccepts(text) {
		return channels.Result{Success: true, Raw: &raw, LatencyMS: elapsedMS(started)}
	}
	return channels.Result{
		Success:   false,
		Message:   returnedErrorPrefix + itoa(status) + "：" + truncate(text, errorLimit),
		Raw:       &raw,
		LatencyMS: elapsedMS(started),
	}
}

// barkBase mirrors `(cfg.url || 'https://api.day.app').replace(/\/+$/, "")`:
// the default when the configured value is empty, then every trailing slash
// removed.
func barkBase(cfg map[string]string) string {
	base := cfg["url"]
	if base == "" {
		base = defaultBase
	}
	return strings.TrimRight(base, "/")
}

// messageTitle mirrors `msg.title || 'NectarPush'`.
func messageTitle(msg channels.Message) string {
	if msg.Title != nil && *msg.Title != "" {
		return *msg.Title
	}
	return defaultTitle
}

// messageBody mirrors `body || msg.title || 'NectarPush 消息'` where
// `body = [msg.content ?? msg.description, msg.url].filter(Boolean).join('\n')`.
func messageBody(msg channels.Message) string {
	parts := make([]string, 0, 2)
	if body := msg.Body(); body != "" {
		parts = append(parts, body)
	}
	if msg.URL != nil && *msg.URL != "" {
		parts = append(parts, *msg.URL)
	}
	if joined := strings.Join(parts, "\n"); joined != "" {
		return joined
	}
	if msg.Title != nil && *msg.Title != "" {
		return *msg.Title
	}
	return defaultBody
}

// messageURL mirrors `...(msg.url ? { url: msg.url } : {})`: an absent or empty
// url means the member is omitted entirely.
func messageURL(msg channels.Message) *string {
	if msg.URL == nil || *msg.URL == "" {
		return nil
	}
	return msg.URL
}

// isSuccessStatus mirrors `res.ok` (200-299 inclusive), which is looser than the
// 200/204 check the Discord adapter performs.
func isSuccessStatus(status int) bool {
	return status >= 200 && status <= 299
}

// barkCodeAccepts mirrors `code === undefined || code === 200`.
//
// The JS reads `(JSON.parse(text) as {code?: number}).code` inside one try:
// unparsable text, a JSON null (property access throws) and any JSON value
// without a `code` member all yield undefined and therefore pass. A `code` that
// is present but is not exactly the number 200 (a string "200", 201, 0, null)
// fails.
func barkCodeAccepts(text string) bool {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &envelope); err != nil {
		// Unparsable, or a top-level JSON value that is not an object (string,
		// number, array, null): `.code` is undefined or the access throws, both
		// of which the JS turns into undefined.
		return true
	}
	code, ok := envelope["code"]
	if !ok {
		return true
	}
	return jsonNumberEquals(code, 200)
}

// jsonNumberEquals reports whether a JSON member is exactly the number want,
// using JS semantics: 200.0 and 2e2 equal 200, while the string "200", null and
// booleans do not.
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

// postJSON performs the fetch: POST a JSON body with Bark's exact content-type,
// read the response as text, and treat any HTTP status as a normal result.
func postJSON(ctx context.Context, target string, payload []byte) (status int, body, failure string) {
	parsed, parseFailure := parseTarget(target)
	if parseFailure != "" {
		return 0, "", parseFailure
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		// undici rejects a scheme it cannot speak with the generic message.
		return 0, "", fetchFailedText
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return 0, "", failedToParseURLPrefix + target
	}
	request.Header.Set("content-type", "application/json; charset=utf-8")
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
// would have produced. Bark's fetch uses AbortSignal.timeout, whose DOMException
// says "The operation was aborted due to timeout".
func transportFailure(err error) string {
	if isTimeout(err) {
		return abortedText
	}
	return fetchFailedText
}

// isTimeout reports whether err is a deadline/timeout failure.
func isTimeout(err error) bool { return channelutil.IsTimeout(err) }

// itoa renders the status the way a JS template literal would.
func itoa(status int) string {
	if status == 0 {
		return "0"
	}
	var digits [8]byte
	position := len(digits)
	for status > 0 {
		position--
		digits[position] = byte('0' + status%10)
		status /= 10
	}
	return string(digits[position:])
}

// truncate mirrors JS `String.prototype.slice(0, limit)`, counting UTF-16 code
// units. A cut inside a surrogate pair drops that character because a Go string
// cannot hold half a pair; for every BMP script (all Chinese text) it is exact.
func truncate(s string, limit int) string { return channelutil.JsSlice(s, limit) }

// elapsedMS returns the milliseconds since started, as withLatency does.
func elapsedMS(started time.Time) *int64 {
	ms := time.Since(started).Milliseconds()
	return &ms
}
