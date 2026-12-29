package channels

// Translation of the /api/channels/{id}/test behaviour into module-level tests.
//
// The Node source is split across two files, so the assertions are too:
//   apps/api/src/modules/push/channel-test.controller.ts  (ownership, 404/403)
//   apps/api/src/modules/push/delivery.service.ts          (testChannel/testGroupChannel)
//
// Only deterministic adapters are used here: the none adapter (persist only) and
// stub adapters with a fixed Result. A real network adapter would make the suite
// depend on the internet, which the Node specs solve with fetch mocks.

import (
	"context"
	"testing"

	corechannels "github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

// TestChannelEndpointOutcome covers the envelope payload: three fields, business
// failures still HTTP 200 (the handler never turns a failed send into an error).
func TestChannelEndpointOutcome(t *testing.T) {
	ctx := context.Background()
	handle := testDB(t)
	owner := insertUser(t, handle, "owner")
	service := newService(t, handle, noneAdapter{})
	id := insertChannel(t, handle, owner, "persist-only", "none", "{}", true)

	t.Run("none channel reports a successful persist [go]", func(t *testing.T) {
		result, err := service.Test(ctx, owner, id, nil)
		if err != nil {
			t.Fatalf("Test: %v", err)
		}
		if !result.Success {
			t.Fatalf("success = false (%s)", result.Message)
		}
		if result.Message != "已入库（不推送）" {
			t.Fatalf("message = %q", result.Message)
		}
		if result.LatencyMS != nil {
			t.Fatalf("latency_ms = %d, want null for the none adapter", *result.LatencyMS)
		}
		if result.Raw != nil {
			t.Fatalf("raw = %q, want null", *result.Raw)
		}
	})

	t.Run("to override is forwarded to the adapter [go]", func(t *testing.T) {
		to := "someone@example.com"
		if _, err := service.Test(ctx, owner, id, &to); err != nil {
			t.Fatalf("Test: %v", err)
		}
		// The none adapter ignores it; the forwarding contract is asserted on a
		// stub instead.
		stub := &stubAdapter{channelType: "telegram"}
		service := newService(t, handle, stub)
		channelID := insertChannel(t, handle, owner, "stub-telegram", "telegram", `{"token":"t","chat_id":"1"}`, true)
		if _, err := service.Test(ctx, owner, channelID, &to); err != nil {
			t.Fatalf("Test: %v", err)
		}
		if len(stub.contexts) != 1 {
			t.Fatalf("adapter calls = %d, want 1", len(stub.contexts))
		}
		if stub.contexts[0].OverrideTo == nil || *stub.contexts[0].OverrideTo != to {
			t.Fatalf("overrideTo = %v", stub.contexts[0].OverrideTo)
		}
		if stub.contexts[0].ChannelName != "stub-telegram" {
			t.Fatalf("channelName = %q", stub.contexts[0].ChannelName)
		}
	})

	t.Run("the test message matches the Node payload [go]", func(t *testing.T) {
		stub := &stubAdapter{channelType: "telegram"}
		service := newService(t, handle, stub)
		channelID := insertChannel(t, handle, owner, "payload-telegram", "telegram", `{"token":"t","chat_id":"1"}`, true)
		if _, err := service.Test(ctx, owner, channelID, nil); err != nil {
			t.Fatalf("Test: %v", err)
		}
		sent := stub.messages[0]
		if sent.Title == nil || *sent.Title != "NectarPush 测试消息" {
			t.Fatalf("title = %v", sent.Title)
		}
		if sent.Description == nil || *sent.Description != "这是一条测试消息，如果你看到了说明通道配置正确" {
			t.Fatalf("description = %v", sent.Description)
		}
		if sent.RenderMode != corechannels.RenderMarkdown {
			t.Fatalf("renderMode = %q", sent.RenderMode)
		}
		// The sealed config is decrypted before the adapter sees it.
		if got := stub.configs[0]["token"]; got != "t" {
			t.Fatalf("adapter config = %v, want the decrypted values", stub.configs[0])
		}
	})

	t.Run("a failing adapter is reported, not raised [go]", func(t *testing.T) {
		stub := &stubAdapter{
			channelType: "telegram",
			result:      corechannels.Result{Success: false, Message: "chat not found", LatencyMS: int64Pointer(42)},
		}
		service := newService(t, handle, stub)
		channelID := insertChannel(t, handle, owner, "failing-telegram", "telegram", `{"token":"t","chat_id":"1"}`, true)
		result, err := service.Test(ctx, owner, channelID, nil)
		if err != nil {
			t.Fatalf("Test returned an error for a business failure: %v", err)
		}
		if result.Success {
			t.Fatal("success = true, want false")
		}
		if result.Message != "chat not found" {
			t.Fatalf("message = %q", result.Message)
		}
		if result.LatencyMS == nil || *result.LatencyMS != 42 {
			t.Fatalf("latency_ms = %v, want 42", result.LatencyMS)
		}
	})

	t.Run("an adapter that reports no message still yields an empty string [go]", func(t *testing.T) {
		stub := &stubAdapter{channelType: "telegram", result: corechannels.Result{Success: true}}
		service := newService(t, handle, stub)
		channelID := insertChannel(t, handle, owner, "silent-telegram", "telegram", `{"token":"t","chat_id":"1"}`, true)
		result, err := service.Test(ctx, owner, channelID, nil)
		if err != nil {
			t.Fatalf("Test: %v", err)
		}
		if result.Message != "" {
			t.Fatalf("message = %q, want the empty string (never null)", result.Message)
		}
	})
}

// TestChannelEndpointGuards covers the two guard branches before any send.
func TestChannelEndpointGuards(t *testing.T) {
	ctx := context.Background()
	handle := testDB(t)
	owner := insertUser(t, handle, "owner")
	stranger := insertUser(t, handle, "stranger")
	service := newService(t, handle, noneAdapter{})

	t.Run("a disabled channel is 403 CHANNEL_DISABLED [go]", func(t *testing.T) {
		id := insertChannel(t, handle, owner, "off", "none", "{}", false)
		_, err := service.Test(ctx, owner, id, nil)
		expectedCode(t, err, CodeChannelDisabled)
		if message, ok := AsError(err); !ok || message.Message != "通道已禁用，请先启用后再测试" {
			t.Fatalf("message = %v", err)
		}
	})

	t.Run("an unknown id is 404 NOT_FOUND [go]", func(t *testing.T) {
		// channel-test.controller.ts uses ParseIdPipe('CHANNEL_NOT_FOUND') for a
		// malformed id but ApiError('NOT_FOUND') for a missing row — this asserts
		// the missing-row branch, which is the one reachable over HTTP with a
		// numeric id.
		_, err := service.Test(ctx, owner, 999999, nil)
		expectedCode(t, err, CodeNotFound)
	})

	t.Run("somebody else's channel is 404, not 403 [go]", func(t *testing.T) {
		id := insertChannel(t, handle, owner, "mine", "none", "{}", true)
		_, err := service.Test(ctx, stranger, id, nil)
		expectedCode(t, err, CodeNotFound)
	})
}

// TestGroupChannelFanOut covers delivery.service.ts testGroupChannel: per-child
// status lines, skipped children, stale ids, and the success rule.
func TestGroupChannelFanOut(t *testing.T) {
	ctx := context.Background()
	handle := testDB(t)
	owner := insertUser(t, handle, "owner")
	ok := &stubAdapter{channelType: "telegram", result: corechannels.Result{Success: true}}
	service := newService(t, handle, ok, noneAdapter{})

	t.Run("group without children reports 群组未配置子通道 [go]", func(t *testing.T) {
		id := insertChannel(t, handle, owner, "empty-group", "group", `{"other":""}`, true)
		result, err := service.Test(ctx, owner, id, nil)
		if err != nil {
			t.Fatalf("Test: %v", err)
		}
		if result.Success || result.Message != "群组未配置子通道" {
			t.Fatalf("result = %+v", result)
		}
		if result.LatencyMS != nil || result.Raw != nil {
			t.Fatalf("latency/raw must stay null: %+v", result)
		}
	})

	t.Run("group fans out and reports one line per child [go]", func(t *testing.T) {
		childOK := insertChannel(t, handle, owner, "child-ok", "telegram", `{"token":"t","chat_id":"1"}`, true)
		childOff := insertChannel(t, handle, owner, "child-off", "none", "{}", false)
		group := insertChannel(t, handle, owner, "fan-out", "group",
			`{"other":"`+formatInt(childOK)+`,`+formatInt(childOff)+`"}`, true)

		result, err := service.Test(ctx, owner, group, nil)
		if err != nil {
			t.Fatalf("Test: %v", err)
		}
		want := "child-ok（telegram）：成功\nchild-off（none）：已禁用，已跳过"
		if result.Message != want {
			t.Fatalf("message = %q, want %q", result.Message, want)
		}
		// One enabled child, one skipped: okCount(1) === enabledChildren(1).
		if !result.Success {
			t.Fatal("success = false, want true when every enabled child delivered")
		}
		if result.Raw != nil {
			t.Fatalf("raw = %q, want null", *result.Raw)
		}
		if result.LatencyMS == nil {
			t.Fatal("latency_ms must be a number for groups")
		}
	})

	t.Run("a failing child fails the group [go]", func(t *testing.T) {
		failing := &stubAdapter{
			channelType: "discord",
			result:      corechannels.Result{Success: false, Message: "boom"},
		}
		service := newService(t, handle, failing)
		child := insertChannel(t, handle, owner, "child-bad", "discord", `{"url":"https://discord.com/api/webhooks/x"}`, true)
		group := insertChannel(t, handle, owner, "group-bad", "group", `{"other":"`+formatInt(child)+`"}`, true)
		result, err := service.Test(ctx, owner, group, nil)
		if err != nil {
			t.Fatalf("Test: %v", err)
		}
		if result.Success {
			t.Fatal("success = true, want false when a child failed")
		}
		if want := "child-bad（discord）：失败 - boom"; result.Message != want {
			t.Fatalf("message = %q, want %q", result.Message, want)
		}
	})

	t.Run("children without an adapter are reported as unsupported [go]", func(t *testing.T) {
		// The real registry knows "client", the stub registry here does not.
		child := insertChannel(t, handle, owner, "child-client", "client", "{}", true)
		group := insertChannel(t, handle, owner, "group-client", "group", `{"other":"`+formatInt(child)+`"}`, true)
		result, err := service.Test(ctx, owner, group, nil)
		if err != nil {
			t.Fatalf("Test: %v", err)
		}
		if want := "child-client（client）：不支持的通道类型"; result.Message != want {
			t.Fatalf("message = %q, want %q", result.Message, want)
		}
		if result.Success {
			t.Fatal("success = true, want false")
		}
	})

	t.Run("stale child ids are listed, surviving children still send [go]", func(t *testing.T) {
		live := insertChannel(t, handle, owner, "child-live", "none", "{}", true)
		group := insertChannel(t, handle, owner, "group-stale", "group",
			`{"other":"`+formatInt(live)+`,999999"}`, true)
		result, err := service.Test(ctx, owner, group, nil)
		if err != nil {
			t.Fatalf("Test: %v", err)
		}
		want := "child-live（none）：成功\n已失效的子通道 id：999999"
		if result.Message != want {
			t.Fatalf("message = %q, want %q", result.Message, want)
		}
		if !result.Success {
			t.Fatal("success = false, want true: stale ids do not fail the group")
		}
	})

	t.Run("group test forwards the to override to every child [go]", func(t *testing.T) {
		// delivery.service.ts testGroupChannel passes `overrideTo` into each
		// child's SendContext (verified in source, not inferred), so a group
		// addressed to one recipient sends each child to that recipient.
		child := insertChannel(t, handle, owner, "child-ctx", "telegram", `{"token":"t","chat_id":"1"}`, true)
		group := insertChannel(t, handle, owner, "group-ctx", "group", `{"other":"`+formatInt(child)+`"}`, true)
		to := "ignored@example.com"
		if _, err := service.Test(ctx, owner, group, &to); err != nil {
			t.Fatalf("Test: %v", err)
		}
		if len(ok.contexts) == 0 {
			t.Fatal("child adapter never ran")
		}
		last := ok.contexts[len(ok.contexts)-1]
		if last.OverrideTo == nil || *last.OverrideTo != to {
			t.Fatalf("overrideTo = %v, want %q", last.OverrideTo, to)
		}
	})
}

// TestChannelEndpointUnsupportedType covers delivery.service.ts:143-145: a type
// the registry cannot resolve becomes a failed result, never an error.
func TestChannelEndpointUnsupportedType(t *testing.T) {
	ctx := context.Background()
	handle := testDB(t)
	owner := insertUser(t, handle, "owner")
	service := newService(t, handle) // empty registry

	// "client" is described by the static registry, so creation validates; only
	// the delivery adapter is missing, which is exactly the branch under test.
	id := insertChannel(t, handle, owner, "client-only", "client", "{}", true)
	result, err := service.Test(ctx, owner, id, nil)
	if err != nil {
		t.Fatalf("Test: %v", err)
	}
	if result.Success {
		t.Fatal("success = true, want false")
	}
	if want := "不支持的通道类型：client"; result.Message != want {
		t.Fatalf("message = %q, want %q", result.Message, want)
	}
	if result.LatencyMS != nil || result.Raw != nil {
		t.Fatalf("latency/raw must stay null: %+v", result)
	}
}
