// Package lark is the 飞书 (Lark / Feishu custom bot) channel adapter.
//
// Node counterpart: apps/api/src/channels/lark/lark.adapter.ts (LarkAdapter).
//
// The request is a plain JSON POST to the webhook. Two payload shapes, selected
// by `Boolean(msg.content)` rather than by render mode:
//
//	msg.content non-empty -> interactive card holding one lark_md div
//	otherwise             -> text, with the title joined on its own line
//
// When a secret is configured a timestamp and an HMAC signature are added to
// the JSON body (see sign.go); they are not query parameters. The signing rule
// is the mirror image of DingTalk's and the timestamp is in seconds, which is
// exactly where a copy-paste port goes wrong.
package lark

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

const (
	configKeyURL    = "url"
	configKeySecret = "secret"

	missingURLMessage = "缺少 Webhook 地址"
	emptyTextMessage  = "消息内容为空"
	// returnedErrorPrefix and failedPrefix mirror lark.adapter.ts:48-51.
	returnedErrorPrefix = "飞书返回错误："
	failedPrefix        = "飞书发送失败："

	rawLimit     = 500
	messageLimit = 200
)

// adapter is the stateless sender; the clock is injectable so tests can pin the
// signed timestamp.
type adapter struct {
	now func() time.Time
}

// New returns the lark adapter; internal/modules/push/adapters.go registers it.
func New() channels.Adapter { return adapter{now: time.Now} }

// Type implements channels.Adapter.
func (adapter) Type() string { return channels.TypeLark }

// nowTime returns the adapter clock, defaulting to the wall clock.
func (a adapter) nowTime() time.Time {
	if a.now == nil {
		return time.Now()
	}
	return a.now()
}

// Send implements channels.Adapter. Order matches the Node original: webhook,
// text, body, signing, request.
func (a adapter) Send(ctx context.Context, cfg map[string]string, msg channels.Message, sc channels.SendContext) channels.Result {
	webhook := cfg[configKeyURL]
	if webhook == "" {
		return channels.Result{Success: false, Message: missingURLMessage}
	}

	text := messageText(msg)
	if text == "" {
		return channels.Result{Success: false, Message: emptyTextMessage}
	}

	payload := buildBody(msg, text)
	if secret := cfg[configKeySecret]; secret != "" {
		// Math.floor(Date.now() / 1000): whole seconds, as a decimal string.
		timestamp := a.nowTime().Unix()
		payload.Timestamp = strconv.FormatInt(timestamp, 10)
		payload.Sign = signature(secret, timestamp)
	}

	encoded, err := marshalJSON(payload)
	if err != nil {
		// Unreachable for this struct; keeps a future field from panicking delivery.
		return channels.Result{Success: false, Message: failedPrefix + err.Error()}
	}

	started := time.Now()
	status, responseBody, failure := postJSON(ctx, webhook, encoded)
	latency := elapsedMS(started)
	if failure != "" {
		return channels.Result{Success: false, Message: failedPrefix + failure, LatencyMS: latency}
	}

	raw := truncateUTF16(responseBody, rawLimit)
	if larkSucceeded(status, responseBody) {
		return channels.Result{Success: true, LatencyMS: latency, Raw: &raw}
	}
	return channels.Result{
		Success:   false,
		Message:   returnedErrorPrefix + truncateUTF16(responseBody, messageLimit),
		LatencyMS: latency,
		Raw:       &raw,
	}
}

// messageText mirrors
//
//	const text = [msg.title, msg.content ?? msg.description].filter(Boolean).join('\n');
//
// The nullish chain resolves content first, so an empty-but-present content
// string masks a non-empty description; filter(Boolean) then drops the empty
// segment before the join, which is why an empty content cannot leave a stray
// newline behind.
func messageText(msg channels.Message) string {
	body := ""
	if msg.Content != nil {
		body = *msg.Content
	} else if msg.Description != nil {
		body = *msg.Description
	}

	segments := make([]string, 0, 2)
	if msg.Title != nil && *msg.Title != "" {
		segments = append(segments, *msg.Title)
	}
	if body != "" {
		segments = append(segments, body)
	}
	return strings.Join(segments, "\n")
}

type cardConfig struct {
	WideScreenMode bool `json:"wide_screen_mode"`
}

type cardElementText struct {
	Tag     string `json:"tag"`
	Content string `json:"content"`
}

type cardElement struct {
	Tag  string          `json:"tag"`
	Text cardElementText `json:"text"`
}

type card struct {
	Config   cardConfig    `json:"config"`
	Elements []cardElement `json:"elements"`
}

type textContent struct {
	Text string `json:"text"`
}

// body preserves Node's key order: msg_type, card/content, then the signing
// members the adapter appends afterwards.
type body struct {
	MsgType   string       `json:"msg_type"`
	Card      *card        `json:"card,omitempty"`
	Content   *textContent `json:"content,omitempty"`
	Timestamp string       `json:"timestamp,omitempty"`
	Sign      string       `json:"sign,omitempty"`
}

// buildBody picks Node's payload shape on `Boolean(msg.content)`.
func buildBody(msg channels.Message, text string) body {
	if msg.Content != nil && *msg.Content != "" {
		content := text
		if msg.URL != nil && *msg.URL != "" {
			// Single newline here, unlike DingTalk's blank line.
			content += "\n[查看详情](" + *msg.URL + ")"
		}
		return body{
			MsgType: "interactive",
			Card: &card{
				Config: cardConfig{WideScreenMode: true},
				Elements: []cardElement{{
					Tag:  "div",
					Text: cardElementText{Tag: "lark_md", Content: content},
				}},
			},
		}
	}
	// The text shape drops the url entirely, matching Node.
	return body{MsgType: "text", Content: &textContent{Text: text}}
}
