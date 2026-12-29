// Package client is the WebSocket 客户端 channel adapter: it delivers a
// message to the browser/app connection that registered for the same
// (user, channel) pair.
//
// Node counterpart: apps/api/src/channels/client/client.adapter.ts
// (ClientAdapter) together with the hub primitives in
// apps/api/src/realtime/client-hub.ts (clientKey / isClientConnected /
// pushToClient).
//
// The whole Node sender is three statements (client.adapter.ts:19-26):
//
//	const key = clientKey(ctx.userId, ctx.channelName ?? '');
//	if (!isClientConnected(key)) return { success: false, message: '客户端未连接' };
//	const ok = pushToClient(key, msg, '');
//	return ok ? { success: true } : { success: false, message: '客户端未连接' };
//
// so the Go side keeps the same shape and delegates every hub interaction to
// internal/realtime, which already owns the connection registry and the frame
// layout (payload.go:107-155). There is deliberately no second frame builder
// here: a duplicate would drift from the one used by the delivery core and by
// the /ws/client handshake.
//
// Config is irrelevant to sending (the connection is addressed by the sender's
// user id and channel name, and the channel's `secret` is only checked during
// the WebSocket handshake by the authenticator), so cfg is ignored, exactly
// like Node's send() which never reads it.
package client

import (
	"context"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/realtime"
)

// clientNotConnected is the verbatim Node copy for both failure branches
// (client.adapter.ts:22 and :25). There is only one string because Node uses
// the same text when the hub lookup misses and when the push itself fails.
const clientNotConnected = "客户端未连接"

// clientHub is the slice of *realtime.Hub this adapter needs, kept as an
// interface so the unit tests can drive the three branches without a real
// socket. *realtime.Hub satisfies it (hub.go:252, hub.go:280).
type clientHub interface {
	// IsClientConnected reports whether a live /ws/client connection is
	// registered under the key (client-hub.ts:47-50).
	IsClientConnected(key string) bool
	// PushToClient enqueues one message frame, reporting whether the frame
	// reached a live connection (client-hub.ts:55-65).
	PushToClient(key string, msg realtime.PushMessage, htmlContent string) bool
}

// adapter implements channels.Adapter for the `client` channel type.
type adapter struct {
	hub clientHub
}

// New returns the client adapter. The constructor is the registration
// contract: internal/modules/push/adapters.go calls it once (line 68), so the
// sender's body can change without touching the shared registry file.
func New() channels.Adapter { return adapter{hub: realtime.Default()} }

// Type implements channels.Adapter.
func (adapter) Type() string { return channels.TypeClient }

// Send implements channels.Adapter. It mirrors client.adapter.ts:19-26:
// resolve the connection key from the sending user and the channel row name,
// fail with 客户端未连接 when nothing is connected, otherwise hand the message
// to the hub and turn its bool into the same text again.
//
// The message carries no html_content: Node passes ” as the third argument
// (client.adapter.ts:24), so the wire frame always has "html_content":"".
func (a adapter) Send(_ context.Context, _ map[string]string, msg channels.Message, sc channels.SendContext) channels.Result {
	if a.hub == nil {
		// Unreachable through New(); mirrors the "not connected" answer rather
		// than panicking, because the adapter contract forbids panics.
		return channels.Result{Success: false, Message: clientNotConnected}
	}
	key := realtime.ClientKey(sc.UserID, sc.ChannelName)
	if !a.hub.IsClientConnected(key) {
		return channels.Result{Success: false, Message: clientNotConnected}
	}
	if !a.hub.PushToClient(key, pushMessage(msg), "") {
		return channels.Result{Success: false, Message: clientNotConnected}
	}
	// client.adapter.ts:25 returns { success: true } with no message, so the
	// success Result intentionally leaves Message empty.
	return channels.Result{Success: true}
}

// pushMessage converts the adapter message to the hub payload. Node's
// client-hub.ts:58-63 collapses every absent field with `?? ”`, which is what
// deref does; RenderMode is passed through untouched because the frame builder
// already defaults an empty value to "markdown" (payload.go:141-147).
func pushMessage(msg channels.Message) realtime.PushMessage {
	return realtime.PushMessage{
		Title:       deref(msg.Title),
		Description: deref(msg.Description),
		Content:     deref(msg.Content),
		URL:         deref(msg.URL),
		RenderMode:  msg.RenderMode,
	}
}

// deref maps a nil pointer to "", matching Node's `?? ”` (not `|| ”`: an
// explicitly empty string stays empty, which is the same value anyway).
func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
