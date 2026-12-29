// Package channelutil holds the helpers that several channel adapters need in
// order to reproduce Node/JavaScript behaviour byte for byte.
//
// These helpers used to be copied into each adapter package (renderText x5,
// jsSlice x4, withLatency x4, jsQuote x3, tokenCache x2 — TD-04 in
// docs/go-migration-exec/TECH-DEBT.md). The copies were byte-identical, so the
// only thing that changed is their address: the semantics below are deliberately
// JavaScript's, not Go's, and must stay that way. In particular:
//
//   - JsSlice counts UTF-16 code units and therefore can cut an emoji in half
//     (the half surrogate pair is then shipped as-is), exactly like
//     String.prototype.slice;
//   - JsQuote escapes the way JSON.stringify does (compact `\u00xx` for other
//     control characters, no HTML escaping);
//   - WithLatency stamps latencyMs for the same code paths Node wraps, which is
//     why callers must decide where to enter it (failures before the wrapper
//     keep latencyMs undefined);
//   - TokenCache keeps Node's NaN expiry quirk: an entry whose ttl is NaN never
//     expires because `Date.now() >= NaN` is false.
//
// "Fixing" any of these would make Go output differ from Node, which the parity
// suite and the node_requests.json fixtures would catch immediately.
package channelutil

import (
	"strings"
	"time"
	"unicode/utf16"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

// RenderText mirrors renderText() in apps/api/src/channels/adapter.base.ts: the
// message collapsed to title, body and url joined by newlines, with a code
// render mode wrapped in a fenced block.
func RenderText(msg channels.Message) string {
	body := msg.Body()
	if msg.RenderMode == channels.RenderCode && body != "" {
		body = "```\n" + body + "\n```"
	}
	parts := make([]string, 0, 3)
	if msg.Title != nil && *msg.Title != "" {
		parts = append(parts, *msg.Title)
	}
	if body != "" {
		parts = append(parts, body)
	}
	if msg.URL != nil && *msg.URL != "" {
		parts = append(parts, *msg.URL)
	}
	return strings.Join(parts, "\n")
}

// WithLatency mirrors withLatency() in adapter.base.ts:143-147 (and :84-88 for
// the app channels). The millisecond granularity matches Date.now() differences.
func WithLatency(fn func() channels.Result) channels.Result {
	started := time.Now()
	result := fn()
	millis := time.Since(started).Milliseconds()
	result.LatencyMS = &millis
	return result
}

// JsSlice mirrors String.prototype.slice(0, limit) over UTF-16 code units. An
// emoji occupies two units, so a limit landing between them returns the string
// cut to the half surrogate pair — that is what Node sends.
func JsSlice(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	units := 0
	for index, char := range value {
		size := utf16.RuneLen(char)
		if units+size > limit {
			return value[:index]
		}
		units += size
	}
	return value
}

// lowerHex matches V8's lowercase \u00xx output.
const lowerHex = "0123456789abcdef"

// JsQuote renders value the way JSON.stringify escapes a JS string: compact,
// with \u00xx for control characters below 0x20 and no HTML escaping.
func JsQuote(value string) string {
	var builder strings.Builder
	builder.Grow(len(value) + 2)
	builder.WriteByte('"')
	for _, char := range value {
		switch char {
		case '"':
			builder.WriteString(`\"`)
		case '\\':
			builder.WriteString(`\\`)
		case '\b':
			builder.WriteString(`\b`)
		case '\t':
			builder.WriteString(`\t`)
		case '\n':
			builder.WriteString(`\n`)
		case '\f':
			builder.WriteString(`\f`)
		case '\r':
			builder.WriteString(`\r`)
		default:
			if char < 0x20 {
				builder.WriteString(`\u00`)
				builder.WriteByte(lowerHex[char>>4])
				builder.WriteByte(lowerHex[char&0xf])
				continue
			}
			builder.WriteRune(char)
		}
	}
	builder.WriteByte('"')
	return builder.String()
}
