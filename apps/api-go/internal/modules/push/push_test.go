package push

// Translations of the Node push suites, with the `[go]` suffix on every case:
//
//	apps/api/test/contract.e2e.spec.ts  -> "GET /push/{username} honors the
//	    two-level token scheme", "Q-02 (FR-042)", "Q-03", and the
//	    ASYNC_NOT_ALLOWED case at the end of the push group
//	apps/api/test/push-email.e2e.spec.ts -> the D-08 recipient-mode cases
//
// The Node originals are HTTP-level (supertest); these are module-level, so the
// status code is asserted from Error.Status and the envelope shape stays with
// internal/http/handlers_push.go. Every message string is copied verbatim
// from the Node assertions — the texts are part of the contract.

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/realtime"
)

// uuidPattern is the shape contract.e2e.spec.ts asserts: 32 lowercase hex chars.
var uuidPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// TestPushAuthMatrix covers the three-level scheme end to end:
// no token / wrong token / query token / channel-dimension token / body token /
// Authorization Bearer (including the case-insensitive scheme).
//
// Node originals: contract.e2e.spec.ts "GET /push/{username} honors the
// two-level token scheme" and "Q-02 (FR-042) Authorization Bearer".
func TestPushAuthMatrix(t *testing.T) {
	const userToken = "tok-user-123456"
	const channelToken = "tok-channel-123456"

	// setup builds a fixture where the user owns one pushable channel.
	setup := func(t *testing.T, spec func(*fixture) int64) (*fixture, int64) {
		fix := newFixture(t)
		owner := insertUserNamed(t, fix.handle, "push", userSpec{
			username: "root", accessToken: strPtr(userToken), allowSaveMessage: true,
		})
		channelID := insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "push", channelType: channels.TypeNone, enabled: true,
		})
		return fix, channelID
	}

	t.Run("missing token returns TOKEN_REQUIRED [go]", func(t *testing.T) {
		fix, _ := setup(t, nil)
		_, err := fix.service.Push(context.Background(), "root", Params{Title: strPtr("x")})
		mustError(t, err, CodeTokenRequired,
			"通道维度或用户维度设置了鉴权令牌，需要提供鉴权令牌", 401)
	})

	t.Run("wrong token returns INVALID_TOKEN [go]", func(t *testing.T) {
		fix, _ := setup(t, nil)
		_, err := fix.service.Push(context.Background(), "root", Params{Token: strPtr("wrong")})
		mustError(t, err, CodeInvalidToken, "无效的 token", 401)
	})

	t.Run("query token is accepted [go]", func(t *testing.T) {
		fix, _ := setup(t, nil)
		result, err := fix.service.Push(context.Background(), "root", Params{Token: strPtr(userToken)})
		if err != nil {
			t.Fatalf("Push: %v", err)
		}
		if !uuidPattern.MatchString(result.UUID) {
			t.Errorf("uuid = %q, want 32 hex chars", result.UUID)
		}
	})

	t.Run("channel dimension token is accepted [go]", func(t *testing.T) {
		// The user has no token; the channel does. Node ORs the two dimensions.
		fix := newFixture(t)
		owner := insertUserNamed(t, fix.handle, "push", userSpec{username: "root", allowSaveMessage: true})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "push", channelType: channels.TypeNone, enabled: true,
			accessToken: strPtr(channelToken),
		})
		if _, err := fix.service.Push(context.Background(), "root", Params{Token: strPtr(channelToken)}); err != nil {
			t.Fatalf("Push: %v", err)
		}
	})

	t.Run("bearer header is accepted [go]", func(t *testing.T) {
		fix, _ := setup(t, nil)
		if _, err := fix.service.Push(context.Background(), "root", Params{
			Bearer: "Bearer " + userToken,
		}); err != nil {
			t.Fatalf("Push: %v", err)
		}
	})

	t.Run("bearer scheme is case insensitive [go]", func(t *testing.T) {
		// RFC 7235: the scheme token is case-insensitive, and Node accepts
		// `bearer <token>` (Q-02 asserts it explicitly).
		fix, _ := setup(t, nil)
		if _, err := fix.service.Push(context.Background(), "root", Params{
			Bearer: "bearer " + userToken,
		}); err != nil {
			t.Fatalf("Push: %v", err)
		}
	})

	t.Run("body token wins over a stale authorization header [go]", func(t *testing.T) {
		// Node: `token: raw.token || bearer` -> an explicit body token replaces
		// the header even when the header is valid.
		fix, _ := setup(t, nil)
		_, err := fix.service.Push(context.Background(), "root", Params{
			Token:  strPtr("bad"),
			Bearer: "Bearer " + userToken,
		})
		mustError(t, err, CodeInvalidToken, "无效的 token", 401)
	})

	t.Run("empty body token falls back to the header [go]", func(t *testing.T) {
		fix, _ := setup(t, nil)
		if _, err := fix.service.Push(context.Background(), "root", Params{
			Token:  strPtr(""),
			Bearer: "Bearer " + userToken,
		}); err != nil {
			t.Fatalf("Push: %v", err)
		}
	})

	t.Run("no token configured needs no token [go]", func(t *testing.T) {
		// Anonymous push stays allowed while neither dimension has a token.
		fix := newFixture(t)
		owner := insertUserNamed(t, fix.handle, "push", userSpec{username: "open", allowSaveMessage: true})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "push", channelType: channels.TypeNone, enabled: true,
		})
		if _, err := fix.service.Push(context.Background(), "open", Params{}); err != nil {
			t.Fatalf("Push: %v", err)
		}
	})
}

// TestPushRejectsUnknownUser mirrors the first assertion of the Node token test.
func TestPushRejectsUnknownUser(t *testing.T) {
	t.Run("unknown username returns USER_NOT_FOUND [go]", func(t *testing.T) {
		fix := newFixture(t)
		_, err := fix.service.Push(context.Background(), "nosuchuser", Params{Title: strPtr("x")})
		mustError(t, err, CodeUserNotFound, "用户不存在", 404)
	})
}

// TestPushRejectsDisabledUser covers the banned-account branch.
func TestPushRejectsDisabledUser(t *testing.T) {
	t.Run("disabled user returns USER_DISABLED [go]", func(t *testing.T) {
		fix := newFixture(t)
		insertUser(t, fix.handle, userSpec{username: "banned", status: "disabled", allowSaveMessage: true})
		_, err := fix.service.Push(context.Background(), "banned", Params{})
		mustError(t, err, CodeUserDisabled, "用户已被封禁", 403)
	})
}

// TestPushRejectsUnknownChannel covers both selectors that can name a channel:
// the `channel` field and the `to` target list.
func TestPushRejectsUnknownChannel(t *testing.T) {
	t.Run("unknown channel name returns CHANNEL_NOT_FOUND [go]", func(t *testing.T) {
		fix := newFixture(t)
		insertUserNamed(t, fix.handle, "push", userSpec{username: "root"})
		_, err := fix.service.Push(context.Background(), "root", Params{Channel: strPtr("nope")})
		mustError(t, err, CodeChannelNotFound, "无效的渠道名称：nope", 404)
	})

	t.Run("unknown to selector returns CHANNEL_NOT_FOUND [go]", func(t *testing.T) {
		fix := newFixture(t)
		owner := insertUserNamed(t, fix.handle, "push", userSpec{username: "root"})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "push", channelType: channels.TypeNone, enabled: true,
		})
		_, err := fix.service.Push(context.Background(), "root", Params{
			Token: nil, To: strPtr("bogus"),
		})
		mustError(t, err, CodeChannelNotFound, "无效的渠道名称：bogus", 404)
	})
}

// TestPushRejectsDisabledChannelSelector covers the disabled target branch that
// only the `to` selector can reach (an unknown `channel` fails earlier).
func TestPushRejectsDisabledChannelSelector(t *testing.T) {
	t.Run("disabled to selector returns CHANNEL_DISABLED [go]", func(t *testing.T) {
		fix := newFixture(t)
		owner := insertUserNamed(t, fix.handle, "push", userSpec{username: "root"})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "push", channelType: channels.TypeNone, enabled: true,
		})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "off", channelType: channels.TypeNone, enabled: false,
		})
		_, err := fix.service.Push(context.Background(), "root", Params{To: strPtr("off")})
		mustError(t, err, CodeChannelDisabled, "渠道 off 已被禁用", 403)
	})
}

// TestPushAsyncWithoutPersistence covers the last case of the Node push group:
// a user without allowSaveMessage cannot request async=true.
func TestPushAsyncWithoutPersistence(t *testing.T) {
	t.Run("async without persistence returns ASYNC_NOT_ALLOWED [go]", func(t *testing.T) {
		fix := newFixture(t)
		owner := insertUserNamed(t, fix.handle, "push", userSpec{username: "root", allowSaveMessage: false})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "push", channelType: channels.TypeNone, enabled: true,
		})
		_, err := fix.service.Push(context.Background(), "root", Params{Async: strPtr("true")})
		mustError(t, err, CodeAsyncNotAllowed,
			"异步发送消息需要用户具备消息持久化的权限", 422)
	})

	t.Run("async without persistence is checked before the channel [go]", func(t *testing.T) {
		// Node validates async before resolving targets, so an unknown channel
		// must not win; the error is still ASYNC_NOT_ALLOWED.
		fix := newFixture(t)
		insertUserNamed(t, fix.handle, "push", userSpec{username: "root", allowSaveMessage: false})
		_, err := fix.service.Push(context.Background(), "root", Params{
			Async: strPtr("true"), Channel: strPtr("nope"),
		})
		mustError(t, err, CodeAsyncNotAllowed,
			"异步发送消息需要用户具备消息持久化的权限", 422)
	})
}

// TestPushPersistsMessageAndDeliveries is the normal-path assertion: one Message
// row plus one MessageDelivery row per target, with the exact column values Node
// writes (measured against the Node implementation on /tmp/np-baseline.db).
func TestPushPersistsMessageAndDeliveries(t *testing.T) {
	t.Run("successful push writes message and delivery [go]", func(t *testing.T) {
		adapter := &stubAdapter{channelType: "sms", result: successResult()}
		fix := newFixture(t, adapter)
		owner := insertUserNamed(t, fix.handle, "sms-one", userSpec{username: "root", allowSaveMessage: true})
		channelID := insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "sms-one", channelType: "sms", enabled: true,
			config: `{"api_key":"enc:cipher"}`,
		})

		result, err := fix.service.Push(context.Background(), "root", Params{
			Title:       strPtr("hello"),
			Description: strPtr("plain"),
			Content:     strPtr("long body"),
			URL:         strPtr("https://example.com/a"),
		})
		if err != nil {
			t.Fatalf("Push: %v", err)
		}
		if !result.Success {
			t.Errorf("Success = false, want true (message = %q)", result.Message)
		}
		if !uuidPattern.MatchString(result.UUID) {
			t.Errorf("uuid = %q, want 32 hex chars", result.UUID)
		}

		rows := fix.messages(t)
		if len(rows) != 1 {
			t.Fatalf("messages = %d, want 1", len(rows))
		}
		row := rows[0]
		if row.OwnerId != owner {
			t.Errorf("ownerId = %d, want %d", row.OwnerId, owner)
		}
		if row.Uuid != result.UUID {
			t.Errorf("uuid = %q, want %q (the UUID returned to the caller)", row.Uuid, result.UUID)
		}
		if row.ChannelName != "sms-one" {
			t.Errorf("channelName = %q, want sms-one", row.ChannelName)
		}
		if row.ChannelType != "sms" {
			t.Errorf("channelType = %q, want sms", row.ChannelType)
		}
		if !row.ChannelId.Valid || row.ChannelId.Int64 != channelID {
			t.Errorf("channelId = %v, want %d", row.ChannelId, channelID)
		}
		if !row.To.Valid || row.To.String != "sms-one" {
			t.Errorf("to = %v, want sms-one (the resolved target)", row.To)
		}
		if row.RenderMode != channels.RenderMarkdown {
			t.Errorf("renderMode = %q, want markdown", row.RenderMode)
		}
		if row.Status != StatusSuccess {
			t.Errorf("status = %q, want success", row.Status)
		}
		if row.CreatedAt != testNow && row.CreatedAt <= 0 {
			t.Errorf("createdAt = %d, want explicit milliseconds", row.CreatedAt)
		}
		if !row.Title.Valid || row.Title.String != "hello" {
			t.Errorf("title = %v, want hello", row.Title)
		}
		if !row.Content.Valid || row.Content.String != "long body" {
			t.Errorf("content = %v, want long body", row.Content)
		}
		if !row.Url.Valid || row.Url.String != "https://example.com/a" {
			t.Errorf("url = %v", row.Url)
		}

		deliveries := fix.deliveries(t, row.ID)
		if len(deliveries) != 1 {
			t.Fatalf("deliveries = %d, want 1", len(deliveries))
		}
		delivery := deliveries[0]
		if delivery.ChannelId.Int64 != channelID {
			t.Errorf("delivery channelId = %v, want %d", delivery.ChannelId, channelID)
		}
		if delivery.ChannelName != "sms-one" {
			t.Errorf("delivery channelName = %q, want sms-one", delivery.ChannelName)
		}
		if delivery.Status != StatusSuccess {
			t.Errorf("delivery status = %q, want success", delivery.Status)
		}
		if !delivery.LatencyMs.Valid || delivery.LatencyMs.Int64 < 0 {
			t.Errorf("latencyMs = %v, want a measured non-negative value", delivery.LatencyMs)
		}
		if delivery.Error.Valid {
			t.Errorf("error = %v, want NULL on success", delivery.Error)
		}

		// The adapter must receive the decrypted config and the message body.
		if adapter.callCount() != 1 {
			t.Fatalf("adapter calls = %d, want 1", adapter.callCount())
		}
		if got := adapter.configs[0]["api_key"]; got != "cipher" {
			t.Errorf("config api_key = %q, want the decrypted value (enc: stripped)", got)
		}
		if got := adapter.contexts[0]; got.ChannelName != "sms-one" || got.Username != "root" {
			t.Errorf("send context = %+v, want channel sms-one for root", got)
		}
	})
}

// TestPushFailureStillSucceedsAtHTTPLevel is the measured Node behaviour that
// surprises people: a delivery failure does not fail the request. The message
// returns 200 and the failure shows up in Message.status and the delivery rows.
func TestPushFailureStillSucceedsAtHTTPLevel(t *testing.T) {
	t.Run("failed delivery returns 200 with status failed [go]", func(t *testing.T) {
		adapter := &stubAdapter{channelType: "sms", result: failureResult("邮件服务未配置")}
		fix := newFixture(t, adapter)
		owner := insertUserNamed(t, fix.handle, "sms-one", userSpec{username: "root", allowSaveMessage: true})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "sms-one", channelType: "sms", enabled: true,
		})

		result, err := fix.service.Push(context.Background(), "root", Params{})
		if err != nil {
			t.Fatalf("Push must not error on a delivery failure: %v", err)
		}
		if result.Success {
			t.Error("Success = true, want false (status=failed maps to success:false)")
		}
		if result.Message != "邮件服务未配置" {
			t.Errorf("message = %q, want the adapter failure text", result.Message)
		}

		rows := fix.messages(t)
		if len(rows) != 1 {
			t.Fatalf("messages = %d, want 1 (a failed delivery is still persisted)", len(rows))
		}
		if rows[0].Status != StatusFailed {
			t.Errorf("message status = %q, want failed", rows[0].Status)
		}
		deliveries := fix.deliveries(t, rows[0].ID)
		if len(deliveries) != 1 {
			t.Fatalf("deliveries = %d, want 1", len(deliveries))
		}
		if deliveries[0].Status != StatusFailed {
			t.Errorf("delivery status = %q, want failed", deliveries[0].Status)
		}
		if !deliveries[0].Error.Valid || deliveries[0].Error.String != "邮件服务未配置" {
			t.Errorf("delivery error = %v, want the adapter failure text", deliveries[0].Error)
		}
	})
}

// TestPushFieldAliases covers the compatibility aliases documented in
// docs/openapi.yaml: short -> description, desp -> content, openid -> to.
func TestPushFieldAliases(t *testing.T) {
	t.Run("short desp and openid fill their targets [go]", func(t *testing.T) {
		adapter := &stubAdapter{channelType: "sms", result: successResult()}
		fix := newFixture(t, adapter)
		owner := insertUserNamed(t, fix.handle, "sms-one", userSpec{username: "root", allowSaveMessage: true})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "sms-one", channelType: "sms", enabled: true,
		})

		if _, err := fix.service.Push(context.Background(), "root", Params{
			Short:  strPtr("short text"),
			Desp:   strPtr("desp body"),
			Openid: strPtr("sms-one"),
		}); err != nil {
			t.Fatalf("Push: %v", err)
		}
		sent := adapter.calls[0]
		if sent.Description == nil || *sent.Description != "short text" {
			t.Errorf("description = %v, want short text", sent.Description)
		}
		if sent.Content == nil || *sent.Content != "desp body" {
			t.Errorf("content = %v, want desp body", sent.Content)
		}
		rows := fix.messages(t)
		if !rows[0].To.Valid || rows[0].To.String != "sms-one" {
			t.Errorf("message to = %v, want sms-one from openid", rows[0].To)
		}
	})

	t.Run("description and content win over their aliases [go]", func(t *testing.T) {
		adapter := &stubAdapter{channelType: "sms", result: successResult()}
		fix := newFixture(t, adapter)
		owner := insertUserNamed(t, fix.handle, "sms-one", userSpec{username: "root", allowSaveMessage: true})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "sms-one", channelType: "sms", enabled: true,
		})
		if _, err := fix.service.Push(context.Background(), "root", Params{
			Description: strPtr("primary"),
			Short:       strPtr("alias"),
			Content:     strPtr("body"),
			Desp:        strPtr("alias body"),
		}); err != nil {
			t.Fatalf("Push: %v", err)
		}
		sent := adapter.calls[0]
		if *sent.Description != "primary" {
			t.Errorf("description = %q, want primary", *sent.Description)
		}
		if *sent.Content != "body" {
			t.Errorf("content = %q, want body", *sent.Content)
		}
	})
}

// TestPushRenderMode covers the normalization Node applies: only `code` and
// `raw` survive, anything else becomes markdown.
func TestPushRenderMode(t *testing.T) {
	cases := []struct {
		name string
		send *string
		want string
	}{
		{"code is preserved [go]", strPtr("code"), channels.RenderCode},
		{"raw is preserved [go]", strPtr("raw"), channels.RenderRaw},
		{"unknown becomes markdown [go]", strPtr("html"), channels.RenderMarkdown},
		{"absent becomes markdown [go]", nil, channels.RenderMarkdown},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			adapter := &stubAdapter{channelType: "sms", result: successResult()}
			fix := newFixture(t, adapter)
			owner := insertUserNamed(t, fix.handle, "sms-one", userSpec{username: "root", allowSaveMessage: true})
			insertChannel(t, fix.handle, channelSpec{
				ownerID: owner, name: "sms-one", channelType: "sms", enabled: true,
			})
			params := Params{}
			if testCase.send != nil {
				params.RenderMode = testCase.send
			}
			if _, err := fix.service.Push(context.Background(), "root", params); err != nil {
				t.Fatalf("Push: %v", err)
			}
			if got := fix.messages(t)[0].RenderMode; got != testCase.want {
				t.Errorf("renderMode = %q, want %q", got, testCase.want)
			}
		})
	}
}

// TestPushWithoutPersistenceUsesUnsavedUUID covers the `persist=false` branch:
// UUID is the literal "unsaved" and nothing is written to Message.
func TestPushWithoutPersistenceUsesUnsavedUUID(t *testing.T) {
	t.Run("user without persistence gets the unsaved uuid [go]", func(t *testing.T) {
		fix := newFixture(t)
		owner := insertUserNamed(t, fix.handle, "push", userSpec{username: "root", allowSaveMessage: false})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "push", channelType: channels.TypeNone, enabled: true,
		})
		result, err := fix.service.Push(context.Background(), "root", Params{})
		if err != nil {
			t.Fatalf("Push: %v", err)
		}
		if result.UUID != unsavedUUID {
			t.Errorf("uuid = %q, want %q", result.UUID, unsavedUUID)
		}
		if count := fix.countMessages(t); count != 0 {
			t.Errorf("messages = %d, want 0 when persistence is off", count)
		}
	})

	t.Run("persistence disabled in options skips the message row [go]", func(t *testing.T) {
		fix := newFixture(t)
		fix.setOption(t, optionMessagePersistenceEnabled, "false")
		owner := insertUserNamed(t, fix.handle, "push", userSpec{username: "root", allowSaveMessage: true})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "push", channelType: channels.TypeNone, enabled: true,
		})
		result, err := fix.service.Push(context.Background(), "root", Params{})
		if err != nil {
			t.Fatalf("Push: %v", err)
		}
		if result.UUID != unsavedUUID {
			t.Errorf("uuid = %q, want %q", result.UUID, unsavedUUID)
		}
		if count := fix.countMessages(t); count != 0 {
			t.Errorf("messages = %d, want 0 (MessagePersistenceEnabled=false)", count)
		}
	})
}

// TestPushEmitsRealtimeEvents asserts the two SSE events Node broadcasts and
// their payload shape (docs/qa-evidence/go-migration/t2.8-run.txt).
func TestPushEmitsRealtimeEvents(t *testing.T) {
	t.Run("message created and delivery updated are broadcast [go]", func(t *testing.T) {
		adapter := &stubAdapter{channelType: "sms", result: successResult()}
		fix := newFixture(t, adapter)
		owner := insertUserNamed(t, fix.handle, "sms-one", userSpec{username: "root", allowSaveMessage: true})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "sms-one", channelType: "sms", enabled: true,
		})
		if _, err := fix.service.Push(context.Background(), "root", Params{Title: strPtr("t")}); err != nil {
			t.Fatalf("Push: %v", err)
		}

		created := fix.events.of(realtime.EventMessageCreated)
		if len(created) != 1 {
			t.Fatalf("message.created events = %d, want 1", len(created))
		}
		summary, ok := created[0].(realtime.MessageSummary)
		if !ok {
			t.Fatalf("message.created payload = %T, want realtime.MessageSummary", created[0])
		}
		if summary.ChannelName != "sms-one" || summary.ChannelType != "sms" {
			t.Errorf("summary = %+v, want the primary target", summary)
		}
		if summary.Status != StatusPending {
			t.Errorf("summary status = %q, want pending at creation time", summary.Status)
		}
		if !strings.HasSuffix(summary.CreatedAt, "Z") {
			t.Errorf("created_at = %q, want an ISO-8601 UTC instant", summary.CreatedAt)
		}

		updated := fix.events.of(realtime.EventDeliveryUpdated)
		if len(updated) != 1 {
			t.Fatalf("delivery.updated events = %d, want 1", len(updated))
		}
		view, ok := updated[0].(realtime.DeliveryView)
		if !ok {
			t.Fatalf("delivery.updated payload = %T, want realtime.DeliveryView", updated[0])
		}
		if view.Status != StatusSuccess || view.ChannelName != "sms-one" {
			t.Errorf("delivery view = %+v, want a successful sms-one delivery", view)
		}
		if view.MessageID == nil || *view.MessageID == 0 {
			t.Errorf("message_id = %v, want the persisted message id", view.MessageID)
		}
	})
}
