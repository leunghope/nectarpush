// Package webhook is the Webhook (custom JSON webhook) channel adapter.
//
// Node counterpart: apps/api/src/channels/webhook/webhook.adapter.ts
// (WebhookAdapter). Send() posts the user's JSON template to an arbitrary HTTPS
// URL; the template is filled with five `$`-variables before the request and is
// never re-serialised, so it must already be valid JSON.
//
// Two details are load-bearing and easy to get wrong:
//
//   - The five substitutions run as five sequential String.replaceAll calls, in
//     the order title, description, content, url, to. A variable's *value* can
//     therefore contain a later variable and be substituted again (Node does the
//     same: a title of "$url" ends up as the URL). Order is part of behaviour.
//   - replaceAll takes JS replacement *patterns*, not literal text: `$$` becomes
//     `$`, `$&` becomes the matched variable name, “ $` “ the prefix and `$'`
//     the suffix. Since msg fields are only escaped for `"` and newline, a
//     message whose text contains one of those sequences is expanded by Node —
//     reproduced faithfully in replaceAll/expand below.
package webhook

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/channelutil"
)

// defaultTemplate mirrors `'{"text": "$title $description"}'`
// (webhook.adapter.ts:53), used when `other` is absent or blank.
const defaultTemplate = `{"text": "$title $description"}`

// requestTimeout mirrors AbortSignal.timeout(10_000).
const requestTimeout = 10 * time.Second

// rawLimit mirrors the three `slice(0, 500)` calls on the upstream body.
const rawLimit = 500

// adapter is the stateless webhook sender. client is injectable for tests;
// New wires a default one.
type adapter struct {
	client *http.Client
}

// New returns the webhook adapter. The constructor is the registration
// contract: internal/modules/push/adapters.go calls it once, so implementing the
// real sender in this package never has to touch the shared registry file.
func New() channels.Adapter { return &adapter{client: &http.Client{}} }

// Type implements channels.Adapter.
func (adapter) Type() string { return channels.TypeWebhook }

// Send implements channels.Adapter. Order matches Node's send():
//
//	!cfg.url                  -> 缺少请求地址 (before withLatency: no latencyMs)
//	template fill             -> five replaceAll passes
//	POST with 10s timeout     -> 2xx success / other status failure / transport failure
func (a *adapter) Send(ctx context.Context, cfg map[string]string, msg channels.Message, sc channels.SendContext) channels.Result {
	target := cfg["url"]
	if target == "" {
		return channels.Result{Success: false, Message: "缺少请求地址"}
	}

	template := strings.TrimSpace(cfg["other"])
	if template == "" {
		template = defaultTemplate
	}
	// `ctx.overrideTo ?? ''`: no trimming — the value goes into the body as-is.
	to := ""
	if sc.OverrideTo != nil {
		to = *sc.OverrideTo
	}
	body := fill(template, msg, to)

	return channelutil.WithLatency(func() channels.Result {
		reply := a.post(ctx, target, body)
		if reply.err != nil {
			return channels.Result{Success: false, Message: "Webhook 通道发送失败：" + fetchErrorText(reply.err)}
		}
		// fetch's res.ok is 200-299.
		if reply.status >= 200 && reply.status <= 299 {
			raw := channelutil.JsSlice(reply.body, rawLimit)
			if raw == "" {
				// `text.slice(0, 500) || \`(${res.status})\``
				raw = "(" + strconv.Itoa(reply.status) + ")"
			}
			return channels.Result{Success: true, Raw: &raw}
		}
		raw := channelutil.JsSlice(reply.body, rawLimit)
		return channels.Result{
			Success: false,
			Message: "Webhook 通道返回 " + strconv.Itoa(reply.status),
			Raw:     &raw,
		}
	})
}

// fill mirrors WebhookAdapter.fill (webhook.adapter.ts:73-81): five sequential
// replaceAll passes over the same template, in Node's order.
func fill(template string, msg channels.Message, to string) string {
	body := template
	body = replaceAll(body, "$title", escape(msg.Title))
	body = replaceAll(body, "$description", escape(msg.Description))
	body = replaceAll(body, "$content", escape(msg.Content))
	body = replaceAll(body, "$url", escape(msg.URL))
	body = replaceAll(body, "$to", escapeText(to))
	return body
}

// escape is `esc(msg.field ?? ”)`: absent fields substitute as the empty
// string, present ones escape only `"` and newline.
func escape(value *string) string {
	if value == nil {
		return ""
	}
	return escapeText(*value)
}

// escapeText is the WebhookAdapter's esc helper verbatim:
// `s.replace(/"/g, '\\"').replace(/\n/g, '\\n')`. Note that a backslash is NOT
// escaped, and \r/\t are left alone — JSON parsers on the receiving end are the
// user's problem, exactly like Node.
func escapeText(value string) string {
	return replaceAll(replaceAll(value, `"`, `\"`), "\n", `\n`)
}

// replaceAll mirrors String.prototype.replaceAll with a string pattern:
// literal, non-overlapping, left-to-right matches, each replaced by the
// expansion of replacement (JS replacement patterns, see expand).
//
// The pattern is never empty in this adapter, so the JS "insert between every
// character" case is not reproduced.
func replaceAll(value, pattern, replacement string) string {
	if pattern == "" {
		return value
	}
	var builder strings.Builder
	// builder grows to at most the expanded size; pre-size for the common case.
	builder.Grow(len(value))
	remaining := value
	offset := 0
	for {
		index := strings.Index(remaining, pattern)
		if index < 0 {
			builder.WriteString(remaining)
			return builder.String()
		}
		start := offset + index
		builder.WriteString(remaining[:index])
		builder.WriteString(expand(replacement, value, start, start+len(pattern)))
		remaining = remaining[index+len(pattern):]
		offset = start + len(pattern)
	}
}

// expand mirrors GetSubstitution for a pattern with no capture groups:
//
//	$$   -> $
//	$&   -> the matched text
//	$`   -> everything before the match in the subject
//	$'   -> everything after the match in the subject
//	$n, $<name>, trailing $ -> literal (no capture groups to reference)
//
// start/end are byte offsets of the match inside subject.
func expand(replacement, subject string, start, end int) string {
	if !strings.Contains(replacement, "$") {
		return replacement
	}
	var builder strings.Builder
	builder.Grow(len(replacement))
	for index := 0; index < len(replacement); index++ {
		char := replacement[index]
		if char != '$' || index+1 == len(replacement) {
			builder.WriteByte(char)
			continue
		}
		switch replacement[index+1] {
		case '$':
			builder.WriteByte('$')
			index++
		case '&':
			builder.WriteString(subject[start:end])
			index++
		case '`':
			builder.WriteString(subject[:start])
			index++
		case '\'':
			builder.WriteString(subject[end:])
			index++
		default:
			builder.WriteByte('$')
		}
	}
	return builder.String()
}

// httpReply is the subset of a fetch Response this adapter reads.
type httpReply struct {
	status int
	body   string
	err    error
}

// post performs the POST with Node's request shape: method POST,
// content-type: application/json, the filled template as the raw body (no
// JSON.stringify wrapper), 10 second deadline, redirects followed.
func (a *adapter) post(ctx context.Context, target, body string) httpReply {
	// fetch() rejects a URL it cannot parse, before any socket is opened:
	// TypeError('Failed to parse URL from <input>'). Reproduce that message so
	// the adapter's failure text matches Node's.
	parsed, err := url.Parse(target)
	if err != nil || !parsed.IsAbs() {
		return httpReply{err: urlParseError{target: target}}
	}

	requestCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, target, strings.NewReader(body))
	if err != nil {
		return httpReply{err: urlParseError{target: target}}
	}
	request.Header.Set("content-type", "application/json")

	client := a.client
	if client == nil {
		client = &http.Client{}
	}
	response, err := client.Do(request)
	if err != nil {
		return httpReply{err: err}
	}
	defer func() { _ = response.Body.Close() }()

	payload, err := io.ReadAll(response.Body)
	if err != nil {
		return httpReply{err: err}
	}
	return httpReply{status: response.StatusCode, body: string(payload)}
}

// urlParseError is a URL that fetch() refuses before issuing a request.
type urlParseError struct{ target string }

// Error renders Node's TypeError text: "Failed to parse URL from <input>".
func (e urlParseError) Error() string { return "Failed to parse URL from " + e.target }

// fetchErrorText renders a transport error the way Node's fetch reports it,
// because the adapter embeds e.message in the user-facing failure text:
//
//	AbortSignal.timeout   -> DOMException "The operation was aborted due to timeout"
//	everything else        -> TypeError "fetch failed"
//
// The underlying Go detail (dial tcp: connection refused, …) is intentionally
// dropped: Node's message does not carry it either, and MessageDelivery.error is
// user-visible, so byte parity wins over local diagnostics.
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
