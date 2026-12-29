package channels

// Outbound adapter contract (stage 3).
//
// This file is the Go counterpart of apps/api/src/channels/adapter.interface.ts:
// it defines what a channel adapter must be able to do, never *which* adapters
// exist. Metadata (display name, capabilities, config schema, guides) lives in
// registry.go and is intentionally not part of this contract — the delivery
// core only needs a type string and a send call, so the two halves stay
// decoupled and neither file has to know the other's shape.
//
// Stage 4 attaches the remaining 14 senders (Telegram, Discord, DingTalk,
// Feishu, Bark, webhook, WebSocket, …) by filling a Registry; the delivery core
// (internal/modules/push/delivery.go) resolves them through this interface only.
// A type with no registered adapter is not an error condition at the registry
// level: the delivery core turns the miss into a failed delivery with the same
// text Node's `不支持的通道类型：<type>` produces.

import "context"

// Message is the normalized payload handed to an adapter, mirroring PushMessage
// in apps/api/src/channels/adapter.interface.ts.
//
// The pointer fields are deliberate. Node builds the message with
//
//	title: input.title ? input.title : undefined,
//	description: input.description !== undefined ? input.description : ...,
//
// so "absent" and "empty string" are different states, and the difference is
// observable: apps/api/src/channels/email/email.adapter.ts picks the body with
// `msg.content ?? msg.description ?? ”` (nullish, not falsy), and the Message
// row stores NULL for absent values. Flattening those to "" would silently send
// an empty body where Node falls back to the description, and would store ”
// where Node stores NULL.
type Message struct {
	// Title is nil when Node's truthiness check dropped it.
	Title *string
	// Description is nil when neither `description` nor `short` was supplied.
	Description *string
	// Content is nil when neither `content` nor `desp` was supplied.
	Content *string
	// URL is nil when Node's truthiness check dropped it.
	URL *string
	// RenderMode is always set: markdown (default), code or raw.
	RenderMode string
}

// Render mode values, mirroring normalizeRenderMode in
// apps/api/src/common/render.ts. Any other input becomes RenderMarkdown.
const (
	RenderMarkdown = "markdown"
	RenderCode     = "code"
	RenderRaw      = "raw"
)

// Body returns the text an adapter should send, using Node's `??` chain
// (`content ?? description ?? ”`). Use this instead of reading Content
// directly so every adapter agrees on the fallback order.
func (m Message) Body() string {
	if m.Content != nil {
		return *m.Content
	}
	if m.Description != nil {
		return *m.Description
	}
	return ""
}

// SendContext carries the per-send facts an adapter may need, mirroring
// AdapterCtx in apps/api/src/channels/adapter.interface.ts.
type SendContext struct {
	// UserID is the sending user (email permission checks key off it).
	UserID int64
	// Username is the sending user's username (WebSocket channel addressing).
	Username string
	// AllowSendEmailToOthers is the sender's cross-user email permission.
	AllowSendEmailToOthers bool
	// ChannelName addresses per-channel sockets.
	ChannelName string
	// OverrideTo is the D-08 recipient override: when set, adapters that support
	// a recipient (email) deliver there instead of their configured target.
	OverrideTo *string
}

// Result mirrors SendResult in apps/api/src/channels/adapter.interface.ts.
// Message is the user-facing error text on failure and an optional note on
// success; the delivery core writes it verbatim into MessageDelivery.error.
type Result struct {
	Success bool
	Message string
	// LatencyMS is set only by adapters that measure their own upstream round
	// trip. The delivery core times the call itself for MessageDelivery rows
	// (as Node's deliverChannel does); the channel-test endpoint surfaces this
	// field, matching `result.latencyMs ?? null`.
	LatencyMS *int64
	// Raw is an optional upstream response excerpt, surfaced by the channel-test
	// endpoint only (`result.raw ?? null`).
	Raw *string
}

// Adapter is what a registered channel type must implement: Node's
// ChannelAdapter.send, nothing else. Configuration arrives already decrypted
// (secrets have had their `enc:` prefix stripped by the delivery core), which
// is what ChannelsService.decryptConfig does before every send().
type Adapter interface {
	// Type returns the channel type slug this adapter serves ("email", "none",
	// …) — the same key the registry is indexed by.
	Type() string
	// Send performs one delivery attempt. Implementations must not panic:
	// the delivery core treats a panic as a failed delivery, but returning a
	// failed Result gives the caller the real error text.
	Send(ctx context.Context, cfg map[string]string, msg Message, sc SendContext) Result
}

// Registry resolves a channel type to its adapter, mirroring getAdapter() in
// apps/api/src/channels/registry.ts. A missing type yields ok=false; the
// delivery core converts that into a failed delivery rather than an error.
type Registry interface {
	Get(channelType string) (Adapter, bool)
}

// MapRegistry is the Registry stage 3 uses and stage 4 fills in.
type MapRegistry map[string]Adapter

// Get implements Registry.
func (m MapRegistry) Get(channelType string) (Adapter, bool) {
	adapter, ok := m[channelType]
	if !ok || adapter == nil {
		return nil, false
	}
	return adapter, true
}

// GetFrom resolves a type against an arbitrary registry, tolerating a nil
// registry (which happens when a caller wires the delivery core before stage 4
// has registered anything). Every lookup funnels through here so the nil case
// is handled in exactly one place.
func GetFrom(registry Registry, channelType string) (Adapter, bool) {
	if registry == nil {
		return nil, false
	}
	return registry.Get(channelType)
}
