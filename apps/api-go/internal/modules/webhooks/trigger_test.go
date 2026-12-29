package webhooks

// Trigger tests (POST /webhook/{name}). The delivery half is the REAL
// push.DeliveryService over a stub channel adapter, so these cases prove the
// module reuses push's target resolution, message persistence and delivery
// rows instead of reimplementing them.
//
// Matrix covered below:
//
//	unknown link                 -> 404 WEBHOOK_NOT_FOUND
//	disabled webhook             -> 403 WEBHOOK_DISABLED
//	target channel deleted       -> 404 CHANNEL_NOT_FOUND
//	target channel disabled      -> 200 success:false, CHANNEL_DISABLED text
//	owner soft-deleted           -> 404 USER_NOT_FOUND
//	channel access token set     -> still fires (no token gate in the trigger)
//	successful delivery          -> 200 success:true + uuid, Message row
//	adapter failure              -> 200 success:false + the error text
//	owner cannot persist         -> uuid "unsaved"
//	null payload                 -> treated as an empty object

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	corechannels "github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

// triggerFixture is the shared setup: one owner, one enabled channel, one
// webhook pointing at it.
type triggerFixture struct {
	handle  *sql.DB
	service *Service
	adapter *stubAdapter
	owner   int64
	channel int64
	webhook int64
	link    string
}

func newTriggerFixture(t *testing.T) *triggerFixture {
	t.Helper()
	handle := testDB(t)
	adapter := &stubAdapter{channelType: "none", result: corechannels.Result{Success: true, Message: "已入库（不推送）"}}
	service := newTestService(t, handle, adapter)
	owner := insertUser(t, handle, "owner", true)
	channel := insertChannel(t, handle, owner, "alpha", "none", true)
	const link = "0123456789abcdef0123456789abcdef"
	id := insertWebhook(t, handle, owner, "ci", link, "alpha", true,
		`{"repo":"repository.full_name","who":"sender.login"}`,
		`{"title":"CI: $repo","description":"by {{ who }}","content":"repo=$repo"}`)
	return &triggerFixture{
		handle: handle, service: service, adapter: adapter,
		owner: owner, channel: channel, webhook: id, link: link,
	}
}

func TestTriggerErrors(t *testing.T) {
	t.Run("[go] returns WEBHOOK_NOT_FOUND for an unknown link", func(t *testing.T) {
		fixture := newTriggerFixture(t)
		_, err := fixture.service.Trigger(context.Background(), strings.Repeat("0", 32), nil)
		expectedCode(t, err, CodeWebhookNotFound)
		business, _ := AsError(err)
		if business.Message != "Webhook 不存在" {
			t.Errorf("message = %q", business.Message)
		}
		if len(fixture.adapter.messages) != 0 {
			t.Error("a missing webhook must not deliver")
		}
	})

	t.Run("[go] looks the webhook up by link, not by name", func(t *testing.T) {
		fixture := newTriggerFixture(t)
		_, err := fixture.service.Trigger(context.Background(), "ci", nil)
		expectedCode(t, err, CodeWebhookNotFound)
		if _, err := fixture.service.Trigger(context.Background(), fixture.link, nil); err != nil {
			t.Fatalf("trigger by link: %v", err)
		}
	})

	t.Run("[go] returns WEBHOOK_DISABLED for a disabled webhook", func(t *testing.T) {
		fixture := newTriggerFixture(t)
		if _, err := fixture.handle.ExecContext(context.Background(),
			`UPDATE "Webhook" SET enabled = 0 WHERE id = ?`, fixture.webhook); err != nil {
			t.Fatalf("disable webhook: %v", err)
		}
		_, err := fixture.service.Trigger(context.Background(), fixture.link, nil)
		expectedCode(t, err, CodeWebhookDisabled)
		business, _ := AsError(err)
		if business.Message != "Webhook 已被禁用" {
			t.Errorf("message = %q", business.Message)
		}
	})

	t.Run("[go] returns CHANNEL_NOT_FOUND when the target channel is gone", func(t *testing.T) {
		fixture := newTriggerFixture(t)
		if _, err := fixture.handle.ExecContext(context.Background(),
			`UPDATE "Webhook" SET targetChannel = 'ghost' WHERE id = ?`, fixture.webhook); err != nil {
			t.Fatalf("retarget webhook: %v", err)
		}
		_, err := fixture.service.Trigger(context.Background(), fixture.link, nil)
		expectedCode(t, err, CodeChannelNotFound)
		business, _ := AsError(err)
		if business.Message != "无效的渠道名称：ghost" {
			t.Errorf("message = %q", business.Message)
		}
	})

	t.Run("[go] returns USER_NOT_FOUND when the owner is soft-deleted", func(t *testing.T) {
		fixture := newTriggerFixture(t)
		softDeleteUser(t, fixture.handle, fixture.owner)
		_, err := fixture.service.Trigger(context.Background(), fixture.link, nil)
		expectedCode(t, err, CodeUserNotFound)
	})
}

func TestTriggerDelivery(t *testing.T) {
	t.Run("[go] delivers the constructed message through the push delivery layer", func(t *testing.T) {
		fixture := newTriggerFixture(t)
		payload := map[string]any{
			"repository": map[string]any{"full_name": "example-user/nectarpush"},
			"sender":     map[string]any{"login": "octocat"},
		}
		result, err := fixture.service.Trigger(context.Background(), fixture.link, payload)
		if err != nil {
			t.Fatalf("Trigger: %v", err)
		}
		if !result.Success {
			t.Errorf("success = false, message = %q", result.Message)
		}
		if result.Message != "" {
			t.Errorf("message = %q, want empty on success", result.Message)
		}
		if len(result.Data.UUID) != 32 || strings.Trim(result.Data.UUID, "0123456789abcdef") != "" {
			t.Errorf("uuid = %q, want 32 hex characters", result.Data.UUID)
		}

		if len(fixture.adapter.messages) != 1 {
			t.Fatalf("adapter calls = %d, want 1", len(fixture.adapter.messages))
		}
		message := fixture.adapter.messages[0]
		if message.Title == nil || *message.Title != "CI: example-user/nectarpush" {
			t.Errorf("title = %v", message.Title)
		}
		if message.Description == nil || *message.Description != "by octocat" {
			t.Errorf("description = %v", message.Description)
		}
		if message.Content == nil || *message.Content != "repo=example-user/nectarpush" {
			t.Errorf("content = %v", message.Content)
		}
		if message.URL != nil {
			t.Errorf("url = %v, want nil", message.URL)
		}
		if message.RenderMode != corechannels.RenderMarkdown {
			t.Errorf("renderMode = %q", message.RenderMode)
		}

		sc := fixture.adapter.contexts[0]
		if sc.UserID != fixture.owner || sc.Username != "owner" || sc.ChannelName != "alpha" {
			t.Errorf("send context = %+v", sc)
		}
		if sc.OverrideTo != nil {
			t.Errorf("overrideTo = %v, the trigger never overrides the recipient", sc.OverrideTo)
		}

		if got := countRows(t, fixture.handle, "Message"); got != 1 {
			t.Errorf("Message rows = %d, want 1", got)
		}
		if got := countRows(t, fixture.handle, "MessageDelivery"); got != 1 {
			t.Errorf("MessageDelivery rows = %d, want 1", got)
		}
		var (
			channelName, channelType, status, to string
			uuid                                 string
		)
		if err := fixture.handle.QueryRowContext(context.Background(),
			`SELECT uuid, channelName, channelType, status, coalesce("to", '') FROM "Message"`).
			Scan(&uuid, &channelName, &channelType, &status, &to); err != nil {
			t.Fatalf("read Message: %v", err)
		}
		if uuid != result.Data.UUID || channelName != "alpha" || channelType != "none" || status != "success" || to != "alpha" {
			t.Errorf("Message row = %q %q %q %q %q", uuid, channelName, channelType, status, to)
		}
	})

	t.Run("[go] reports success false with the adapter error text when delivery fails", func(t *testing.T) {
		handle := testDB(t)
		adapter := &stubAdapter{channelType: "none", result: corechannels.Result{Success: false, Message: "上游拒绝"}}
		service := newTestService(t, handle, adapter)
		owner := insertUser(t, handle, "owner", true)
		insertChannel(t, handle, owner, "alpha", "none", true)
		link := strings.Repeat("a", 32)
		insertWebhook(t, handle, owner, "ci", link, "alpha", true, `{}`, `{"title":"x"}`)

		result, err := service.Trigger(context.Background(), link, nil)
		if err != nil {
			t.Fatalf("Trigger: %v", err)
		}
		if result.Success {
			t.Error("success = true, want false")
		}
		if result.Message != "上游拒绝" {
			t.Errorf("message = %q", result.Message)
		}
		if result.Data.UUID == "" {
			t.Error("uuid must still be reported")
		}
	})

	t.Run("[go] returns CHANNEL_DISABLED text through the delivery layer", func(t *testing.T) {
		handle := testDB(t)
		adapter := &stubAdapter{channelType: "none", result: corechannels.Result{Success: true}}
		service := newTestService(t, handle, adapter)
		owner := insertUser(t, handle, "owner", true)
		insertChannel(t, handle, owner, "off", "none", false)
		link := strings.Repeat("b", 32)
		insertWebhook(t, handle, owner, "ci", link, "off", true, `{}`, `{}`)

		// Node's DeliveryService.resolveTargets THROWS CHANNEL_DISABLED, it does
		// not turn it into a failed outcome, so the trigger surfaces a 403.
		_, err := service.Trigger(context.Background(), link, nil)
		expectedCode(t, err, "CHANNEL_DISABLED")
		business, _ := AsError(err)
		if business.Message != "渠道 off 已被禁用" {
			t.Errorf("message = %q", business.Message)
		}
		if len(adapter.messages) != 0 {
			t.Error("a disabled channel must not reach the adapter")
		}
	})

	t.Run("[go] returns the unsaved uuid when the owner cannot persist messages", func(t *testing.T) {
		handle := testDB(t)
		adapter := &stubAdapter{channelType: "none", result: corechannels.Result{Success: true}}
		service := newTestService(t, handle, adapter)
		owner := insertUser(t, handle, "nopersist", false)
		insertChannel(t, handle, owner, "alpha", "none", true)
		link := strings.Repeat("c", 32)
		insertWebhook(t, handle, owner, "ci", link, "alpha", true, `{}`, `{"title":"x"}`)

		result, err := service.Trigger(context.Background(), link, nil)
		if err != nil {
			t.Fatalf("Trigger: %v", err)
		}
		if result.Data.UUID != "unsaved" {
			t.Errorf("uuid = %q, want unsaved", result.Data.UUID)
		}
		if got := countRows(t, handle, "Message"); got != 0 {
			t.Errorf("Message rows = %d, want 0", got)
		}
	})

	t.Run("[go] returns the unsaved uuid when MessagePersistenceEnabled is false", func(t *testing.T) {
		fixture := newTriggerFixture(t)
		setOption(t, fixture.handle, "MessagePersistenceEnabled", "false")
		result, err := fixture.service.Trigger(context.Background(), fixture.link, nil)
		if err != nil {
			t.Fatalf("Trigger: %v", err)
		}
		if result.Data.UUID != "unsaved" {
			t.Errorf("uuid = %q, want unsaved", result.Data.UUID)
		}
	})

	t.Run("[go] still fires when the target channel has an access token", func(t *testing.T) {
		fixture := newTriggerFixture(t)
		setChannelToken(t, fixture.handle, fixture.channel, "cipher-token")
		result, err := fixture.service.Trigger(context.Background(), fixture.link, nil)
		if err != nil {
			t.Fatalf("Trigger: %v", err)
		}
		if !result.Success {
			t.Fatalf("success = false (%q); the trigger must not enforce the push token gate", result.Message)
		}
	})
}

func TestTriggerPayload(t *testing.T) {
	t.Run("[go] tolerates a null payload by resolving every variable to empty", func(t *testing.T) {
		fixture := newTriggerFixture(t)
		result, err := fixture.service.Trigger(context.Background(), fixture.link, nil)
		if err != nil {
			t.Fatalf("Trigger: %v", err)
		}
		if !result.Success {
			t.Fatalf("success = false (%q)", result.Message)
		}
		message := fixture.adapter.messages[0]
		if message.Title == nil || *message.Title != "CI: " {
			t.Errorf("title = %v", message.Title)
		}
		if message.Description == nil || *message.Description != "by " {
			t.Errorf("description = %v", message.Description)
		}
	})

	t.Run("[go] reads array indexes and stringifies object leaves", func(t *testing.T) {
		handle := testDB(t)
		adapter := &stubAdapter{channelType: "none", result: corechannels.Result{Success: true}}
		service := newTestService(t, handle, adapter)
		owner := insertUser(t, handle, "owner", true)
		insertChannel(t, handle, owner, "alpha", "none", true)
		link := strings.Repeat("d", 32)
		insertWebhook(t, handle, owner, "ci", link, "alpha", true,
			`{"first":"items[0].name","owner":"repository.owner","count":"items.0.n"}`,
			`{"content":"$first $owner $count"}`)

		payload := map[string]any{
			"items":      []any{map[string]any{"name": "first", "n": float64(2)}, map[string]any{"name": "second"}},
			"repository": map[string]any{"owner": map[string]any{"login": "octocat"}},
		}
		if _, err := service.Trigger(context.Background(), link, payload); err != nil {
			t.Fatalf("Trigger: %v", err)
		}
		message := adapter.messages[0]
		if message.Content == nil {
			t.Fatal("content is nil")
		}
		if *message.Content != `first {"login":"octocat"} 2` {
			t.Errorf("content = %q", *message.Content)
		}
	})

	t.Run("[go] falls back to an empty rule set when the stored JSON is broken", func(t *testing.T) {
		handle := testDB(t)
		adapter := &stubAdapter{channelType: "none", result: corechannels.Result{Success: true}}
		service := newTestService(t, handle, adapter)
		owner := insertUser(t, handle, "owner", true)
		insertChannel(t, handle, owner, "alpha", "none", true)
		link := strings.Repeat("e", 32)
		insertWebhook(t, handle, owner, "ci", link, "alpha", true, `{not json`, `{not json`)

		result, err := service.Trigger(context.Background(), link, map[string]any{"a": "b"})
		if err != nil {
			t.Fatalf("Trigger: %v", err)
		}
		if !result.Success {
			t.Fatalf("success = false (%q)", result.Message)
		}
		message := adapter.messages[0]
		if message.Title != nil || message.Description != nil || message.Content != nil || message.URL != nil {
			t.Errorf("message = %+v, want every field nil", message)
		}
	})

	t.Run("[go] decodes a JSON trigger body exactly like the HTTP layer does", func(t *testing.T) {
		fixture := newTriggerFixture(t)
		var payload map[string]any
		const raw = `{"repository":{"full_name":"a/b"},"sender":{"login":"me"}}`
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		if _, err := fixture.service.Trigger(context.Background(), fixture.link, payload); err != nil {
			t.Fatalf("Trigger: %v", err)
		}
		title := fixture.adapter.messages[0].Title
		if title == nil || *title != "CI: a/b" {
			t.Errorf("title = %v", title)
		}
	})
}
