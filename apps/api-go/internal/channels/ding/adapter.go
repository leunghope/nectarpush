// Package ding is the 钉钉群机器人 (DingTalk group robot with HMAC-SHA256 signing) channel adapter.
//
// Node counterpart: apps/api/src/channels/ding/ding.adapter.ts (DingAdapter).
//
// The request is POSTed as JSON to the webhook; when a secret is configured the
// URL gains timestamp/sign query parameters (see sign.go). The payload has two
// shapes, and the choice is Node's, not the render mode's:
//
//	msg.content non-empty -> markdown
//	otherwise             -> text, with the title prepended on its own line
//
// Everything user-visible — the failure messages, the 200/500-character body
// excerpts, the @mention parsing — is copied verbatim from the Node original,
// because those strings reach MessageDelivery.error and the push response.
package ding

import (
	"context"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

// Configuration keys and messages, from the adapter's configSchema and send()
// (ding.adapter.ts:13-23).
const (
	configKeyURL    = "url"
	configKeySecret = "secret"

	missingURLMessage = "缺少 Webhook 地址"
	emptyTextMessage  = "消息内容为空"
	// returnedErrorPrefix and failedPrefix mirror the two template literals in
	// ding.adapter.ts:46-48.
	returnedErrorPrefix = "钉钉返回错误："
	failedPrefix        = "钉钉发送失败："

	// rawLimit mirrors `r.body.slice(0, 500)`.
	rawLimit = 500
	// messageLimit mirrors `r.body.slice(0, 200)` in the error branch.
	messageLimit = 200
)

// adapter is the stateless sender. The clock is a field only so tests can pin
// the signed timestamp; production goes through New, which installs time.Now.
type adapter struct {
	now func() time.Time
}

// New returns the ding adapter. The constructor is the registration contract:
// internal/modules/push/adapters.go calls it once, so implementing the real
// sender in this package never has to touch the shared registry file.
func New() channels.Adapter { return adapter{now: time.Now} }

// Type implements channels.Adapter.
func (adapter) Type() string { return channels.TypeDing }

// nowTime returns the adapter clock, defaulting to the wall clock so a
// zero-value adapter works too.
func (a adapter) nowTime() time.Time {
	if a.now == nil {
		return time.Now()
	}
	return a.now()
}

// Send implements channels.Adapter with Node's exact order of checks:
// webhook, non-empty text, mention parsing, body, signing, then the request.
func (a adapter) Send(ctx context.Context, cfg map[string]string, msg channels.Message, sc channels.SendContext) channels.Result {
	webhook := cfg[configKeyURL]
	if webhook == "" {
		return channels.Result{Success: false, Message: missingURLMessage}
	}

	text := messageText(msg)
	if text == "" {
		return channels.Result{Success: false, Message: emptyTextMessage}
	}

	payload := buildBody(msg, text, mentionTarget(sc.OverrideTo))
	encoded, err := marshalJSON(payload)
	if err != nil {
		// Unreachable for this struct (only strings and a bool), kept so a
		// future field cannot panic the delivery core.
		return channels.Result{Success: false, Message: failedPrefix + err.Error()}
	}

	target := webhook
	if secret := cfg[configKeySecret]; secret != "" {
		// Date.now() is milliseconds in JavaScript; Node signs that integer.
		target = signedURL(webhook, secret, a.nowTime().UnixMilli())
	}

	// withLatency starts its stopwatch when the send begins, after the message
	// checks and signing, and reports it on both success and failure.
	started := time.Now()
	_, responseBody, failure := postJSON(ctx, target, encoded)
	latency := elapsedMS(started)
	if failure != "" {
		return channels.Result{Success: false, Message: failedPrefix + failure, LatencyMS: latency}
	}

	raw := truncateUTF16(responseBody, rawLimit)
	if errcodeIsZero(responseBody) {
		return channels.Result{Success: true, LatencyMS: latency, Raw: &raw}
	}
	return channels.Result{
		Success:   false,
		Message:   returnedErrorPrefix + truncateUTF16(responseBody, messageLimit),
		LatencyMS: latency,
		Raw:       &raw,
	}
}

// messageText mirrors Node's nullish chain at ding.adapter.ts:22 (content,
// then description, then title). Note the extra title step compared with
// channels.Message.Body; the chain stops at the first non-nil value, so an
// empty content string wins over a non-empty title.
func messageText(msg channels.Message) string {
	if msg.Content != nil {
		return *msg.Content
	}
	if msg.Description != nil {
		return *msg.Description
	}
	if msg.Title != nil {
		return *msg.Title
	}
	return ""
}

// atPayload is the `at` member of both body shapes.
type atPayload struct {
	IsAtAll   bool     `json:"isAtAll"`
	AtMobiles []string `json:"atMobiles"`
}

type markdownPayload struct {
	Title string `json:"title"`
	Text  string `json:"text"`
}

type textPayload struct {
	Content string `json:"content"`
}

// body keeps Node's key order (msgtype, markdown/text, at) so the encoded JSON
// is byte-identical to JSON.stringify for the same input.
type body struct {
	MsgType  string           `json:"msgtype"`
	Markdown *markdownPayload `json:"markdown,omitempty"`
	Text     *textPayload     `json:"text,omitempty"`
	At       atPayload        `json:"at"`
}

// mentionTarget mirrors ding.adapter.ts:24-26:
//
//	at = ctx.overrideTo?.trim() || ''
//	mentionAll = at === '@all'
//	mentionPhones = at && !mentionAll ? at.split(/[|,，]/).filter(Boolean) : []
//
// The separator set is ASCII "|", ASCII "," and the full-width comma "，"; a
// full-width bar is NOT a separator.
func mentionTarget(overrideTo *string) atPayload {
	target := ""
	if overrideTo != nil {
		target = strings.TrimSpace(*overrideTo)
	}
	if target == "@all" {
		return atPayload{IsAtAll: true, AtMobiles: []string{}}
	}
	if target == "" {
		return atPayload{AtMobiles: []string{}}
	}
	phones := strings.FieldsFunc(target, func(r rune) bool {
		return r == '|' || r == ',' || r == '，'
	})
	if phones == nil {
		phones = []string{}
	}
	return atPayload{AtMobiles: phones}
}

// buildBody chooses Node's two payload shapes. `isMarkdown` is
// `Boolean(msg.content)` — the render mode plays no part.
func buildBody(msg channels.Message, text string, at atPayload) body {
	if msg.Content != nil && *msg.Content != "" {
		markdown := &markdownPayload{Title: markdownTitle(msg, text), Text: text}
		if msg.URL != nil && *msg.URL != "" {
			markdown.Text += "\n\n[查看详情](" + *msg.URL + ")"
		}
		return body{MsgType: "markdown", Markdown: markdown, At: at}
	}

	content := text
	if msg.Title != nil && *msg.Title != "" {
		content = *msg.Title + "\n" + text
	}
	return body{MsgType: "text", Text: &textPayload{Content: content}, At: at}
}

// markdownTitle mirrors `msg.title || text.slice(0, 20)`.
func markdownTitle(msg channels.Message, text string) string {
	if msg.Title != nil && *msg.Title != "" {
		return *msg.Title
	}
	return truncateUTF16(text, 20)
}
