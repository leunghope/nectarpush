package channels

// Translation of the Node channel specs into module-level Go tests:
//
//	apps/api/test/contract.e2e.spec.ts  describe('channels (contract: /api/channels, /api/channels/types)')
//	apps/api/test/contract.e2e.spec.ts  describe('Q-07 channel-level token lifecycle')
//
// Case names keep the Node title plus the "[go]" suffix required by
// docs/go-migration-exec/stage-3.md §0. The Node specs drive a live HTTP server;
// these call the module directly, so the HTTP envelope itself is covered by
// scripts/go-parity/cases/channels.txt (28 replayed cases) and by
// internal/http's handler tests. Everything below asserts the semantics the
// envelope carries: masking, validation text, ownership, ordering, cascade.

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestCreateMasksSecrets covers contract "create masks secrets, list paginates,
// detail/update/delete round-trip": the create echo masks every secret field
// with the six-asterisk rule while the database keeps an 'enc:'-prefixed
// ciphertext.
func TestCreateMasksSecrets(t *testing.T) {
	ctx := context.Background()
	handle := testDB(t)
	owner := insertUser(t, handle, "owner")
	service := newService(t, handle)

	t.Run("create masks secrets, list paginates, detail/update/delete round-trip [go]", func(t *testing.T) {
		created, err := service.Create(ctx, owner, CreateInput{
			Type:   "bark",
			Name:   "e2e-bark",
			Config: map[string]string{"url": "https://api.day.app", "secret": "e2e-push-key"},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if created.Name != "e2e-bark" {
			t.Fatalf("name = %q", created.Name)
		}
		// F: 敏感字段脱敏 — key kept, value replaced with six asterisks.
		if got := created.Config["secret"]; got != "******" {
			t.Fatalf("masked secret = %q, want ******", got)
		}
		if got := created.Config["url"]; got != "https://api.day.app" {
			t.Fatalf("plain field = %q", got)
		}
		// Nothing else leaks: the stored config must not contain the plaintext.
		stored := channelRow(t, handle, created.ID)
		if strings.Contains(stored.Config, "e2e-push-key") {
			t.Fatalf("stored config leaks the secret: %s", stored.Config)
		}
		if !strings.Contains(stored.Config, `enc:`) {
			t.Fatalf("stored secret is not sealed: %s", stored.Config)
		}
		if created.AccessToken != nil {
			t.Fatalf("access_token = %v, want null when no token was supplied", *created.AccessToken)
		}

		// created_at must be the Node toISOString shape with milliseconds.
		if _, err := time.Parse("2006-01-02T15:04:05.000Z", created.CreatedAt); err != nil {
			t.Fatalf("created_at = %q, not an ISO string with milliseconds", created.CreatedAt)
		}
		if created.CreatedAt != "2025-11-24T16:00:00.000Z" {
			t.Fatalf("created_at = %q, want the pinned fixture instant", created.CreatedAt)
		}

		list, err := service.List(ctx, owner, "", false)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		items := list.Items.([]View)
		if len(items) != 1 {
			t.Fatalf("items = %d, want 1", len(items))
		}
		if list.Page.Total != 1 || list.Page.Page != 1 || list.Page.PageSize != 1 || list.Page.TotalPages != 1 {
			t.Fatalf("page = %+v", list.Page)
		}

		detail, err := service.Get(ctx, owner, created.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if detail.Name != "e2e-bark" {
			t.Fatalf("detail name = %q", detail.Name)
		}

		disabled := false
		updated, err := service.Update(ctx, owner, created.ID, UpdateInput{StatusOnly: true, Enabled: &disabled})
		if err != nil {
			t.Fatalf("Update status_only: %v", err)
		}
		if updated.Enabled {
			t.Fatal("status_only update did not disable the channel")
		}

		// F: 空 secret 保留旧值.
		kept, err := service.Update(ctx, owner, created.ID, UpdateInput{
			Config: map[string]string{"url": "https://api.day.app", "secret": ""},
		})
		if err != nil {
			t.Fatalf("Update keep secret: %v", err)
		}
		if got := kept.Config["secret"]; got != "******" {
			t.Fatalf("secret after blank update = %q, want ******", got)
		}

		if err := service.Delete(ctx, owner, created.ID); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		_, err = service.Get(ctx, owner, created.ID)
		expectedCode(t, err, CodeChannelNotFound)
	})
}

// TestListOrderingAndBrief covers the list contract: ordering by id ascending,
// keyword filtering by name substring, and the brief projection.
func TestListOrderingAndBrief(t *testing.T) {
	ctx := context.Background()
	handle := testDB(t)
	owner := insertUser(t, handle, "owner")
	other := insertUser(t, handle, "other")
	service := newService(t, handle)

	first := insertChannel(t, handle, owner, "alpha", "none", "{}", true)
	second := insertChannel(t, handle, owner, "beta", "none", "{}", true)
	insertChannel(t, handle, other, "gamma", "none", "{}", true)

	t.Run("list orders by id and hides other owners' channels [go]", func(t *testing.T) {
		list, err := service.List(ctx, owner, "", false)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		items := list.Items.([]View)
		if len(items) != 2 || items[0].ID != first || items[1].ID != second {
			t.Fatalf("items = %+v, want ids [%d %d]", items, first, second)
		}
	})

	t.Run("keyword filters by name substring [go]", func(t *testing.T) {
		list, err := service.List(ctx, owner, "bet", false)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		items := list.Items.([]View)
		if len(items) != 1 || items[0].ID != second {
			t.Fatalf("items = %+v", items)
		}
	})

	t.Run("brief keeps only id/name/type/enabled [go]", func(t *testing.T) {
		list, err := service.List(ctx, owner, "", true)
		if err != nil {
			t.Fatalf("List brief: %v", err)
		}
		items := list.Items.([]BriefView)
		if len(items) != 2 {
			t.Fatalf("items = %d", len(items))
		}
		for _, item := range items {
			if item.ID == 0 || item.Name == "" || item.Type == "" {
				t.Fatalf("brief item incomplete: %+v", item)
			}
		}
		// The brief projection has no config/description/created_at fields at
		// all — encoding one must not emit them.
		raw, err := json.Marshal(items[0])
		if err != nil {
			t.Fatalf("marshal brief: %v", err)
		}
		for _, banned := range []string{"config", "description", "created_at"} {
			if strings.Contains(string(raw), banned) {
				t.Fatalf("brief payload leaks %q: %s", banned, raw)
			}
		}
	})

	t.Run("empty list still reports page 1 with page_size 1 [go]", func(t *testing.T) {
		list, err := service.List(ctx, other+1000, "", false)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if items := list.Items.([]View); len(items) != 0 {
			t.Fatalf("items = %d, want 0", len(items))
		}
		want := PageMeta{Page: 1, PageSize: 1, Total: 0, TotalPages: 0}
		if list.Page != want {
			t.Fatalf("page = %+v, want %+v", list.Page, want)
		}
	})
}

// TestOwnershipIsolation covers the "only your own channels" rule: a valid id
// owned by somebody else is indistinguishable from a missing one.
func TestOwnershipIsolation(t *testing.T) {
	ctx := context.Background()
	handle := testDB(t)
	owner := insertUser(t, handle, "owner")
	intruder := insertUser(t, handle, "intruder")
	service := newService(t, handle)
	id := insertChannel(t, handle, owner, "private", "none", "{}", true)

	t.Run("other owners' channels are 404 CHANNEL_NOT_FOUND [go]", func(t *testing.T) {
		_, err := service.Get(ctx, intruder, id)
		expectedCode(t, err, CodeChannelNotFound)
	})

	t.Run("update, delete, token and test are owner scoped [go]", func(t *testing.T) {
		enabled := false
		_, err := service.Update(ctx, intruder, id, UpdateInput{Enabled: &enabled})
		expectedCode(t, err, CodeChannelNotFound)
		_, err = service.RotateToken(ctx, intruder, id, nil)
		expectedCode(t, err, CodeChannelNotFound)
		_, err = service.Test(ctx, intruder, id, nil)
		expectedCode(t, err, CodeNotFound)
		err = service.Delete(ctx, intruder, id)
		expectedCode(t, err, CodeChannelNotFound)
		// The row is untouched.
		if _, getErr := service.Get(ctx, owner, id); getErr != nil {
			t.Fatalf("owner lost the channel: %v", getErr)
		}
	})
}

// TestUpdateSemantics covers PATCH: partial updates keep untouched fields,
// status_only touches nothing but the switch, and the name rules fire in Node's
// order (reserved before duplicate).
func TestUpdateSemantics(t *testing.T) {
	ctx := context.Background()
	handle := testDB(t)
	owner := insertUser(t, handle, "owner")
	service := newService(t, handle)

	id := insertChannel(t, handle, owner, "keep-me", "none", "{}", true)

	t.Run("status_only flips the switch and leaves the rest alone [go]", func(t *testing.T) {
		disabled := false
		view, err := service.Update(ctx, owner, id, UpdateInput{StatusOnly: true, Enabled: &disabled})
		if err != nil {
			t.Fatalf("Update: %v", err)
		}
		if view.Enabled {
			t.Fatal("enabled = true, want false")
		}
		if view.Name != "keep-me" {
			t.Fatalf("name = %q, want an untouched name", view.Name)
		}
		// The Node implementation falls back to the stored value when enabled
		// is omitted: status_only without body.enabled is a no-op read.
		view, err = service.Update(ctx, owner, id, UpdateInput{StatusOnly: true})
		if err != nil {
			t.Fatalf("Update status_only without enabled: %v", err)
		}
		if view.Enabled {
			t.Fatal("status_only without enabled changed the switch")
		}
	})

	t.Run("partial update keeps untouched fields [go]", func(t *testing.T) {
		description := "说明"
		view, err := service.Update(ctx, owner, id, UpdateInput{Description: &description})
		if err != nil {
			t.Fatalf("Update: %v", err)
		}
		if view.Description == nil || *view.Description != "说明" {
			t.Fatalf("description = %v", view.Description)
		}
		if view.Name != "keep-me" {
			t.Fatalf("name = %q", view.Name)
		}
		// Node stores `input.description ?? null`, so an empty string is kept as
		// an empty string — only an explicit JSON null clears the column, and the
		// generated request struct cannot tell null from absent (documented
		// deviation in docs/qa-evidence/go-migration/t3.4-run.txt).
		empty := ""
		view, err = service.Update(ctx, owner, id, UpdateInput{Description: &empty})
		if err != nil {
			t.Fatalf("Update: %v", err)
		}
		if view.Description == nil || *view.Description != "" {
			t.Fatalf("description = %v, want an empty string", view.Description)
		}
	})

	t.Run("duplicate name is rejected before touching the row [go]", func(t *testing.T) {
		insertChannel(t, handle, owner, "taken", "none", "{}", true)
		taken := "taken"
		_, err := service.Update(ctx, owner, id, UpdateInput{Name: &taken})
		expectedCode(t, err, CodeDuplicateName)
	})

	t.Run("reserved name is rejected for non-email types [go]", func(t *testing.T) {
		reserved := "email"
		_, err := service.Update(ctx, owner, id, UpdateInput{Name: &reserved})
		expectedCode(t, err, CodeChannelNameReserved)
	})

	t.Run("renaming to the same value skips the name checks [go]", func(t *testing.T) {
		same := "keep-me"
		if _, err := service.Update(ctx, owner, id, UpdateInput{Name: &same}); err != nil {
			t.Fatalf("Update: %v", err)
		}
	})

	t.Run("clearing and re-sealing the channel token [go]", func(t *testing.T) {
		token := "manual-token"
		if _, err := service.Update(ctx, owner, id, UpdateInput{Token: &token}); err != nil {
			t.Fatalf("Update token: %v", err)
		}
		stored := channelRow(t, handle, id)
		if !stored.AccessToken.Valid || stored.AccessToken.String == "" {
			t.Fatal("token was not stored")
		}
		if strings.Contains(stored.AccessToken.String, "manual-token") {
			t.Fatalf("token stored in clear: %q", stored.AccessToken.String)
		}
		empty := ""
		if _, err := service.Update(ctx, owner, id, UpdateInput{Token: &empty}); err != nil {
			t.Fatalf("Update clear token: %v", err)
		}
		if stored := channelRow(t, handle, id); stored.AccessToken.Valid {
			t.Fatalf("token = %q, want NULL after clearing", stored.AccessToken.String)
		}
	})
}

// TestDeleteDetachesReferences covers DELETE: Node's Prisma delete relies on the
// schema's ON DELETE SET NULL for Message.channelId and
// MessageDelivery.channelId. modernc.org/sqlite runs with foreign_keys off, so
// the module performs the detach explicitly; this test proves the rows survive
// with a NULL channel id instead of vanishing or blocking the delete.
func TestDeleteDetachesReferences(t *testing.T) {
	ctx := context.Background()
	handle := testDB(t)
	owner := insertUser(t, handle, "owner")
	service := newService(t, handle)
	id := insertChannel(t, handle, owner, "doomed", "none", "{}", true)

	message, err := handle.ExecContext(ctx, `
		INSERT INTO "Message" (ownerId, uuid, title, channelName, channelType, status, channelId, createdAt)
		VALUES (?, 'uuid-1', 'title', 'doomed', 'none', 'success', ?, ?)`, owner, id, testNow)
	if err != nil {
		t.Fatalf("insert message: %v", err)
	}
	messageID, err := message.LastInsertId()
	if err != nil {
		t.Fatalf("message id: %v", err)
	}
	if _, err := handle.ExecContext(ctx, `
		INSERT INTO "MessageDelivery" (messageId, channelId, channelName, status, createdAt)
		VALUES (?, ?, 'doomed', 'success', ?)`, messageID, id, testNow); err != nil {
		t.Fatalf("insert delivery: %v", err)
	}

	t.Run("delete detaches messages and deliveries instead of cascading [go]", func(t *testing.T) {
		if err := service.Delete(ctx, owner, id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		var channelID *int64
		if err := handle.QueryRowContext(ctx, `SELECT "channelId" FROM "Message" WHERE id = ?`, messageID).Scan(&channelID); err != nil {
			t.Fatalf("message disappeared: %v", err)
		}
		if channelID != nil {
			t.Fatalf("message.channelId = %d, want NULL", *channelID)
		}
		var deliveryChannelID *int64
		if err := handle.QueryRowContext(ctx, `SELECT "channelId" FROM "MessageDelivery" WHERE "messageId" = ?`, messageID).Scan(&deliveryChannelID); err != nil {
			t.Fatalf("delivery disappeared: %v", err)
		}
		if deliveryChannelID != nil {
			t.Fatalf("delivery.channelId = %d, want NULL", *deliveryChannelID)
		}
	})

	t.Run("deleting a missing channel is 404 [go]", func(t *testing.T) {
		expectedCode(t, service.Delete(ctx, owner, id), CodeChannelNotFound)
	})
}

// TestRotateTokenInvalidates covers contract describe('Q-07 channel-level token
// lifecycle'): the plaintext is echoed once, no read path returns it, rotation
// replaces the stored value immediately, and an omitted token generates 32 hex.
func TestRotateTokenInvalidates(t *testing.T) {
	ctx := context.Background()
	handle := testDB(t)
	owner := insertUser(t, handle, "owner")
	service := newService(t, handle)

	oldToken := "q07-token-old"
	created, err := service.Create(ctx, owner, CreateInput{Type: "none", Name: "q07-none", Token: &oldToken})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.AccessToken == nil || *created.AccessToken != oldToken {
		t.Fatalf("create echo = %v, want the plaintext once", created.AccessToken)
	}
	id := created.ID

	t.Run("reads never echo the token [go]", func(t *testing.T) {
		detail, err := service.Get(ctx, owner, id)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		raw, err := json.Marshal(detail)
		if err != nil {
			t.Fatalf("marshal detail: %v", err)
		}
		if strings.Contains(string(raw), oldToken) || strings.Contains(string(raw), "access_token") {
			t.Fatalf("detail leaks the token: %s", raw)
		}
		list, err := service.List(ctx, owner, "", false)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		raw, err = json.Marshal(list)
		if err != nil {
			t.Fatalf("marshal list: %v", err)
		}
		if strings.Contains(string(raw), oldToken) {
			t.Fatalf("list leaks the token: %s", raw)
		}
	})

	t.Run("rotation replaces the stored value immediately [go]", func(t *testing.T) {
		// The stored value is sealed; decrypting it must yield the old token
		// before the rotation and the new one after — that is exactly what
		// channels.service.ts verifyToken compares against, so a stale token
		// cannot survive a rotation.
		before := channelRow(t, handle, id)
		if !before.AccessToken.Valid {
			t.Fatal("token was not stored")
		}
		plainBefore, err := hexDecrypt(before.AccessToken.String)
		if err != nil || plainBefore != oldToken {
			t.Fatalf("stored token = %q (%v), want %q", plainBefore, err, oldToken)
		}

		newToken := "q07-token-new"
		echoed, err := service.RotateToken(ctx, owner, id, &newToken)
		if err != nil {
			t.Fatalf("RotateToken: %v", err)
		}
		if echoed != newToken {
			t.Fatalf("echo = %q, want %q", echoed, newToken)
		}
		after := channelRow(t, handle, id)
		plainAfter, err := hexDecrypt(after.AccessToken.String)
		if err != nil {
			t.Fatalf("decrypt: %v", err)
		}
		if plainAfter != newToken {
			t.Fatalf("stored token = %q, want %q", plainAfter, newToken)
		}
		if plainAfter == oldToken {
			t.Fatal("old token still stored after rotation")
		}
	})

	t.Run("generated rotation is 32 lowercase hex characters [go]", func(t *testing.T) {
		fresh, err := service.RotateToken(ctx, owner, id, nil)
		if err != nil {
			t.Fatalf("RotateToken: %v", err)
		}
		if len(fresh) != 32 {
			t.Fatalf("len = %d, want 32", len(fresh))
		}
		for _, char := range fresh {
			if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
				t.Fatalf("token %q is not lowercase hex", fresh)
			}
		}
		// A blank token behaves like an omitted one (Node trims before deciding).
		blank := "   "
		generated, err := service.RotateToken(ctx, owner, id, &blank)
		if err != nil {
			t.Fatalf("RotateToken blank: %v", err)
		}
		if generated == blank || len(generated) != 32 {
			t.Fatalf("blank token was stored verbatim: %q", generated)
		}
	})

	t.Run("rotating a missing channel is 404 CHANNEL_NOT_FOUND [go]", func(t *testing.T) {
		_, err := service.RotateToken(ctx, owner, 999999, nil)
		expectedCode(t, err, CodeChannelNotFound)
	})
}

// TestCreateValidation covers the create-time rules: unsupported type, reserved
// name, duplicate name, and per-type configSchema validation with Node's exact
// Chinese text.
func TestCreateValidation(t *testing.T) {
	ctx := context.Background()
	handle := testDB(t)
	owner := insertUser(t, handle, "owner")
	service := newService(t, handle)

	t.Run("unknown channel type [go]", func(t *testing.T) {
		_, err := service.Create(ctx, owner, CreateInput{Type: "nope", Name: "any"})
		expectedCode(t, err, CodeValidationFailed)
		if message := err.Error(); !strings.Contains(message, "不支持的通道类型：nope") {
			t.Fatalf("message = %q", message)
		}
	})

	t.Run("rejects the reserved channel name email [go]", func(t *testing.T) {
		_, err := service.Create(ctx, owner, CreateInput{Type: "none", Name: "email"})
		expectedCode(t, err, CodeChannelNameReserved)
	})

	t.Run("the email type may use the reserved name [go]", func(t *testing.T) {
		created, err := service.Create(ctx, owner, CreateInput{
			Type:   "email",
			Name:   "email",
			Config: map[string]string{"account_id": "owner@example.com"},
		})
		if err != nil {
			t.Fatalf("Create email: %v", err)
		}
		if created.Name != "email" {
			t.Fatalf("name = %q", created.Name)
		}
	})

	t.Run("duplicate name per owner [go]", func(t *testing.T) {
		if _, err := service.Create(ctx, owner, CreateInput{Type: "none", Name: "dup"}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		_, err := service.Create(ctx, owner, CreateInput{Type: "none", Name: "dup"})
		expectedCode(t, err, CodeDuplicateName)
	})

	t.Run("the same name is allowed for a different owner [go]", func(t *testing.T) {
		other := insertUser(t, handle, "other")
		if _, err := service.Create(ctx, other, CreateInput{Type: "none", Name: "dup"}); err != nil {
			t.Fatalf("Create for another owner: %v", err)
		}
	})

	t.Run("required config field carries the Node label text [go]", func(t *testing.T) {
		_, err := service.Create(ctx, owner, CreateInput{
			Type:   "bark",
			Name:   "no-secret",
			Config: map[string]string{"url": "https://api.day.app"},
		})
		expectedCode(t, err, CodeValidationFailed)
		if got := fieldError(t, err, "secret"); got != "Push Key 不能为空" {
			t.Fatalf("field error = %q", got)
		}
	})

	t.Run("blank required field is rejected like a missing one [go]", func(t *testing.T) {
		_, err := service.Create(ctx, owner, CreateInput{
			Type:   "bark",
			Name:   "blank-secret",
			Config: map[string]string{"url": "https://api.day.app", "secret": "   "},
		})
		if got := fieldError(t, err, "secret"); got != "Push Key 不能为空" {
			t.Fatalf("field error = %q", got)
		}
	})

	t.Run("email account must look like an address [go]", func(t *testing.T) {
		_, err := service.Create(ctx, owner, CreateInput{
			Type:   "email",
			Name:   "mail-1",
			Config: map[string]string{"account_id": "not-an-address"},
		})
		if got := fieldError(t, err, "account_id"); got != "邮箱格式不正确" {
			t.Fatalf("field error = %q", got)
		}
	})

	t.Run("webhook rejects plain HTTP, self references and bad JSON [go]", func(t *testing.T) {
		_, err := service.Create(ctx, owner, CreateInput{
			Type:   "webhook",
			Name:   "hook-http",
			Config: map[string]string{"url": "http://example.com/x"},
		})
		if got := fieldError(t, err, "url"); got != "请求地址必须为 HTTPS" {
			t.Fatalf("plain HTTP error = %q", got)
		}
		_, err = service.Create(ctx, owner, CreateInput{
			Type:   "webhook",
			Name:   "hook-self",
			Config: map[string]string{"url": "http://127.0.0.1:3000/api/hook"},
		})
		if got := fieldError(t, err, "url"); got != "请求地址不能指向本服务" {
			t.Fatalf("self reference error = %q", got)
		}
		_, err = service.Create(ctx, owner, CreateInput{
			Type:   "webhook",
			Name:   "hook-json",
			Config: map[string]string{"url": "https://example.com/x", "other": "{not json"},
		})
		if got := fieldError(t, err, "other"); got != "请求模板必须为合法 JSON" {
			t.Fatalf("template error = %q", got)
		}
		_, err = service.Create(ctx, owner, CreateInput{
			Type:   "webhook",
			Name:   "hook-url",
			Config: map[string]string{"url": "https://"},
		})
		if got := fieldError(t, err, "url"); got != "请求地址格式不正确" {
			t.Fatalf("malformed url error = %q", got)
		}
	})

	t.Run("group children must be comma separated numeric ids [go]", func(t *testing.T) {
		_, err := service.Create(ctx, owner, CreateInput{
			Type:   "group",
			Name:   "grp",
			Config: map[string]string{"other": "1, x, 3"},
		})
		if got := fieldError(t, err, "other"); got != "子通道 ID 列表必须为逗号分隔的数字 id" {
			t.Fatalf("field error = %q", got)
		}
	})

	t.Run("group children must exist and belong to the owner [go]", func(t *testing.T) {
		stranger := insertUser(t, handle, "stranger")
		foreign := insertChannel(t, handle, stranger, "foreign", "none", "{}", true)
		_, err := service.Create(ctx, owner, CreateInput{
			Type:   "group",
			Name:   "grp-missing",
			Config: map[string]string{"other": "999999"},
		})
		expectedCode(t, err, CodeValidationFailed)
		if got := fieldError(t, err, "other"); got != "子通道不存在或不属于当前用户：999999" {
			t.Fatalf("missing child error = %q", got)
		}
		_, err = service.Create(ctx, owner, CreateInput{
			Type:   "group",
			Name:   "grp-foreign",
			Config: map[string]string{"other": strconv.FormatInt(foreign, 10)},
		})
		expectedCode(t, err, CodeValidationFailed)
	})

	t.Run("group children may not be groups themselves [go]", func(t *testing.T) {
		nested := insertChannel(t, handle, owner, "nested-group", "group", `{"other":"1"}`, true)
		_, err := service.Create(ctx, owner, CreateInput{
			Type:   "group",
			Name:   "grp-nested",
			Config: map[string]string{"other": strconv.FormatInt(nested, 10)},
		})
		expectedCode(t, err, CodeValidationFailed)
		if got := fieldError(t, err, "other"); got != "子通道不能是群组通道：nested-group" {
			t.Fatalf("nested error = %q", got)
		}
	})

	t.Run("a group may not contain itself on update [go]", func(t *testing.T) {
		groupID := insertChannel(t, handle, owner, "self-group", "group", `{"other":"1"}`, true)
		_, err := service.Update(ctx, owner, groupID, UpdateInput{
			Config: map[string]string{"other": strconv.FormatInt(groupID, 10)},
		})
		expectedCode(t, err, CodeValidationFailed)
		if got := fieldError(t, err, "other"); got != "子通道不能包含群组自身" {
			t.Fatalf("self error = %q", got)
		}
	})

	t.Run("none type accepts any config [go]", func(t *testing.T) {
		if _, err := service.Create(ctx, owner, CreateInput{
			Type:   "none",
			Name:   "anything",
			Config: map[string]string{"whatever": "goes"},
		}); err != nil {
			t.Fatalf("Create none: %v", err)
		}
	})

	t.Run("enabled defaults to true and is overridable [go]", func(t *testing.T) {
		created, err := service.Create(ctx, owner, CreateInput{Type: "none", Name: "on-by-default"})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if !created.Enabled {
			t.Fatal("enabled = false, want the Prisma default true")
		}
		disabled := false
		created, err = service.Create(ctx, owner, CreateInput{Type: "none", Name: "off", Enabled: &disabled})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if created.Enabled {
			t.Fatal("enabled = true, want the explicit false")
		}
	})
}

// TestValidationHelpers covers the body-level Zod translation, which the HTTP
// layer renders as 422 VALIDATION_FAILED with "参数校验失败：…".
func TestValidationHelpers(t *testing.T) {
	t.Run("missing body reports (body) Required [go]", func(t *testing.T) {
		err := ZodBodyRequired()
		expectedCode(t, err, CodeValidationFailed)
		if err.Message != "参数校验失败：(body) Required" {
			t.Fatalf("message = %q", err.Message)
		}
		details := err.Details.([]Issue)
		if len(details) != 1 || details[0].Field != "(body)" || details[0].Message != "Required" {
			t.Fatalf("details = %+v", details)
		}
	})

	t.Run("create body enforces length limits [go]", func(t *testing.T) {
		issues := ValidateCreateBody(CreateBody{})
		if len(issues) != 2 || issues[0].Field != "type" || issues[1].Field != "name" {
			t.Fatalf("issues = %+v", issues)
		}
		longName := strings.Repeat("n", 21)
		issues = ValidateCreateBody(CreateBody{Type: "none", Name: longName})
		if len(issues) != 1 || issues[0].Message != "String must contain at most 20 character(s)" {
			t.Fatalf("issues = %+v", issues)
		}
		longDescription := strings.Repeat("d", 101)
		issues = ValidateCreateBody(CreateBody{Type: "none", Name: "ok", Description: &longDescription})
		if len(issues) != 1 || !strings.Contains(issues[0].Message, "at most 100 character") {
			t.Fatalf("issues = %+v", issues)
		}
	})

	t.Run("update body may be empty [go]", func(t *testing.T) {
		if issues := ValidateUpdateBody(UpdateBody{}); len(issues) != 0 {
			t.Fatalf("issues = %+v, want none", issues)
		}
	})

	t.Run("length is counted in UTF-16 code units [go]", func(t *testing.T) {
		// 20 CJK characters are 20 code units; 11 emoji are 22 units.
		if got := jsStringLength(strings.Repeat("中", 20)); got != 20 {
			t.Fatalf("CJK length = %d, want 20", got)
		}
		if got := jsStringLength(strings.Repeat("😀", 11)); got != 22 {
			t.Fatalf("emoji length = %d, want 22", got)
		}
	})
}

// TestServiceErrorShape keeps the error contract honest: *Error carries the
// contract code and the Chinese message the envelope renders.
func TestServiceErrorShape(t *testing.T) {
	t.Run("errors.As unwraps the contract error [go]", func(t *testing.T) {
		original := ChannelNotFound()
		wrapped := errors.New("boom")
		if _, ok := AsError(wrapped); ok {
			t.Fatal("AsError accepted an unrelated error")
		}
		if _, ok := AsError(original); !ok {
			t.Fatal("AsError rejected a contract error")
		}
		if original.Code != CodeChannelNotFound || original.Message != "渠道不存在" {
			t.Fatalf("error = %+v", original)
		}
	})
}

func TestReservedSelectorNames(t *testing.T) {
	for _, name := range []string{"@all", "a|b", "|"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			handle := testDB(t)
			owner := insertUser(t, handle, "owner")
			service := newService(t, handle)
			_, err := service.Create(ctx, owner, CreateInput{Type: "none", Name: name})
			expectedCode(t, err, CodeChannelNameReserved)

			id := insertChannel(t, handle, owner, name, "none", "{}", true)
			desc := "updated"
			kept, err := service.Update(ctx, owner, id, UpdateInput{Name: &name, Description: &desc})
			if err != nil || kept.Name != name || kept.Description == nil || *kept.Description != desc {
				t.Fatalf("legacy update: %+v, err=%v", kept, err)
			}
			valid := "normal-name"
			if _, err := service.Update(ctx, owner, id, UpdateInput{Name: &valid}); err != nil {
				t.Fatal(err)
			}
			_, err = service.Update(ctx, owner, id, UpdateInput{Name: &name})
			expectedCode(t, err, CodeChannelNameReserved)
		})
	}
}
