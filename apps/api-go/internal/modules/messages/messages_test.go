package messages

// Endpoint tests for the messages module.
//
// Case names mirror the Node specs they translate, with a `[go]` suffix:
//   - apps/api/test/contract.e2e.spec.ts:301-349  console send + list + detail
//   - apps/api/test/contract.e2e.spec.ts:1059-1204 message defect fixes
//   - apps/api/test/contract.e2e.spec.ts:1245-1340 clear-all scopes
//   - apps/api/test/contract.e2e.spec.ts:1552-1640 invalid ids/paging
//
// The HTTP layer is not exercised here: status codes and envelopes are pinned by
// the parity run (scripts/go-parity/cases/messages.txt) and by the handlers'
// direct envelope writes, which the contract parity compares byte for byte.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/realtime"
)

// rootActor is a root user with persistence allowed.
func rootActor(id int64, username string) Actor {
	return Actor{ID: id, Username: username, Role: "root", AllowSaveMessage: true}
}

// userActor is a regular user with persistence allowed.
func userActor(id int64, username string) Actor {
	return Actor{ID: id, Username: username, Role: "user", AllowSaveMessage: true}
}

// TestSendAndList translates "console send via none channel persists and lists
// with filters".
func TestSendAndList(t *testing.T) {
	fix := newFixture(t)
	ctx := context.Background()
	rootID := fix.insertUser(t, userSpec{username: "root", role: "root", allowSaveMessage: true})
	fix.insertChannel(t, channelSpec{ownerID: rootID, name: "e2e-none", channelType: channels.TypeNone, enabled: true})

	t.Run("console send via none channel persists and lists with filters [go]", func(t *testing.T) {
		outcome, err := fix.service.Send(ctx, rootActor(rootID, "root"), SendInput{
			Channel: "e2e-none",
			Title:   strPtr("e2e 构建完成"),
			Content: strPtr("# ok"),
		})
		if err != nil {
			t.Fatalf("Send: %v", err)
		}
		if outcome.Status != "success" {
			t.Fatalf("status = %q, want success", outcome.Status)
		}
		if len(outcome.UUID) != 32 {
			t.Fatalf("uuid = %q, want 32 hex chars", outcome.UUID)
		}
		if strings.Trim(outcome.UUID, "0123456789abcdef") != "" {
			t.Fatalf("uuid = %q, want lowercase hex", outcome.UUID)
		}

		// The send persisted exactly one row plus one delivery row.
		if got := fix.countMessages(t); got != 1 {
			t.Fatalf("message count = %d, want 1", got)
		}
		if got := fix.countDeliveries(t); got != 1 {
			t.Fatalf("delivery count = %d, want 1", got)
		}

		// keyword filter, default page size 20 (contract asserts it explicitly).
		result, err := fix.service.List(ctx, rootID, ListQuery{Keyword: strPtr("构建")})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(result.Items) != 1 {
			t.Fatalf("items = %d, want 1", len(result.Items))
		}
		if result.Page.PageSize != 20 {
			t.Errorf("page_size = %d, want 20", result.Page.PageSize)
		}
		if result.Page.Total != 1 || result.Page.TotalPages != 1 || result.Page.Page != 1 {
			t.Errorf("page = %+v, want {1 20 1 1}", result.Page)
		}
		item := result.Items[0]
		if item.ChannelName != "e2e-none" || item.ChannelType != channels.TypeNone {
			t.Errorf("channel = %q/%q", item.ChannelName, item.ChannelType)
		}
		if item.Status != "success" {
			t.Errorf("status = %q", item.Status)
		}
		if item.Title == nil || *item.Title != "e2e 构建完成" {
			t.Errorf("title = %v", item.Title)
		}
		if item.To == nil || *item.To != "e2e-none" {
			t.Errorf("to = %v, want the channel name", item.To)
		}
		if item.CreatedAt == "" || !strings.HasSuffix(item.CreatedAt, "Z") {
			t.Errorf("created_at = %q, want an ISO string", item.CreatedAt)
		}

		// detail carries the delivery rows.
		detail, err := fix.service.Detail(ctx, rootID, item.ID)
		if err != nil {
			t.Fatalf("Detail: %v", err)
		}
		if len(detail.Deliveries) != 1 {
			t.Fatalf("deliveries = %d, want 1", len(detail.Deliveries))
		}
		delivery := detail.Deliveries[0]
		if delivery.ChannelName != "e2e-none" || delivery.Status != "success" {
			t.Errorf("delivery = %+v", delivery)
		}
		if delivery.LatencyMS == nil {
			t.Errorf("latency_ms = nil, want a number after a real adapter call")
		}

		// The anonymous status endpoint answers uuid+status only.
		status, err := fix.service.StatusByUUID(ctx, outcome.UUID)
		if err != nil {
			t.Fatalf("StatusByUUID: %v", err)
		}
		if status.UUID != outcome.UUID || status.Status != "success" {
			t.Errorf("status = %+v", status)
		}
	})
}

// TestListPagination translates the pagination assertions of the contract spec
// plus the Q-06 invalid paging cases.
func TestListPagination(t *testing.T) {
	fix := newFixture(t)
	ctx := context.Background()
	ownerID := fix.insertUser(t, userSpec{username: "owner", allowSaveMessage: true})
	otherID := fix.insertUser(t, userSpec{username: "other", allowSaveMessage: true})

	// 25 rows, ids 1..25, for the ordering assertion.
	for i := 0; i < 25; i++ {
		fix.insertMessage(t, messageSpec{
			ownerID:     ownerID,
			uuid:        uuidOf(i),
			title:       strPtr("row"),
			channelName: "e2e-none",
			channelType: channels.TypeNone,
			createdAt:   testNow + int64(i),
		})
	}
	// One row belonging to someone else must never leak into the list.
	fix.insertMessage(t, messageSpec{
		ownerID:     otherID,
		uuid:        uuidOf(99),
		title:       strPtr("foreign"),
		channelName: "e2e-none",
		channelType: channels.TypeNone,
	})

	t.Run("list paginates id-descending with ceil total_pages [go]", func(t *testing.T) {
		page, pageSize := 2, 10
		result, err := fix.service.List(ctx, ownerID, ListQuery{Page: &page, PageSize: &pageSize})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if result.Page.Total != 25 || result.Page.TotalPages != 3 || result.Page.Page != 2 || result.Page.PageSize != 10 {
			t.Fatalf("page = %+v, want {2 10 25 3}", result.Page)
		}
		if len(result.Items) != 10 {
			t.Fatalf("items = %d, want 10", len(result.Items))
		}
		// id DESC: page 2 starts at id 15 and ends at id 6.
		if result.Items[0].ID != 15 || result.Items[9].ID != 6 {
			t.Fatalf("ids = %d..%d, want 15..6", result.Items[0].ID, result.Items[9].ID)
		}

		// Last, partial page.
		last := 3
		result, err = fix.service.List(ctx, ownerID, ListQuery{Page: &last, PageSize: &pageSize})
		if err != nil {
			t.Fatalf("List page 3: %v", err)
		}
		if len(result.Items) != 5 || result.Items[4].ID != 1 {
			t.Fatalf("page 3 = %d items ending at %d, want 5 ending at 1", len(result.Items), result.Items[4].ID)
		}

		// Out-of-range page: empty list, total unchanged (no 422).
		beyond := 4
		result, err = fix.service.List(ctx, ownerID, ListQuery{Page: &beyond, PageSize: &pageSize})
		if err != nil {
			t.Fatalf("List page 4: %v", err)
		}
		if len(result.Items) != 0 || result.Page.Total != 25 || result.Page.TotalPages != 3 {
			t.Fatalf("page 4 = %+v items=%d", result.Page, len(result.Items))
		}

		// An exact multiple still uses ceil (20/10 = 2, not 3).
		exactSize := 20
		result, err = fix.service.List(ctx, ownerID, ListQuery{PageSize: &exactSize})
		if err != nil {
			t.Fatalf("List page_size 20: %v", err)
		}
		if result.Page.TotalPages != 2 {
			t.Errorf("total_pages = %d, want 2", result.Page.TotalPages)
		}

		// No rows at all -> total 0 and total_pages 0 (Node: Math.ceil(0/20) = 0).
		emptyOwner := fix.insertUser(t, userSpec{username: "empty", allowSaveMessage: true})
		empty, err := fix.service.List(ctx, emptyOwner, ListQuery{})
		if err != nil {
			t.Fatalf("List for empty owner: %v", err)
		}
		if len(empty.Items) != 0 || empty.Page.Total != 0 || empty.Page.TotalPages != 0 {
			t.Errorf("empty = %+v items=%d, want zero page", empty.Page, len(empty.Items))
		}
	})

	t.Run("list filters by keyword/status/channel/since/until [go]", func(t *testing.T) {
		// A dedicated owner keeps the numbers independent of the 25 rows above.
		filterOwner := fix.insertUser(t, userSpec{username: "filter", allowSaveMessage: true})
		early := fix.insertMessage(t, messageSpec{
			ownerID: filterOwner, uuid: uuidOf(200), title: strPtr("构建 早"),
			channelName: "chan-a", channelType: channels.TypeNone, status: "success", createdAt: testNow,
		})
		fix.insertMessage(t, messageSpec{
			ownerID: filterOwner, uuid: uuidOf(201), title: strPtr("late"),
			channelName: "chan-b", channelType: channels.TypeNone, status: "failed", createdAt: testNow + 1000,
		})

		keyword, err := fix.service.List(ctx, filterOwner, ListQuery{Keyword: strPtr("构建")})
		if err != nil {
			t.Fatalf("keyword: %v", err)
		}
		if len(keyword.Items) != 1 || keyword.Items[0].ID != early {
			t.Errorf("keyword items = %+v, want only id %d", keyword.Items, early)
		}

		status, err := fix.service.List(ctx, filterOwner, ListQuery{Status: strPtr("failed")})
		if err != nil {
			t.Fatalf("status: %v", err)
		}
		if len(status.Items) != 1 || status.Items[0].UUID != uuidOf(201) {
			t.Errorf("status filter items = %+v", status.Items)
		}

		channel, err := fix.service.List(ctx, filterOwner, ListQuery{Channel: strPtr("chan-a")})
		if err != nil {
			t.Fatalf("channel: %v", err)
		}
		if len(channel.Items) != 1 || channel.Items[0].UUID != uuidOf(200) {
			t.Errorf("channel filter items = %+v", channel.Items)
		}

		// Unknown filter values are passthrough -> empty page, not a 422.
		unknown, err := fix.service.List(ctx, filterOwner, ListQuery{Status: strPtr("nope")})
		if err != nil {
			t.Fatalf("unknown status: %v", err)
		}
		if len(unknown.Items) != 0 {
			t.Errorf("unknown status items = %d, want 0", len(unknown.Items))
		}

		mid := time.UnixMilli(testNow + 500)
		since, err := fix.service.List(ctx, filterOwner, ListQuery{Since: &mid})
		if err != nil {
			t.Fatalf("since: %v", err)
		}
		if len(since.Items) != 1 || since.Items[0].UUID != uuidOf(201) {
			t.Errorf("since items = %+v", since.Items)
		}
		until, err := fix.service.List(ctx, filterOwner, ListQuery{Until: &mid})
		if err != nil {
			t.Fatalf("until: %v", err)
		}
		if len(until.Items) != 1 || until.Items[0].UUID != uuidOf(200) {
			t.Errorf("until items = %+v", until.Items)
		}
	})

	t.Run("invalid paging params are 422 VALIDATION_FAILED [go]", func(t *testing.T) {
		cases := []struct {
			name     string
			page     *int
			pageSize *int
			message  string
		}{
			{"page 0", intPtrNarrow(0), nil, "参数校验失败：page 必须是大于 0 的整数"},
			{"page negative", intPtrNarrow(-5), nil, "参数校验失败：page 必须是大于 0 的整数"},
			{"page_size 0", nil, intPtrNarrow(0), "参数校验失败：page_size 必须是 1 到 100 之间的整数"},
			{"page_size 101", nil, intPtrNarrow(101), "参数校验失败：page_size 必须是 1 到 100 之间的整数"},
			{"page_size negative", nil, intPtrNarrow(-1), "参数校验失败：page_size 必须是 1 到 100 之间的整数"},
		}
		for _, testCase := range cases {
			t.Run(testCase.name, func(t *testing.T) {
				_, err := fix.service.List(ctx, ownerID, ListQuery{Page: testCase.page, PageSize: testCase.pageSize})
				mustError(t, err, CodeValidationFailed, testCase.message, 422)
			})
		}

		// page_size > 100 must be rejected, not clamped.
		hundredOne := 101
		if _, err := fix.service.List(ctx, ownerID, ListQuery{PageSize: &hundredOne}); err == nil {
			t.Fatal("page_size=101 must be rejected")
		}

		// Boundaries pass: 1 and 100.
		one, hundred := 1, 100
		if _, err := fix.service.List(ctx, ownerID, ListQuery{Page: &one, PageSize: &one}); err != nil {
			t.Errorf("page_size=1 rejected: %v", err)
		}
		if _, err := fix.service.List(ctx, ownerID, ListQuery{Page: &one, PageSize: &hundred}); err != nil {
			t.Errorf("page_size=100 rejected: %v", err)
		}
	})
}

// TestDetailAndPublic translates "anonymous GET /api/messages/{uuid} returns the
// body without private fields" plus the ownership rules of detail().
func TestDetailAndPublic(t *testing.T) {
	fix := newFixture(t)
	ctx := context.Background()
	ownerID := fix.insertUser(t, userSpec{username: "owner", allowSaveMessage: true})
	otherID := fix.insertUser(t, userSpec{username: "other", allowSaveMessage: true, role: "root"})
	channelID := fix.insertChannel(t, channelSpec{ownerID: ownerID, name: "邮箱", channelType: channels.TypeEmail, enabled: true})

	messageID := fix.insertMessage(t, messageSpec{
		ownerID: ownerID, uuid: "0123456789abcdef0123456789abcdef",
		title: strPtr("公开正文标题"), content: strPtr("# 公开内容 <script>alert(1)</script>"),
		url: strPtr("https://example.com/e2e"), channelName: "邮箱", channelType: channels.TypeEmail,
		to: strPtr("someone@example.com"), renderMode: channels.RenderRaw, status: "success",
		channelID: intPtr(channelID), createdAt: testNow,
	})
	// Two delivery rows; the view must keep them in id ascending order.
	first := fix.insertDelivery(t, deliverySpec{
		messageID: messageID, channelID: intPtr(channelID), channelName: "邮箱",
		status: "success", latencyMS: intPtr(7),
	})
	second := fix.insertDelivery(t, deliverySpec{
		messageID: messageID, channelID: intPtr(channelID), channelName: "邮箱",
		status: "failed", latencyMS: intPtr(12), failure: strPtr("boom"),
	})

	t.Run("detail requires ownership and includes deliveries ascending [go]", func(t *testing.T) {
		detail, err := fix.service.Detail(ctx, ownerID, messageID)
		if err != nil {
			t.Fatalf("Detail: %v", err)
		}
		if detail.UUID != "0123456789abcdef0123456789abcdef" {
			t.Errorf("uuid = %q", detail.UUID)
		}
		if detail.RenderMode != channels.RenderRaw || detail.Status != "success" {
			t.Errorf("render_mode/status = %q/%q", detail.RenderMode, detail.Status)
		}
		if detail.Title == nil || *detail.Title != "公开正文标题" {
			t.Errorf("title = %v", detail.Title)
		}
		if detail.To == nil || *detail.To != "someone@example.com" {
			t.Errorf("to = %v", detail.To)
		}
		if detail.CreatedAt != isoTimestamp(testNow) {
			t.Errorf("created_at = %q, want %q", detail.CreatedAt, isoTimestamp(testNow))
		}
		if len(detail.Deliveries) != 2 || detail.Deliveries[0].ID != first || detail.Deliveries[1].ID != second {
			t.Fatalf("deliveries = %+v, want ids %d then %d", detail.Deliveries, first, second)
		}
		if detail.Deliveries[0].LatencyMS == nil || *detail.Deliveries[0].LatencyMS != 7 {
			t.Errorf("latency_ms = %v, want 7", detail.Deliveries[0].LatencyMS)
		}
		if detail.Deliveries[0].Error != nil {
			t.Errorf("error = %v, want nil on the successful row", detail.Deliveries[0].Error)
		}
		if detail.Deliveries[1].Error == nil || *detail.Deliveries[1].Error != "boom" {
			t.Errorf("error = %v, want boom", detail.Deliveries[1].Error)
		}

		// Foreign message: 404, even for root (stage-3 card's 403 claim is stale).
		_, err = fix.service.Detail(ctx, otherID, messageID)
		mustError(t, err, CodeNotFound, "消息不存在", 404)

		// Missing id: same 404.
		_, err = fix.service.Detail(ctx, ownerID, 999999)
		mustError(t, err, CodeNotFound, "消息不存在", 404)
	})

	t.Run("anonymous public view drops private fields [go]", func(t *testing.T) {
		public, err := fix.service.PublicByUUID(ctx, "0123456789abcdef0123456789abcdef")
		if err != nil {
			t.Fatalf("PublicByUUID: %v", err)
		}
		if public.UUID != "0123456789abcdef0123456789abcdef" || public.Status != "success" {
			t.Errorf("public = %+v", public)
		}
		if public.RenderMode != channels.RenderRaw {
			t.Errorf("render_mode = %q, want raw", public.RenderMode)
		}
		if public.CreatedAt != isoTimestamp(testNow) {
			t.Errorf("created_at = %q", public.CreatedAt)
		}
		// The content is returned raw; sanitising is the client's job.
		if public.Content == nil || *public.Content != "# 公开内容 <script>alert(1)</script>" {
			t.Errorf("content = %v", public.Content)
		}

		encoded, err := json.Marshal(public)
		if err != nil {
			t.Fatalf("marshal public: %v", err)
		}
		var body map[string]any
		if err := json.Unmarshal(encoded, &body); err != nil {
			t.Fatalf("unmarshal public: %v", err)
		}
		for _, forbidden := range []string{"id", "owner_id", "ownerId", "channel_name", "channel_type", "to", "deliveries"} {
			if _, present := body[forbidden]; present {
				t.Errorf("public body leaked %q: %s", forbidden, encoded)
			}
		}
		for _, required := range []string{"uuid", "title", "content", "url", "status", "render_mode", "created_at"} {
			if _, present := body[required]; !present {
				t.Errorf("public body missing %q: %s", required, encoded)
			}
		}

		// Unknown uuid: 404 NOT_FOUND.
		_, err = fix.service.PublicByUUID(ctx, strings.Repeat("0", 32))
		mustError(t, err, CodeNotFound, "消息不存在", 404)
	})

	t.Run("FR-038 only the public body follows the render setting", func(t *testing.T) {
		const uuid = "0123456789abcdef0123456789abcdef"
		for _, value := range []string{"false", "", "true"} {
			if err := fix.queries.UpsertOption(ctx, db.UpsertOptionParams{Key: "MessageRenderEnabled", Value: value}); err != nil {
				t.Fatal(err)
			}
			body, err := fix.service.PublicByUUID(ctx, uuid)
			if value == "true" {
				if err != nil || body.UUID != uuid {
					t.Fatalf("reopened public body: %v", err)
				}
			} else {
				mustError(t, err, CodeNotFound, "消息不存在", 404)
			}
			if detail, err := fix.service.Detail(ctx, ownerID, messageID); err != nil || detail.UUID != uuid {
				t.Fatalf("owner detail: %v", err)
			}
			if status, err := fix.service.StatusByUUID(ctx, uuid); err != nil || status.Status != "success" {
				t.Fatalf("status: %v", err)
			}
		}
	})

	t.Run("message status by uuid is public [go]", func(t *testing.T) {
		status, err := fix.service.StatusByUUID(ctx, "0123456789abcdef0123456789abcdef")
		if err != nil {
			t.Fatalf("StatusByUUID: %v", err)
		}
		if status.UUID != "0123456789abcdef0123456789abcdef" || status.Status != "success" {
			t.Errorf("status = %+v", status)
		}
		_, err = fix.service.StatusByUUID(ctx, strings.Repeat("f", 32))
		mustError(t, err, CodeNotFound, "消息不存在", 404)
	})
}

// TestSendValidation translates the Zod validation surface of POST /api/messages.
func TestSendValidation(t *testing.T) {
	fix := newFixture(t)
	ctx := context.Background()
	rootID := fix.insertUser(t, userSpec{username: "root", role: "root", allowSaveMessage: true})
	fix.insertChannel(t, channelSpec{ownerID: rootID, name: "e2e-none", channelType: channels.TypeNone, enabled: true})

	t.Run("send validation mirrors the Zod schema [go]", func(t *testing.T) {
		longURL := "not-a-url"
		cases := []struct {
			name    string
			input   SendInput
			message string
		}{
			{
				name:    "empty channel",
				input:   SendInput{Channel: ""},
				message: "参数校验失败：channel String must contain at least 1 character(s)",
			},
			{
				name:    "channel too long",
				input:   SendInput{Channel: strings.Repeat("a", 21)},
				message: "参数校验失败：channel String must contain at most 20 character(s)",
			},
			{
				name:    "title too long",
				input:   SendInput{Channel: "e2e-none", Title: strPtr(strings.Repeat("t", 513))},
				message: "参数校验失败：title String must contain at most 512 character(s)",
			},
			{
				name:    "invalid url",
				input:   SendInput{Channel: "e2e-none", URL: &longURL},
				message: "参数校验失败：url Invalid url",
			},
			{
				name:    "to too long",
				input:   SendInput{Channel: "e2e-none", To: strPtr(strings.Repeat("x", 257))},
				message: "参数校验失败：to String must contain at most 256 character(s)",
			},
			{
				name:    "invalid render_mode",
				input:   SendInput{Channel: "e2e-none", RenderMode: strPtr("html")},
				message: "参数校验失败：render_mode Invalid enum value. Expected 'markdown' | 'code' | 'raw', received 'html'",
			},
		}
		for _, testCase := range cases {
			t.Run(testCase.name, func(t *testing.T) {
				_, err := fix.service.Send(ctx, rootActor(rootID, "root"), testCase.input)
				mustError(t, err, CodeValidationFailed, testCase.message, 422)
			})
		}

		// The Zod pipe publishes a per-field details array; the envelope carries
		// it verbatim (apps/api/src/common/zod.pipe.ts), which is why the
		// schema errors must expose FieldIssue entries and the hand-written
		// validation errors must not.
		_, err := fix.service.Send(ctx, rootActor(rootID, "root"), SendInput{Channel: "e2e-none", RenderMode: strPtr("html")})
		business, ok := AsError(err)
		if !ok {
			t.Fatalf("expected a business error, got %v", err)
		}
		if len(business.Details) != 1 || business.Details[0].Field != "render_mode" ||
			business.Details[0].Message != "Invalid enum value. Expected 'markdown' | 'code' | 'raw', received 'html'" {
			t.Fatalf("details = %+v, want one render_mode entry", business.Details)
		}
		// Multi-issue bodies keep schema order in both the message and details.
		_, err = fix.service.Send(ctx, rootActor(rootID, "root"), SendInput{
			Channel: strings.Repeat("a", 21),
			URL:     strPtr("nope"),
		})
		business, ok = AsError(err)
		if !ok || len(business.Details) != 2 || business.Details[0].Field != "channel" || business.Details[1].Field != "url" {
			t.Fatalf("details = %+v, want channel then url", business.Details)
		}
		if business.Message != "参数校验失败：channel String must contain at most 20 character(s)；url Invalid url" {
			t.Fatalf("message = %q", business.Message)
		}
		// A non-schema validation error carries no details (Node's plain ApiError).
		_, err = fix.service.List(ctx, rootID, ListQuery{PageSize: intPtrNarrow(101)})
		business, ok = AsError(err)
		if !ok || business.Details != nil {
			t.Fatalf("page_size details = %+v, want none", business)
		}

		// Boundary values pass and persist.
		outcome, err := fix.service.Send(ctx, rootActor(rootID, "root"), SendInput{
			Channel: "e2e-none",
			Title:   strPtr(strings.Repeat("t", 512)),
			To:      strPtr("e2e-none"),
		})
		if err != nil {
			t.Fatalf("boundary send: %v", err)
		}
		if outcome.Status != "success" {
			t.Errorf("boundary status = %q", outcome.Status)
		}

		// Unknown channel is CHANNEL_NOT_FOUND from the shared resolveTargets.
		_, err = fix.service.Send(ctx, rootActor(rootID, "root"), SendInput{Channel: "nope"})
		mustError(t, err, "CHANNEL_NOT_FOUND", "无效的渠道名称：nope", 404)
	})

	t.Run("legacy channel type custom resolves then fails at the adapter layer [go]", func(t *testing.T) {
		// Task T3.3 acceptance mentions the historical channel types custom and
		// webhook. Neither Node's registry (apps/api/src/channels/registry.ts) nor
		// Go's DefaultRegistry has a "custom" adapter any more, so such a channel
		// must still be RESOLVED by name (no CHANNEL_NOT_FOUND) and then fail in
		// the delivery core with Node's verbatim text, returning status "failed".
		fix.insertChannel(t, channelSpec{ownerID: rootID, name: "e2e-custom", channelType: "custom", enabled: true})
		outcome, err := fix.service.Send(ctx, rootActor(rootID, "root"), SendInput{
			Channel: "e2e-custom",
			Title:   strPtr("历史类型"),
		})
		if err != nil {
			t.Fatalf("custom channel send: %v", err)
		}
		if outcome.Status != "failed" {
			t.Errorf("status = %q, want failed", outcome.Status)
		}
		if outcome.Message != "不支持的通道类型：custom" {
			t.Errorf("message = %q, want 不支持的通道类型：custom", outcome.Message)
		}
	})

	t.Run("async without persistence permission is 422 ASYNC_NOT_ALLOWED [go]", func(t *testing.T) {
		// allowSaveMessage=false + MessagePersistenceEnabled default true ->
		// CanPersist false, so async is refused exactly like Node.
		noPersistID := fix.insertUser(t, userSpec{username: "nopersist", allowSaveMessage: false})
		fix.insertChannel(t, channelSpec{ownerID: noPersistID, name: "np-none", channelType: channels.TypeNone, enabled: true})
		async := true
		_, err := fix.service.Send(ctx, Actor{ID: noPersistID, Username: "nopersist"}, SendInput{
			Channel: "np-none",
			Title:   strPtr("async"),
			Async:   &async,
		})
		mustError(t, err, "ASYNC_NOT_ALLOWED", "异步发送消息需要用户具备消息持久化的权限", 422)
	})
}

// TestUpdateGuards translates "PATCH /api/messages/{id} edits failed messages
// but rejects delivered ones".
func TestUpdateGuards(t *testing.T) {
	fix := newFixture(t)
	ctx := context.Background()
	ownerID := fix.insertUser(t, userSpec{username: "owner", allowSaveMessage: true})
	otherID := fix.insertUser(t, userSpec{username: "other", allowSaveMessage: true})

	pendingID := fix.insertMessage(t, messageSpec{
		ownerID: ownerID, uuid: uuidOf(1), title: strPtr("待投递"),
		channelName: "e2e-none", channelType: channels.TypeNone, status: "pending",
	})
	failedID := fix.insertMessage(t, messageSpec{
		ownerID: ownerID, uuid: uuidOf(2), title: strPtr("会失败的消息"),
		channelName: "e2e-fail", channelType: "bark", status: "failed",
	})
	successID := fix.insertMessage(t, messageSpec{
		ownerID: ownerID, uuid: uuidOf(3), title: strPtr("成功的消息"),
		channelName: "e2e-none", channelType: channels.TypeNone, status: "success",
	})
	foreignID := fix.insertMessage(t, messageSpec{
		ownerID: otherID, uuid: uuidOf(4), title: strPtr("别人的消息"),
		channelName: "e2e-none", channelType: channels.TypeNone, status: "pending",
	})

	t.Run("PATCH edits failed messages but rejects delivered ones [go]", func(t *testing.T) {
		detail, err := fix.service.Update(ctx, ownerID, failedID, UpdateInput{
			Title:      strPtr("编辑后的标题"),
			Content:    strPtr("# 编辑后内容"),
			RenderMode: strPtr("raw"),
		})
		if err != nil {
			t.Fatalf("Update failed message: %v", err)
		}
		if detail.Title == nil || *detail.Title != "编辑后的标题" {
			t.Errorf("title = %v", detail.Title)
		}
		if detail.Content == nil || *detail.Content != "# 编辑后内容" {
			t.Errorf("content = %v", detail.Content)
		}
		if detail.RenderMode != channels.RenderRaw {
			t.Errorf("render_mode = %q, want raw", detail.RenderMode)
		}
		if detail.Status != "failed" {
			t.Errorf("status = %q, want failed (update never changes it)", detail.Status)
		}

		// Pending messages are editable too.
		if _, err := fix.service.Update(ctx, ownerID, pendingID, UpdateInput{Title: strPtr("新标题")}); err != nil {
			t.Fatalf("Update pending message: %v", err)
		}

		// A delivered message must not be edited; resend instead.
		_, err = fix.service.Update(ctx, ownerID, successID, UpdateInput{Title: strPtr("不应生效")})
		mustError(t, err, CodeValidationFailed, "仅待投递或投递失败的消息可编辑，已投递的消息请使用重发", 422)

		// Missing and foreign ids are both 404.
		_, err = fix.service.Update(ctx, ownerID, 999999, UpdateInput{Title: strPtr("x")})
		mustError(t, err, CodeNotFound, "消息不存在", 404)
		_, err = fix.service.Update(ctx, ownerID, foreignID, UpdateInput{Title: strPtr("别人的消息")})
		mustError(t, err, CodeNotFound, "消息不存在", 404)

		// Validation runs before the lookup (Nest pipes precede the handler).
		_, err = fix.service.Update(ctx, ownerID, 999999, UpdateInput{Title: strPtr(strings.Repeat("t", 513))})
		mustError(t, err, CodeValidationFailed, "参数校验失败：title String must contain at most 512 character(s)", 422)

		// URLs and render modes are validated on update as well.
		badURL := "nope"
		_, err = fix.service.Update(ctx, ownerID, pendingID, UpdateInput{URL: &badURL})
		mustError(t, err, CodeValidationFailed, "参数校验失败：url Invalid url", 422)
		_, err = fix.service.Update(ctx, ownerID, pendingID, UpdateInput{RenderMode: strPtr("html")})
		mustError(t, err, CodeValidationFailed,
			"参数校验失败：render_mode Invalid enum value. Expected 'markdown' | 'code' | 'raw', received 'html'", 422)

		// An empty body is a no-op that still returns the detail.
		detail, err = fix.service.Update(ctx, ownerID, pendingID, UpdateInput{})
		if err != nil || detail.Title == nil || *detail.Title != "新标题" {
			t.Fatalf("empty update = %+v, err = %v", detail, err)
		}
	})
}

// TestDelete translates the delete contract: ownership then a cascade delete.
func TestDelete(t *testing.T) {
	fix := newFixture(t)
	ctx := context.Background()
	ownerID := fix.insertUser(t, userSpec{username: "owner", allowSaveMessage: true})
	otherID := fix.insertUser(t, userSpec{username: "other", allowSaveMessage: true})
	channelID := fix.insertChannel(t, channelSpec{ownerID: ownerID, name: "e2e-none", channelType: channels.TypeNone, enabled: true})

	messageID := fix.insertMessage(t, messageSpec{
		ownerID: ownerID, uuid: uuidOf(1), title: strPtr("删除我"),
		channelName: "e2e-none", channelType: channels.TypeNone, status: "success", channelID: intPtr(channelID),
	})
	otherMessageID := fix.insertMessage(t, messageSpec{
		ownerID: otherID, uuid: uuidOf(2), title: strPtr("别人的"),
		channelName: "e2e-none", channelType: channels.TypeNone, status: "success",
	})
	fix.insertDelivery(t, deliverySpec{messageID: messageID, channelID: intPtr(channelID), channelName: "e2e-none", status: "success"})
	fix.insertDelivery(t, deliverySpec{messageID: messageID, channelID: intPtr(channelID), channelName: "e2e-none", status: "failed"})

	t.Run("delete removes the message and cascades deliveries [go]", func(t *testing.T) {
		if err := fix.service.Remove(ctx, ownerID, messageID); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		if got := fix.countMessages(t); got != 1 {
			t.Errorf("message count = %d, want 1 (only the other owner's row)", got)
		}
		if got := fix.countDeliveries(t); got != 0 {
			t.Errorf("delivery count = %d, want 0 (FK cascade)", got)
		}
		// The deleted message is gone from detail too.
		_, err := fix.service.Detail(ctx, ownerID, messageID)
		mustError(t, err, CodeNotFound, "消息不存在", 404)

		// Foreign and missing ids both 404 and delete nothing.
		if err := fix.service.Remove(ctx, ownerID, otherMessageID); err == nil {
			t.Fatal("foreign delete must fail")
		} else {
			mustError(t, err, CodeNotFound, "消息不存在", 404)
		}
		if err := fix.service.Remove(ctx, ownerID, 999999); err == nil {
			t.Fatal("missing delete must fail")
		} else {
			mustError(t, err, CodeNotFound, "消息不存在", 404)
		}
		if got := fix.countMessages(t); got != 1 {
			t.Errorf("message count after rejected deletes = %d, want 1", got)
		}
	})
}

// TestClearAllScopes translates the "message clear-all scopes" spec.
func TestClearAllScopes(t *testing.T) {
	fix := newFixture(t)
	ctx := context.Background()
	rootID := fix.insertUser(t, userSpec{username: "root", role: "root", allowSaveMessage: true})
	userID := fix.insertUser(t, userSpec{username: "e2euser", allowSaveMessage: true})
	channelID := fix.insertChannel(t, channelSpec{ownerID: rootID, name: "e2e-none", channelType: channels.TypeNone, enabled: true})

	// One message + delivery per owner.
	for _, spec := range []messageSpec{
		{ownerID: rootID, uuid: uuidOf(1), title: strPtr("root 消息"), channelName: "e2e-none", channelType: channels.TypeNone, status: "success", channelID: intPtr(channelID)},
		{ownerID: userID, uuid: uuidOf(2), title: strPtr("user 消息"), channelName: "e2e-none", channelType: channels.TypeNone, status: "success", channelID: intPtr(channelID)},
	} {
		messageID := fix.insertMessage(t, spec)
		fix.insertDelivery(t, deliverySpec{messageID: messageID, channelID: intPtr(channelID), channelName: "e2e-none", status: "success"})
	}

	t.Run("clear-all default scope=own only deletes own messages [go]", func(t *testing.T) {
		message, err := fix.service.RemoveAll(ctx, rootActor(rootID, "root"), nil)
		if err != nil {
			t.Fatalf("RemoveAll: %v", err)
		}
		if message != "已清空全部消息" {
			t.Errorf("message = %q, want 已清空全部消息", message)
		}
		if got := fix.countMessages(t); got != 1 {
			t.Errorf("message count = %d, want 1 (only e2euser's row)", got)
		}
		list, err := fix.service.List(ctx, rootID, ListQuery{})
		if err != nil {
			t.Fatalf("List root: %v", err)
		}
		if list.Page.Total != 0 || len(list.Items) != 0 {
			t.Errorf("root page = %+v", list.Page)
		}
		other, err := fix.service.List(ctx, userID, ListQuery{})
		if err != nil {
			t.Fatalf("List user: %v", err)
		}
		if other.Page.Total != 1 {
			t.Errorf("user total = %d, want 1", other.Page.Total)
		}
	})

	t.Run("regular user scope=all is rejected with 403 FORBIDDEN [go]", func(t *testing.T) {
		all := "all"
		_, err := fix.service.RemoveAll(ctx, userActor(userID, "e2euser"), &all)
		mustError(t, err, CodeForbidden, "仅超级管理员可清空全部用户的消息", 403)
		if got := fix.countMessages(t); got != 1 {
			t.Errorf("message count = %d, want 1 (nothing wiped)", got)
		}
	})

	t.Run("invalid scope returns 422 VALIDATION_FAILED [go]", func(t *testing.T) {
		bogus := "bogus"
		_, err := fix.service.RemoveAll(ctx, rootActor(rootID, "root"), &bogus)
		mustError(t, err, CodeValidationFailed, "scope 仅支持 own 或 all", 422)
	})

	t.Run("root scope=all deletes every user's messages and cascades deliveries [go]", func(t *testing.T) {
		all := "all"
		message, err := fix.service.RemoveAll(ctx, rootActor(rootID, "root"), &all)
		if err != nil {
			t.Fatalf("RemoveAll all: %v", err)
		}
		if message != "已清空全部用户的消息" {
			t.Errorf("message = %q, want 已清空全部用户的消息", message)
		}
		if got := fix.countMessages(t); got != 0 {
			t.Errorf("message count = %d, want 0", got)
		}
		if got := fix.countDeliveries(t); got != 0 {
			t.Errorf("delivery count = %d, want 0 (FK cascade)", got)
		}
	})
}

// TestResend translates the resend half of the console-send spec: a NEW row.
func TestResend(t *testing.T) {
	fix := newFixture(t)
	ctx := context.Background()
	ownerID := fix.insertUser(t, userSpec{username: "owner", allowSaveMessage: true})
	otherID := fix.insertUser(t, userSpec{username: "other", allowSaveMessage: true})
	channelID := fix.insertChannel(t, channelSpec{ownerID: ownerID, name: "e2e-none", channelType: channels.TypeNone, enabled: true})

	originalID := fix.insertMessage(t, messageSpec{
		ownerID: ownerID, uuid: uuidOf(1), title: strPtr("原消息"), description: strPtr("描述"),
		content: strPtr("# 内容"), url: strPtr("https://example.com/x"),
		channelName: "e2e-none", channelType: channels.TypeNone, renderMode: channels.RenderRaw,
		status: "success", channelID: intPtr(channelID),
	})
	foreignID := fix.insertMessage(t, messageSpec{
		ownerID: otherID, uuid: uuidOf(2), title: strPtr("别人的"),
		channelName: "e2e-none", channelType: channels.TypeNone, status: "failed",
	})

	t.Run("resend creates a new message row with a new uuid [go]", func(t *testing.T) {
		outcome, err := fix.service.Resend(ctx, ownerID, originalID)
		if err != nil {
			t.Fatalf("Resend: %v", err)
		}
		if outcome.Status != "success" {
			t.Errorf("status = %q, want success", outcome.Status)
		}
		if outcome.UUID == uuidOf(1) {
			t.Errorf("uuid = %q, want a new uuid", outcome.UUID)
		}
		if got := fix.countMessages(t); got != 3 {
			t.Fatalf("message count = %d, want 3", got)
		}

		list, err := fix.service.List(ctx, ownerID, ListQuery{})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(list.Items) != 2 {
			t.Fatalf("owner items = %d, want 2 (original + resend)", len(list.Items))
		}
		// id DESC: the resend is newest.
		copied := list.Items[0]
		if copied.UUID != outcome.UUID {
			t.Errorf("newest uuid = %q, want %q", copied.UUID, outcome.UUID)
		}
		if copied.Title == nil || *copied.Title != "原消息" {
			t.Errorf("title = %v, want 原消息", copied.Title)
		}
		if copied.Status != "success" {
			t.Errorf("status = %q", copied.Status)
		}
		detail, err := fix.service.Detail(ctx, ownerID, copied.ID)
		if err != nil {
			t.Fatalf("Detail resend: %v", err)
		}
		if detail.Description == nil || *detail.Description != "描述" {
			t.Errorf("description = %v", detail.Description)
		}
		if detail.Content == nil || *detail.Content != "# 内容" {
			t.Errorf("content = %v", detail.Content)
		}
		if detail.URL == nil || *detail.URL != "https://example.com/x" {
			t.Errorf("url = %v", detail.URL)
		}
		if detail.RenderMode != channels.RenderRaw {
			t.Errorf("render_mode = %q, want raw", detail.RenderMode)
		}
		if len(detail.Deliveries) != 1 || detail.Deliveries[0].ChannelName != "e2e-none" {
			t.Errorf("deliveries = %+v", detail.Deliveries)
		}

		// The original row is untouched.
		original := fix.messageRow(t, originalID)
		if original.Uuid != uuidOf(1) || original.Status != "success" {
			t.Errorf("original = %+v", original)
		}

		// Foreign and missing ids are 404.
		_, err = fix.service.Resend(ctx, ownerID, foreignID)
		mustError(t, err, CodeNotFound, "消息不存在", 404)
		_, err = fix.service.Resend(ctx, ownerID, 999999)
		mustError(t, err, CodeNotFound, "消息不存在", 404)
	})
}

// TestRetry translates the retry semantics of retryMessageDeliveries: failed
// rows re-run IN PLACE, no new message row, uuid never changes.
func TestRetry(t *testing.T) {
	fix := newFixture(t, &stubAdapter{channelType: "bark", result: successResult()},
		&stubAdapter{channelType: channels.TypeEmail, result: successResult()})
	ctx := context.Background()
	ownerID := fix.insertUser(t, userSpec{username: "owner", allowSaveMessage: true})
	otherID := fix.insertUser(t, userSpec{username: "other", allowSaveMessage: true})
	barkID := fix.insertChannel(t, channelSpec{ownerID: ownerID, name: "e2e-fail", channelType: "bark", enabled: true})
	groupID := fix.insertChannel(t, channelSpec{ownerID: ownerID, name: "e2e-group", channelType: channels.TypeGroup, enabled: true})

	t.Run("retry re-runs failed deliveries in place [go]", func(t *testing.T) {
		messageID := fix.insertMessage(t, messageSpec{
			ownerID: ownerID, uuid: uuidOf(1), title: strPtr("会失败的消息"),
			channelName: "e2e-fail", channelType: "bark", status: "failed",
			channelID: intPtr(barkID), createdAt: testNow,
		})
		deliveryID := fix.insertDelivery(t, deliverySpec{
			messageID: messageID, channelID: intPtr(barkID), channelName: "e2e-fail",
			status: "failed", latencyMS: intPtr(3), failure: strPtr("boom"), createdAt: testNow,
		})

		detail, err := fix.service.Retry(ctx, ownerID, messageID)
		if err != nil {
			t.Fatalf("Retry: %v", err)
		}
		if detail.UUID != uuidOf(1) {
			t.Errorf("uuid = %q, want unchanged %q", detail.UUID, uuidOf(1))
		}
		if detail.Status != "success" {
			t.Errorf("status = %q, want success", detail.Status)
		}
		if got := fix.countMessages(t); got != 1 {
			t.Errorf("message count = %d, want 1 (retry never inserts)", got)
		}
		row := fix.deliveryRow(t, deliveryID)
		if row.Status != "success" {
			t.Errorf("delivery status = %q, want success", row.Status)
		}
		if !row.LatencyMs.Valid {
			t.Errorf("latency_ms not written")
		}
		if row.Error.Valid {
			t.Errorf("error = %q, want NULL after success", row.Error.String)
		}
		if len(detail.Deliveries) != 1 || detail.Deliveries[0].ID != deliveryID {
			t.Errorf("deliveries = %+v, want the same row id", detail.Deliveries)
		}
		if detail.Deliveries[0].Error != nil {
			t.Errorf("view error = %v, want nil", detail.Deliveries[0].Error)
		}
		// One delivery.updated event was broadcast for the retried row.
		events := fix.events.of(realtime.EventDeliveryUpdated)
		if len(events) != 1 {
			t.Fatalf("delivery.updated events = %d, want 1", len(events))
		}
		view, ok := events[0].(realtime.DeliveryView)
		if !ok {
			t.Fatalf("event payload = %T, want realtime.DeliveryView", events[0])
		}
		if view.ID != deliveryID || view.Status != "success" || view.MessageID == nil || *view.MessageID != messageID {
			t.Errorf("event view = %+v", view)
		}
	})

	t.Run("retry keeps partial when a row is not successful [go]", func(t *testing.T) {
		messageID := fix.insertMessage(t, messageSpec{
			ownerID: ownerID, uuid: uuidOf(2), title: strPtr("部分成功"),
			channelName: "e2e-fail", channelType: "bark", status: "partial", createdAt: testNow,
		})
		fix.insertDelivery(t, deliverySpec{messageID: messageID, channelID: intPtr(barkID), channelName: "e2e-fail", status: "success", latencyMS: intPtr(1)})
		fix.insertDelivery(t, deliverySpec{messageID: messageID, channelID: intPtr(barkID), channelName: "e2e-fail", status: "failed", latencyMS: intPtr(2), failure: strPtr("boom")})
		fix.insertDelivery(t, deliverySpec{messageID: messageID, channelID: intPtr(barkID), channelName: "e2e-fail", status: "pending"})

		detail, err := fix.service.Retry(ctx, ownerID, messageID)
		if err != nil {
			t.Fatalf("Retry: %v", err)
		}
		if detail.Status != "partial" {
			t.Errorf("status = %q, want partial (2 success + 1 pending)", detail.Status)
		}
	})

	t.Run("retry with no failed rows returns 422 [go]", func(t *testing.T) {
		messageID := fix.insertMessage(t, messageSpec{
			ownerID: ownerID, uuid: uuidOf(3), title: strPtr("都已成功"),
			channelName: "e2e-fail", channelType: "bark", status: "success",
		})
		fix.insertDelivery(t, deliverySpec{messageID: messageID, channelID: intPtr(barkID), channelName: "e2e-fail", status: "success", latencyMS: intPtr(1)})
		_, err := fix.service.Retry(ctx, ownerID, messageID)
		mustError(t, err, CodeValidationFailed, "没有可重试的失败投递项", 422)

		// Missing and foreign messages are 404 before that check.
		_, err = fix.service.Retry(ctx, ownerID, 999999)
		mustError(t, err, CodeNotFound, "消息不存在", 404)
		foreignID := fix.insertMessage(t, messageSpec{
			ownerID: otherID, uuid: uuidOf(4), title: strPtr("别人的"),
			channelName: "e2e-fail", channelType: "bark", status: "failed",
		})
		_, err = fix.service.Retry(ctx, ownerID, foreignID)
		mustError(t, err, CodeNotFound, "消息不存在", 404)
	})

	t.Run("retry with a deleted channel leaves the row untouched [go]", func(t *testing.T) {
		messageID := fix.insertMessage(t, messageSpec{
			ownerID: ownerID, uuid: uuidOf(5), title: strPtr("通道没了"),
			channelName: "gone", channelType: "bark", status: "failed",
		})
		// channelId NULL: Node cannot resolve the channel and skips the row.
		deliveryID := fix.insertDelivery(t, deliverySpec{
			messageID: messageID, channelName: "gone", status: "failed",
			latencyMS: intPtr(4), failure: strPtr("原通道已删除，无法重试"),
		})
		detail, err := fix.service.Retry(ctx, ownerID, messageID)
		if err != nil {
			t.Fatalf("Retry: %v", err)
		}
		if detail.Status != "failed" {
			t.Errorf("status = %q, want failed", detail.Status)
		}
		row := fix.deliveryRow(t, deliveryID)
		if row.Status != "failed" || !row.Error.Valid || row.Error.String != "原通道已删除，无法重试" {
			t.Errorf("row = %+v, want untouched failure", row)
		}
		if !row.LatencyMs.Valid || row.LatencyMs.Int64 != 4 {
			t.Errorf("latency_ms = %+v, want the untouched 4", row.LatencyMs)
		}
	})

	t.Run("retry of an email override message is 422 [go]", func(t *testing.T) {
		messageID := fix.insertMessage(t, messageSpec{
			ownerID: ownerID, uuid: uuidOf(6), title: strPtr("指定邮箱"),
			channelName: "邮箱", channelType: channels.TypeEmail,
			to: strPtr("someone@example.com"), status: "failed",
		})
		fix.insertDelivery(t, deliverySpec{messageID: messageID, channelName: "邮箱", status: "failed", failure: strPtr("boom")})
		_, err := fix.service.Retry(ctx, ownerID, messageID)
		mustError(t, err, CodeValidationFailed, "该消息发往指定邮箱，暂不支持原位重试，请使用重新发送", 422)
	})

	t.Run("retry of a group row reproduces the fan-out warning [go]", func(t *testing.T) {
		messageID := fix.insertMessage(t, messageSpec{
			ownerID: ownerID, uuid: uuidOf(7), title: strPtr("群组"),
			channelName: "e2e-group", channelType: channels.TypeGroup, status: "failed",
			channelID: intPtr(groupID),
		})
		deliveryID := fix.insertDelivery(t, deliverySpec{
			messageID: messageID, channelID: intPtr(groupID), channelName: "e2e-group", status: "failed",
		})
		detail, err := fix.service.Retry(ctx, ownerID, messageID)
		if err != nil {
			t.Fatalf("Retry group: %v", err)
		}
		if detail.Status != "failed" {
			t.Errorf("status = %q, want failed", detail.Status)
		}
		row := fix.deliveryRow(t, deliveryID)
		if row.Status != "failed" || !row.Error.Valid || row.Error.String != retryGroupChannelMessage {
			t.Errorf("row = %+v, want the group fan-out warning", row)
		}
	})
}

// uuidOf builds a stable, unique 32-hex uuid for a fixture row.
func uuidOf(seed int) string {
	return fmt.Sprintf("%032x", seed)
}

func TestConcurrentRetryClaimsOnce(t *testing.T) {
	adapter := &stubAdapter{channelType: "bark", result: successResult()}
	fix := newFixture(t, adapter)
	owner := fix.insertUser(t, userSpec{username: "retry", allowSaveMessage: true})
	id := fix.insertChannel(t, channelSpec{ownerID: owner, name: "target", channelType: "bark", enabled: true})
	msg := fix.insertMessage(t, messageSpec{ownerID: owner, uuid: uuidOf(1), channelName: "target", channelType: "bark", status: "failed", channelID: intPtr(id)})
	fix.insertDelivery(t, deliverySpec{messageID: msg, channelID: intPtr(id), channelName: "target", status: "failed"})
	done := make(chan error, 8)
	for range cap(done) {
		go func() {
			_, err := fix.service.Retry(t.Context(), owner, msg)
			done <- err
		}()
	}
	for range cap(done) {
		if err := <-done; err != nil && err.Error() != "没有可重试的失败投递项" {
			t.Fatal(err)
		}
	}
	if len(adapter.calls) != 1 {
		t.Fatalf("adapter calls=%d", len(adapter.calls))
	}
}

func TestResendMailboxPolicy(t *testing.T) {
	a := &stubAdapter{channelType: channels.TypeEmail, result: successResult()}
	f := newFixture(t, a)
	owner := f.insertUser(t, userSpec{username: "mail", allowSaveMessage: true})
	id := f.insertChannel(t, channelSpec{ownerID: owner, name: "new-name", channelType: channels.TypeEmail, enabled: true, config: `{"account_id":"own@example.com"}`})
	recipient := "other@example.com"
	msg := f.insertMessage(t, messageSpec{ownerID: owner, uuid: uuidOf(1), channelName: "old", channelType: channels.TypeEmail, channelID: intPtr(id), to: &recipient, status: "failed"})
	limited := true
	s := New(f.handle, Config{Registry: f.registry, Decrypt: identityDecrypt, ConsumeEmailOthers: func(int64) (int, bool) { return 60, limited }})
	for _, want := range []int{403, 429, 200} {
		if want == 429 {
			if _, err := f.handle.ExecContext(t.Context(), "UPDATE User SET allowSendEmailToOthers=1"); err != nil {
				t.Fatal(err)
			}
		}
		if want == 200 {
			limited = false
		}
		_, err := s.Resend(t.Context(), owner, msg)
		if want == 200 && err == nil {
			continue
		}
		if e, ok := AsError(err); !ok || e.Status != want {
			t.Fatalf("want %d, got %v", want, err)
		}
	}
	if len(a.calls) != 1 || a.contexts[0].OverrideTo == nil || *a.contexts[0].OverrideTo != recipient {
		t.Fatal("recipient policy mismatch")
	}
}
