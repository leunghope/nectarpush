package realtime

import (
	"bytes"
	"encoding/json"
	"strconv"
)

// Wire-level constants transcribed from the Node realtime modules. Every string
// below is user-visible (SSE event names, WebSocket frame types, Chinese copy)
// or process-visible (client key format), so it must not be reworded.
//
// Sources:
//   - SSE event names:          apps/api/src/modules/push/delivery.service.ts:88,305,405,426
//   - SSE initial events:       apps/api/src/realtime/sse-hub.ts:25-26
//   - SSE heartbeat comment:    apps/api/src/realtime/sse-hub.ts:49
//   - WebSocket frame types:    apps/api/src/realtime/client-hub.ts:27,57; ws-server.ts:91
//   - WebSocket copy:           apps/api/src/realtime/client-hub.ts:27; ws-server.ts:92
const (
	// EventConnected is written once per SSE subscription (sse-hub.ts:26).
	// The web console does not listen for it (apps/web/src/hooks/useSse.ts:18-63
	// listens to the two names below), but the Node service emits it.
	EventConnected = "connected"
	// EventMessageCreated is broadcast by delivery.service.ts:88 and consumed by
	// apps/web/src/hooks/useSse.ts.
	EventMessageCreated = "message.created"
	// EventDeliveryUpdated is broadcast by delivery.service.ts:305,405,426.
	EventDeliveryUpdated = "delivery.updated"

	// FrameTypeWelcome is the first frame of a fresh /ws/client connection
	// (ws-server.ts:91).
	FrameTypeWelcome = "welcome"
	// FrameTypeOffline is sent to the connection evicted by a newer one
	// (client-hub.ts:27).
	FrameTypeOffline = "offline"
	// FrameTypeMessage carries a pushed message (client-hub.ts:57).
	FrameTypeMessage = "message"

	// WelcomeMessage is the exact Chinese copy sent after a successful
	// /ws/client handshake (ws-server.ts:92).
	WelcomeMessage = "已连接，等待推送"
	// OfflineMessage is the exact Chinese copy sent to the evicted connection
	// (client-hub.ts:27).
	OfflineMessage = "已有新客户端连接，本连接将被断开"

	// Handshake rejections. The messages are the Node originals
	// (ws-server.ts:58,64,70,83) and reach the client as WebSocket close
	// reasons, so they are part of the observable contract.
	MsgMissingParams   = "缺少 username 或 channel 参数"
	MsgUserNotFound    = "用户不存在或被禁用"
	MsgChannelNotFound = "通道不存在或不是 client 类型"
	MsgBadSecret       = "连接密钥错误"
)

// SSE frame literals. Exact bytes matter: the browser EventSource parser and
// the Node implementation written in sse-hub.ts both depend on the blank line
// terminator, and on the ": " comment prefix for heartbeats.
var (
	// sseRetryFrame tells EventSource to reconnect after 5s (sse-hub.ts:25).
	// apps/web/src/hooks/useSse.ts relies on the browser's automatic reconnect
	// after an error, so this retry hint is behaviourally relevant.
	sseRetryFrame = []byte("retry: 5000\n\n")
	// sseConnectedFrame is the first event of every subscription (sse-hub.ts:26).
	sseConnectedFrame = []byte("event: connected\ndata: {}\n\n")
	// sseHeartbeatFrame is the keepalive comment written every 25s
	// (sse-hub.ts:49, main.ts:131-134).
	sseHeartbeatFrame = []byte(": heartbeat\n\n")
)

// MessageSummary is the payload of the "message.created" SSE event. Field names
// and nullability mirror summaryOf() (delivery.service.ts:467-478) and the
// shared contract type MessageSummary (packages/shared/src/schema.d.ts:1319-1330):
// id, uuid, title, channel_name, channel_type, to, status and created_at. All
// keys are always present; title/to are JSON null when unset (Node emits
// `title: row.title` even when null, it never omits the key).
type MessageSummary struct {
	ID          int64   `json:"id"`
	UUID        string  `json:"uuid"`
	Title       *string `json:"title"`
	ChannelName string  `json:"channel_name"`
	ChannelType string  `json:"channel_type"`
	To          *string `json:"to"`
	Status      string  `json:"status"`
	CreatedAt   string  `json:"created_at"`
}

// DeliveryView is the payload of the "delivery.updated" SSE event, mirroring
// deliveryView() (delivery.service.ts:480-491). message_id is passed in
// separately because the delivery row does not own it (Node signature takes
// messageId as a second argument). channel_id, latency_ms and error are
// nullable and stay present as JSON null, exactly like the Node object.
type DeliveryView struct {
	ID          int64   `json:"id"`
	MessageID   *int64  `json:"message_id"`
	ChannelID   *int64  `json:"channel_id"`
	ChannelName string  `json:"channel_name"`
	Status      string  `json:"status"`
	LatencyMS   *int64  `json:"latency_ms"`
	Error       *string `json:"error"`
	CreatedAt   string  `json:"created_at"`
}

// PushMessage is the subset of a push payload delivered over /ws/client
// (apps/api/src/channels/adapter.interface.ts:3-9). Empty values are rendered
// as "" and an empty RenderMode falls back to "markdown"
// (client-hub.ts:58-63), so the zero value is a valid markdown message.
type PushMessage struct {
	Title       string
	Description string
	Content     string
	URL         string
	RenderMode  string // "markdown" (default), "code" or "raw"
}

// welcomeFrame mirrors ws-server.ts:89-95. Field order matches the Node object
// literal so a byte comparison of the frames holds.
type welcomeFrame struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Channel string `json:"channel"`
}

// offlineFrame mirrors client-hub.ts:26-28.
type offlineFrame struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// messageFrame mirrors client-hub.ts:55-65.
type messageFrame struct {
	Type        string `json:"type"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Content     string `json:"content"`
	HTMLContent string `json:"html_content"`
	URL         string `json:"url"`
	RenderMode  string `json:"render_mode"`
}

// newMessageFrame applies the Node defaults (client-hub.ts:58-63): every
// optional string becomes "", renderMode defaults to markdown.
func newMessageFrame(msg PushMessage, htmlContent string) messageFrame {
	renderMode := msg.RenderMode
	if renderMode == "" {
		renderMode = "markdown"
	}
	return messageFrame{
		Type:        FrameTypeMessage,
		Title:       msg.Title,
		Description: msg.Description,
		Content:     msg.Content,
		HTMLContent: htmlContent,
		URL:         msg.URL,
		RenderMode:  renderMode,
	}
}

// ClientKey builds the connection key used by the client hub. The format
// "userId:channelName" is the Node clientKey() output (client-hub.ts:14-16)
// and is used by stage 3's client channel adapter through the same helper.
func ClientKey(userID int64, channelName string) string {
	return strconv.FormatInt(userID, 10) + ":" + channelName
}

// marshalJSON renders v the way JSON.stringify does for these payloads:
// no HTML escaping of <, > and &, no trailing newline. encoding/json escapes
// those characters by default, which would corrupt message titles/HTML content
// containing markup; Node does not.
func marshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// sseFrame renders one server-sent event exactly like sse-hub.ts:35:
//
//	event: <name>\ndata: <json>\n\n
func sseFrame(event string, data any) ([]byte, error) {
	payload, err := marshalJSON(data)
	if err != nil {
		return nil, err
	}
	frame := make([]byte, 0, len(event)+len(payload)+16)
	frame = append(frame, "event: "...)
	frame = append(frame, event...)
	frame = append(frame, "\ndata: "...)
	frame = append(frame, payload...)
	frame = append(frame, "\n\n"...)
	return frame, nil
}
