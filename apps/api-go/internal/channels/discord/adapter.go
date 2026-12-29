// Package discord is the Discord (Discord webhook) channel adapter.
//
// Node counterpart: apps/api/src/channels/discord/discord.adapter.ts
// (DiscordAdapter.send, 33 lines).
//
// Everything observable is reproduced: the POST to the configured webhook URL,
// the request body `{content}` in that member order, the recipient-free text
// join (title / body / url), the two guard messages, the success predicate
// (HTTP 204 *or* 200 only), the `Discord 返回 <status>：<body slice 200>` /
// `Discord 发送失败：<err>` copy, the `'(204 No Content)'` raw fallback for an
// empty body, and the 2000-unit content cap plus the 500-unit raw excerpt.
package discord

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/channelutil"
)

// Wire constants, verbatim from apps/api/src/channels/discord/discord.adapter.ts.
const (
	// missingURL mirrors `缺少 Webhook URL`.
	missingURL = "缺少 Webhook URL"
	// emptyMessage mirrors `消息内容为空`.
	emptyMessage = "消息内容为空"
	// returnedErrorPrefix mirrors the template's `Discord 返回 ` (status follows).
	returnedErrorPrefix = "Discord 返回 "
	// sendFailedPrefix mirrors `Discord 发送失败：`.
	sendFailedPrefix = "Discord 发送失败："

	// contentLimit mirrors `text.slice(0, 2000)`.
	contentLimit = 2000
	// rawLimit mirrors `r.body.slice(0, 500)`.
	rawLimit = 500
	// errorLimit mirrors `r.body.slice(0, 200)`.
	errorLimit = 200

	// noContentRaw mirrors the `|| '(204 No Content)'` fallback: Discord answers a
	// successful webhook post with 204 and an empty body, and the Node adapter
	// substitutes this literal so the stored raw is never an empty string.
	noContentRaw = "(204 No Content)"

	// sendTimeout mirrors httpPostJson's 10_000 ms AbortController budget.
	sendTimeout = 10 * time.Second

	// fetchFailedText is undici's TypeError message for transport faults.
	fetchFailedText = "fetch failed"
	// abortedText is the AbortError message httpPostJson's timer produces.
	abortedText = "This operation was aborted"
	// failedToParseURLPrefix mirrors the TypeError fetch throws when the WHATWG
	// URL parser rejects the string: `Failed to parse URL from <url>`.
	failedToParseURLPrefix = "Failed to parse URL from "
)

// httpClient carries the same 10 s budget httpPostJson gives every fetch.
var httpClient = &http.Client{Timeout: sendTimeout}

// adapter is the stateless Discord webhook sender.
type adapter struct{}

// New returns the discord adapter. The constructor is the registration
// contract: internal/modules/push/adapters.go calls it once.
func New() channels.Adapter { return adapter{} }

// Type implements channels.Adapter.
func (adapter) Type() string { return channels.TypeDiscord }

// sendBody is the POST body. A struct, not a map, because JSON.stringify emits
// members in declaration order and a map would randomise them.
type sendBody struct {
	Content string `json:"content"`
}

// Send implements channels.Adapter: guard the webhook URL, build the text, then
// post it and translate every outcome into Node's copy.
func (adapter) Send(ctx context.Context, cfg map[string]string, msg channels.Message, sc channels.SendContext) channels.Result {
	// if (!cfg.url) return { success: false, message: '缺少 Webhook URL' }
	webhookURL := cfg["url"]
	if webhookURL == "" {
		return channels.Result{Success: false, Message: missingURL}
	}

	text := messageText(msg)
	if text == "" {
		return channels.Result{Success: false, Message: emptyMessage}
	}

	// withLatency starts here in Node.
	started := time.Now()
	payload, err := encodeJSON(sendBody{Content: truncate(text, contentLimit)})
	if err != nil {
		return channels.Result{Success: false, Message: sendFailedPrefix + fetchFailedText, LatencyMS: elapsedMS(started)}
	}
	status, body, failure := postJSON(ctx, webhookURL, payload)
	if failure != "" {
		return channels.Result{Success: false, Message: sendFailedPrefix + failure, LatencyMS: elapsedMS(started)}
	}

	raw := truncate(body, rawLimit)
	if status == http.StatusNoContent || status == http.StatusOK {
		// `r.body.slice(0, 500) || '(204 No Content)'`: only a truly empty body
		// takes the fallback (a whitespace body is truthy in JS).
		if raw == "" {
			raw = noContentRaw
		}
		return channels.Result{Success: true, Raw: &raw, LatencyMS: elapsedMS(started)}
	}
	return channels.Result{
		Success:   false,
		Message:   returnedErrorPrefix + itoa(status) + "：" + truncate(body, errorLimit),
		Raw:       &raw,
		LatencyMS: elapsedMS(started),
	}
}

// messageText mirrors
//
//	[msg.title, msg.content ?? msg.description, msg.url].filter(Boolean).join('\n')
//
// Note this is the plain join, not renderText: Discord never reads renderMode.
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

// itoa renders the status the way a JS template literal would, without pulling
// strconv into the hot path for a single digit-run.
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

// encodeJSON serialises a request body the way JSON.stringify does: no HTML
// escaping and no trailing newline.
func encodeJSON(v any) ([]byte, error) { return channelutil.EncodeJSON(v) }

// postJSON is the Go counterpart of httpPostJson: POST a JSON body, read the
// response as text, and treat a non-2xx status as a normal result (Node's fetch
// resolves for those; only transport faults reject). failure is "" on a
// completed round trip and Node's `(e as Error).message` otherwise.
func postJSON(ctx context.Context, target string, payload []byte) (status int, body, failure string) {
	parsed, parseFailure := parseTarget(target)
	if parseFailure != "" {
		return 0, "", parseFailure
	}
	// A scheme fetch cannot speak (ftp, htp, …) reaches undici, which rejects
	// with the generic "fetch failed" rather than a parse error.
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return 0, "", fetchFailedText
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return 0, "", failedToParseURLPrefix + target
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

// parseTarget applies the part of the WHATWG URL parser fetch requires before
// its transport runs: an absolute URL with a non-empty host. A bare path
// ("/relative"), a host without a scheme ("example.com/push") and a host
// containing a space are all ERR_INVALID_URL in Node, so they must produce the
// same copy here instead of a transport error.
func parseTarget(target string) (*url.URL, string) {
	parsed, err := url.Parse(target)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, failedToParseURLPrefix + target
	}
	return parsed, ""
}

// transportFailure maps a Go transport error onto the message Node's catch block
// would have produced for the same failure.
func transportFailure(err error) string {
	if isTimeout(err) {
		return abortedText
	}
	return fetchFailedText
}

// isTimeout reports whether err is a deadline/timeout failure.
func isTimeout(err error) bool { return channelutil.IsTimeout(err) }

// truncate mirrors JS `String.prototype.slice(0, limit)`, counting UTF-16 code
// units: a BMP character costs one unit, an astral one (emoji) two. A cut inside
// a surrogate pair drops that character because a Go string cannot hold half a
// pair; for every BMP script (all Chinese text) the result is exact.
func truncate(s string, limit int) string { return channelutil.JsSlice(s, limit) }

// elapsedMS returns the milliseconds since started, as withLatency does.
func elapsedMS(started time.Time) *int64 {
	ms := time.Since(started).Milliseconds()
	return &ms
}
