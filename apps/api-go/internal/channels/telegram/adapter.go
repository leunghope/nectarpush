// Package telegram is the Telegram (Telegram Bot API sendMessage) channel adapter.
//
// Node counterpart: apps/api/src/channels/telegram/telegram.adapter.ts
// (TelegramAdapter.send, 38 lines).
//
// Everything observable is reproduced: the URL
// https://api.telegram.org/bot<token>/sendMessage, the request body
// `{chat_id, text}` in that member order, the recipient rule
// `ctx.overrideTo?.trim() || cfg.account_id`, the two guard messages, the success
// predicate (HTTP 200 *and* a body whose `ok` member is exactly `true`), the
// `Telegram 返回错误：<body slice 200>` / `Telegram 发送失败：<err>` copy, the
// 500-unit raw excerpt and the latency withLatency attaches.
//
// The T4.2 brief (and docs/go-migration-exec/stage-4.md before its 2026-11-25
// correction) mentioned "markdown 与 text 两态（renderMode）". The Node adapter
// has no parse_mode and never reads renderMode: it only joins title/body/url
// (telegram.adapter.ts:21-28), and apps/api/test/adapters.spec.ts:156-166 pins
// exactly that. Node is the source of truth, so this port matches the source;
// the divergence is recorded in docs/qa-evidence/go-migration/t4.2-a-run.txt.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/channelutil"
)

// Wire constants, verbatim from apps/api/src/channels/telegram/telegram.adapter.ts.
const (
	// missingCredentials mirrors `缺少 Bot Token 或 Chat ID`.
	missingCredentials = "缺少 Bot Token 或 Chat ID"
	// emptyMessage mirrors `消息内容为空`.
	emptyMessage = "消息内容为空"
	// returnedErrorPrefix mirrors `Telegram 返回错误：`.
	returnedErrorPrefix = "Telegram 返回错误："
	// sendFailedPrefix mirrors `Telegram 发送失败：`.
	sendFailedPrefix = "Telegram 发送失败："

	// rawLimit mirrors `r.body.slice(0, 500)`.
	rawLimit = 500
	// errorLimit mirrors `r.body.slice(0, 200)`.
	errorLimit = 200

	// sendTimeout mirrors httpPostJson's 10_000 ms AbortController budget.
	sendTimeout = 10 * time.Second

	// fetchFailedText is what `(e as Error).message` is for undici transport
	// failures (DNS, refused connection, TLS, …): TypeError("fetch failed").
	fetchFailedText = "fetch failed"
	// abortedText is what `(e as Error).message` is when httpPostJson's
	// AbortController timer fires: DOMException AbortError, message
	// "This operation was aborted".
	abortedText = "This operation was aborted"
)

// apiBase is the Bot API root. It is a package variable only so tests can point
// the adapter at an httptest server; runtime code never writes it.
var apiBase = "https://api.telegram.org"

// httpClient carries the same 10 s budget httpPostJson gives every fetch.
var httpClient = &http.Client{Timeout: sendTimeout}

// adapter is the stateless Telegram sender.
type adapter struct{}

// New returns the telegram adapter. The constructor is the registration contract:
// internal/modules/push/adapters.go calls it once, so implementing the real
// sender in this package never has to touch the shared registry file.
func New() channels.Adapter { return adapter{} }

// Type implements channels.Adapter.
func (adapter) Type() string { return channels.TypeTelegram }

// sendMessageBody is the POST body. A struct (not a map) because Node's
// JSON.stringify emits members in declaration order: chat_id before text.
type sendMessageBody struct {
	ChatID string `json:"chat_id"`
	Text   string `json:"text"`
}

// Send implements channels.Adapter: exactly the Node order of checks — resolve
// the chat id, reject an incomplete configuration, reject empty text, then call
// the Bot API and translate every outcome into Node's copy.
func (adapter) Send(ctx context.Context, cfg map[string]string, msg channels.Message, sc channels.SendContext) channels.Result {
	// chatId = ctx.overrideTo?.trim() || cfg.account_id
	chatID := ""
	if sc.OverrideTo != nil {
		chatID = strings.TrimSpace(*sc.OverrideTo)
	}
	if chatID == "" {
		chatID = cfg["account_id"]
	}
	secret := cfg["secret"]
	if secret == "" || chatID == "" {
		return channels.Result{Success: false, Message: missingCredentials}
	}

	text := messageText(msg)
	if text == "" {
		return channels.Result{Success: false, Message: emptyMessage}
	}

	// withLatency starts here in Node: the guards above return without a
	// latencyMs, everything from the upstream call on carries one.
	started := time.Now()
	payload, err := encodeJSON(sendMessageBody{ChatID: chatID, Text: text})
	if err != nil {
		return channels.Result{Success: false, Message: sendFailedPrefix + fetchFailedText, LatencyMS: elapsedMS(started)}
	}
	status, body, failure := postJSON(ctx, apiBase+"/bot"+secret+"/sendMessage", payload)
	if failure != "" {
		return channels.Result{Success: false, Message: sendFailedPrefix + failure, LatencyMS: elapsedMS(started)}
	}
	raw := truncate(body, rawLimit)
	if status == http.StatusOK && jsonTrue(body, "ok") {
		return channels.Result{Success: true, Raw: &raw, LatencyMS: elapsedMS(started)}
	}
	return channels.Result{
		Success:   false,
		Message:   returnedErrorPrefix + truncate(body, errorLimit),
		Raw:       &raw,
		LatencyMS: elapsedMS(started),
	}
}

// messageText mirrors
//
//	[msg.title, msg.content ?? msg.description, msg.url].filter(Boolean).join('\n')
//
// The middle member is msg.Body(), which is the same `content ?? description`
// chain; `.filter(Boolean)` is the non-empty test on each part.
func messageText(msg channels.Message) string {
	parts := make([]string, 0, 3)
	if msg.Title != nil && *msg.Title != "" {
		parts = append(parts, *msg.Title)
	}
	if body := msg.Body(); body != "" {
		parts = append(parts, body)
	}
	if msg.URL != nil && *msg.URL != "" {
		parts = append(parts, *msg.URL)
	}
	return strings.Join(parts, "\n")
}

// encodeJSON serialises a request body the way JSON.stringify does: no HTML
// escaping (Go's default would rewrite `<`, `>` and `&` as \u003c/\u003e/\u0026,
// which Node leaves alone) and no trailing newline (Encoder.Encode appends one).
func encodeJSON(v any) ([]byte, error) { return channelutil.EncodeJSON(v) }

// postJSON is the Go counterpart of httpPostJson: POST a JSON body, read the
// response as text, and never treat a non-2xx status as an error (Node's fetch
// resolves for those; only transport faults throw). failure is "" on a
// completed round trip and Node's `(e as Error).message` text otherwise.
func postJSON(ctx context.Context, target string, payload []byte) (status int, body, failure string) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return 0, "", fetchFailedText
	}
	request.Header.Set("content-type", "application/json")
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

// transportFailure maps a Go transport error onto the text Node's catch block
// would have produced. Only the timeout class is distinguished: undici's
// AbortError for httpPostJson's timer says "This operation was aborted", while
// everything else is the generic "fetch failed".
func transportFailure(err error) string {
	if isTimeout(err) {
		return abortedText
	}
	return fetchFailedText
}

// isTimeout reports whether err is a deadline/timeout failure, either from the
// client's Timeout budget or from the caller's context.
func isTimeout(err error) bool { return channelutil.IsTimeout(err) }

// jsonTrue reports whether body is a JSON object whose member `key` is exactly
// the boolean true, mirroring `(r.json as {ok?:boolean})?.ok === true`: a
// missing member, a non-object body, or `{"ok":1}` all fail the test.
func jsonTrue(body, key string) bool {
	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &object); err != nil {
		return false
	}
	member, ok := object[key]
	if !ok {
		return false
	}
	return bytes.Equal(bytes.TrimSpace(member), []byte("true"))
}

// truncate mirrors JS `String.prototype.slice(0, limit)`: the limit counts
// UTF-16 code units, so a BMP character (every Chinese character) costs one unit
// while an astral one (emoji) costs two. A cut landing inside a surrogate pair
// drops that character, because a Go string cannot carry half a pair — the one
// case where the excerpt can be shorter than Node's.
func truncate(s string, limit int) string { return channelutil.JsSlice(s, limit) }

// elapsedMS returns the milliseconds since started, as withLatency does.
func elapsedMS(started time.Time) *int64 {
	ms := time.Since(started).Milliseconds()
	return &ms
}
