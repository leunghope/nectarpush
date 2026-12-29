package push

// Delivery-core tests: fan-out, aggregation, groups, async convergence and the
// realtime events. Translated from apps/api/test/contract.e2e.spec.ts
// "Q-03 async converges through success, partial and failed" plus the
// delivery.service.ts behaviour documented in t3.1-run.txt.
//
// These exercise DeliveryService directly (the reusable entry point that
// messages T3.3 and webhooks T3.8 will call), so they also pin the exported
// surface those modules depend on.

import (
	"context"
	"strconv"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/realtime"
)

// TestResolveTargets covers the selector language: @all and the "a|b" list.
func TestResolveTargets(t *testing.T) {
	build := func(t *testing.T) (*fixture, int64) {
		t.Helper()
		fix := newFixture(t)
		owner := insertUserNamed(t, fix.handle, "one", userSpec{username: "root"})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "one", channelType: channels.TypeNone, enabled: true,
		})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "two", channelType: channels.TypeNone, enabled: true,
		})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "off", channelType: channels.TypeNone, enabled: false,
		})
		return fix, owner
	}

	t.Run("@all keeps only enabled channels in id order [go]", func(t *testing.T) {
		fix, owner := build(t)
		targets, err := fix.delivery().ResolveTargets(context.Background(), owner, "@all")
		if err != nil {
			t.Fatalf("ResolveTargets: %v", err)
		}
		if len(targets) != 2 {
			t.Fatalf("targets = %d, want 2 (the disabled channel is skipped)", len(targets))
		}
		if targets[0].Name != "one" || targets[1].Name != "two" {
			t.Errorf("targets = [%s %s], want [one two]", targets[0].Name, targets[1].Name)
		}
	})

	t.Run("pipe list preserves request order [go]", func(t *testing.T) {
		fix, owner := build(t)
		targets, err := fix.delivery().ResolveTargets(context.Background(), owner, "two|one")
		if err != nil {
			t.Fatalf("ResolveTargets: %v", err)
		}
		if len(targets) != 2 || targets[0].Name != "two" || targets[1].Name != "one" {
			t.Fatalf("targets = %v, want [two one]", targets)
		}
	})

	t.Run("empty segments are ignored [go]", func(t *testing.T) {
		fix, owner := build(t)
		targets, err := fix.delivery().ResolveTargets(context.Background(), owner, " one || two ")
		if err != nil {
			t.Fatalf("ResolveTargets: %v", err)
		}
		if len(targets) != 2 {
			t.Fatalf("targets = %d, want 2", len(targets))
		}
	})

	t.Run("duplicate names fan out twice [go]", func(t *testing.T) {
		// Node does not de-duplicate; two rows is the parity-correct answer.
		fix, owner := build(t)
		targets, err := fix.delivery().ResolveTargets(context.Background(), owner, "one|one")
		if err != nil {
			t.Fatalf("ResolveTargets: %v", err)
		}
		if len(targets) != 2 {
			t.Fatalf("targets = %d, want 2 (Node delivers duplicates twice)", len(targets))
		}
	})

	t.Run("@all without enabled channels returns CHANNEL_NOT_FOUND [go]", func(t *testing.T) {
		fix := newFixture(t)
		owner := insertUserNamed(t, fix.handle, "one", userSpec{username: "root"})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "off", channelType: channels.TypeNone, enabled: false,
		})
		_, err := fix.delivery().ResolveTargets(context.Background(), owner, "@all")
		mustError(t, err, CodeChannelNotFound, "没有启用的渠道", 404)
	})
}

// TestDeliveryAggregation covers aggregate(): all-ok -> success, mixed ->
// partial, all-failed -> failed, empty -> failed.
func TestDeliveryAggregation(t *testing.T) {
	cases := []struct {
		name     string
		outcomes []DeliveryOutcome
		want     string
	}{
		{"empty list is failed [go]", nil, StatusFailed},
		{
			"all successful is success [go]",
			[]DeliveryOutcome{{Status: StatusSuccess}, {Status: StatusSuccess}},
			StatusSuccess,
		},
		{
			"mixed is partial [go]",
			[]DeliveryOutcome{{Status: StatusSuccess}, {Status: StatusFailed}},
			StatusPartial,
		},
		{
			"all failed is failed [go]",
			[]DeliveryOutcome{{Status: StatusFailed}, {Status: StatusFailed}},
			StatusFailed,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := aggregate(testCase.outcomes); got != testCase.want {
				t.Errorf("aggregate = %q, want %q", got, testCase.want)
			}
		})
	}
}

// TestPushAllTargetsPartial covers the "@all" path end to end: one adapter
// succeeds, one fails, and the message lands on `partial`.
func TestPushAllTargetsPartial(t *testing.T) {
	t.Run("@all with a mixed outcome is partial [go]", func(t *testing.T) {
		good := &stubAdapter{channelType: "sms", result: successResult()}
		bad := &stubAdapter{channelType: "mail-x", result: failureResult("邮件服务未配置")}
		fix := newFixture(t, good, bad)
		owner := insertUserNamed(t, fix.handle, "sms-one", userSpec{username: "root", allowSaveMessage: true})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "sms-one", channelType: "sms", enabled: true,
		})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "mail-one", channelType: "mail-x", enabled: true,
		})

		result, err := fix.service.Push(context.Background(), "root", Params{To: strPtr("@all")})
		if err != nil {
			t.Fatalf("Push: %v", err)
		}
		// partial is not failed, so the envelope reports success:true — the
		// counter-intuitive part of the Node contract.
		if !result.Success {
			t.Errorf("Success = false, want true for a partial outcome")
		}
		if result.Message != "" {
			// Node: message is filled only when status === 'failed'; a partial
			// outcome reports success:true with an empty message.
			t.Errorf("message = %q, want empty for a partial outcome", result.Message)
		}

		rows := fix.messages(t)
		if len(rows) != 1 {
			t.Fatalf("messages = %d, want 1", len(rows))
		}
		if rows[0].Status != StatusPartial {
			t.Errorf("message status = %q, want partial", rows[0].Status)
		}
		deliveries := fix.deliveries(t, rows[0].ID)
		if len(deliveries) != 2 {
			t.Fatalf("deliveries = %d, want one per target", len(deliveries))
		}
		statuses := map[string]string{}
		for _, delivery := range deliveries {
			statuses[delivery.ChannelName] = delivery.Status
		}
		if statuses["sms-one"] != StatusSuccess || statuses["mail-one"] != StatusFailed {
			t.Errorf("per-channel statuses = %v, want sms-one success / mail-one failed", statuses)
		}
	})

	t.Run("@all all failing is failed [go]", func(t *testing.T) {
		bad := &stubAdapter{channelType: "sms", result: failureResult("boom")}
		fix := newFixture(t, bad)
		owner := insertUserNamed(t, fix.handle, "sms-one", userSpec{username: "root", allowSaveMessage: true})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "sms-one", channelType: "sms", enabled: true,
		})
		result, err := fix.service.Push(context.Background(), "root", Params{To: strPtr("@all")})
		if err != nil {
			t.Fatalf("Push: %v", err)
		}
		if result.Success {
			t.Error("Success = true, want false when every target failed")
		}
		if result.Message != "boom" {
			t.Errorf("message = %q, want boom", result.Message)
		}
		if rows := fix.messages(t); rows[0].Status != StatusFailed {
			t.Errorf("message status = %q, want failed", rows[0].Status)
		}
	})
}

// TestDeliveryGroupFanOut covers group channels: children are delivered one by
// one, and structural problems produce failed rows instead of errors.
func TestDeliveryGroupFanOut(t *testing.T) {
	t.Run("group fans out to its children [go]", func(t *testing.T) {
		adapter := &stubAdapter{channelType: "sms", result: successResult()}
		fix := newFixture(t, adapter)
		owner := insertUserNamed(t, fix.handle, "child-a", userSpec{username: "root", allowSaveMessage: true})
		childA := insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "child-a", channelType: "sms", enabled: true,
		})
		childB := insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "child-b", channelType: "sms", enabled: true,
		})
		groupConfig := `{"other":"` + itoa(childA) + `,` + itoa(childB) + `"}`
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "group-one", channelType: channels.TypeGroup,
			enabled: true, config: groupConfig,
		})

		result, err := fix.service.Push(context.Background(), "root", Params{
			Channel: strPtr("group-one"),
			To:      strPtr("group-one"),
		})
		if err != nil {
			t.Fatalf("Push: %v", err)
		}
		if !result.Success {
			t.Errorf("Success = false, want true (message = %q)", result.Message)
		}
		if calls := adapter.callCount(); calls != 2 {
			t.Fatalf("adapter calls = %d, want 2", calls)
		}
		rows := fix.messages(t)
		deliveries := fix.deliveries(t, rows[0].ID)
		if len(deliveries) != 2 {
			t.Fatalf("deliveries = %d, want one per child", len(deliveries))
		}
		names := []string{deliveries[0].ChannelName, deliveries[1].ChannelName}
		if names[0] != "child-a" || names[1] != "child-b" {
			t.Errorf("delivery order = %v, want [child-a child-b] (configured order)", names)
		}
	})

	t.Run("group without children fails on the group row [go]", func(t *testing.T) {
		fix := newFixture(t)
		owner := insertUserNamed(t, fix.handle, "child-a", userSpec{username: "root", allowSaveMessage: true})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "group-one", channelType: channels.TypeGroup,
			enabled: true, config: `{}`,
		})
		result, err := fix.service.Push(context.Background(), "root", Params{
			Channel: strPtr("group-one"), To: strPtr("group-one"),
		})
		if err != nil {
			t.Fatalf("Push: %v", err)
		}
		if result.Success {
			t.Error("Success = true, want false")
		}
		if result.Message != "群组未配置子通道" {
			t.Errorf("message = %q, want 群组未配置子通道", result.Message)
		}
		rows := fix.messages(t)
		deliveries := fix.deliveries(t, rows[0].ID)
		if len(deliveries) != 1 {
			t.Fatalf("deliveries = %d, want 1", len(deliveries))
		}
		if deliveries[0].ChannelName != "group-one" {
			t.Errorf("channelName = %q, want group-one", deliveries[0].ChannelName)
		}
	})

	t.Run("deleted child becomes a failed row [go]", func(t *testing.T) {
		fix := newFixture(t)
		owner := insertUserNamed(t, fix.handle, "child-a", userSpec{username: "root", allowSaveMessage: true})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "group-one", channelType: channels.TypeGroup,
			enabled: true, config: `{"other":"999"}`,
		})
		result, err := fix.service.Push(context.Background(), "root", Params{
			Channel: strPtr("group-one"), To: strPtr("group-one"),
		})
		if err != nil {
			t.Fatalf("Push: %v", err)
		}
		if result.Success {
			t.Error("Success = true, want false")
		}
		if result.Message != "子通道已删除，无法投递" {
			t.Errorf("message = %q, want 子通道已删除，无法投递", result.Message)
		}
		rows := fix.messages(t)
		deliveries := fix.deliveries(t, rows[0].ID)
		if len(deliveries) != 1 {
			t.Fatalf("deliveries = %d, want 1", len(deliveries))
		}
		if deliveries[0].ChannelName != "已删除通道 #999" {
			t.Errorf("channelName = %q, want 已删除通道 #999", deliveries[0].ChannelName)
		}
		if deliveries[0].ChannelId.Valid {
			t.Errorf("channelId = %v, want NULL for a deleted child", deliveries[0].ChannelId)
		}
	})
}

// TestDeliveryUnknownAdapter covers the stage-4 fallback: a channel type with no
// registered adapter fails with the Node message instead of panicking.
func TestDeliveryUnknownAdapter(t *testing.T) {
	t.Run("type without adapter fails with 不支持的通道类型 [go]", func(t *testing.T) {
		fix := newFixture(t)
		owner := insertUserNamed(t, fix.handle, "tg", userSpec{username: "root", allowSaveMessage: true})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "tg", channelType: "telegram", enabled: true,
		})
		result, err := fix.service.Push(context.Background(), "root", Params{Channel: strPtr("tg")})
		if err != nil {
			t.Fatalf("Push: %v", err)
		}
		if result.Success {
			t.Error("Success = true, want false")
		}
		if result.Message != "不支持的通道类型：telegram" {
			t.Errorf("message = %q, want 不支持的通道类型：telegram", result.Message)
		}
		if rows := fix.messages(t); rows[0].Status != StatusFailed {
			t.Errorf("message status = %q, want failed", rows[0].Status)
		}
	})

	t.Run("disabled channel inside a group fails with 渠道 X 已被禁用 [go]", func(t *testing.T) {
		// The selector would reject a disabled channel up front, but a group can
		// still point at one; sendViaAdapter re-checks it (Node does the same).
		fix := newFixture(t)
		owner := insertUserNamed(t, fix.handle, "tg", userSpec{username: "root", allowSaveMessage: true})
		childID := insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "child-off", channelType: channels.TypeNone, enabled: false,
		})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "group-one", channelType: channels.TypeGroup,
			enabled: true, config: `{"other":"` + itoa(childID) + `"}`,
		})
		result, err := fix.service.Push(context.Background(), "root", Params{
			Channel: strPtr("group-one"), To: strPtr("group-one"),
		})
		if err != nil {
			t.Fatalf("Push: %v", err)
		}
		if result.Success {
			t.Error("Success = true, want false")
		}
		if result.Message != "渠道 child-off 已被禁用" {
			t.Errorf("message = %q, want 渠道 child-off 已被禁用", result.Message)
		}
	})
}

// TestDeliveryAsyncConvergence covers the fire-and-forget branch: the response
// is immediate with status async_pending, and the row converges afterwards.
//
// Node original: contract.e2e.spec.ts "Q-03 async converges through success,
// partial and failed".
func TestDeliveryAsyncConvergence(t *testing.T) {
	t.Run("async returns immediately then converges to success [go]", func(t *testing.T) {
		adapter := &stubAdapter{channelType: "sms", result: successResult()}
		fix := newFixture(t, adapter)
		owner := insertUserNamed(t, fix.handle, "sms-one", userSpec{username: "root", allowSaveMessage: true})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "sms-one", channelType: "sms", enabled: true,
		})

		result, err := fix.service.Push(context.Background(), "root", Params{Async: strPtr("true")})
		if err != nil {
			t.Fatalf("Push: %v", err)
		}
		if !result.Success {
			t.Errorf("Success = false, want true (async accepted)")
		}
		if result.Message != "" {
			t.Errorf("message = %q, want empty for an accepted async push", result.Message)
		}
		if !uuidPattern.MatchString(result.UUID) {
			t.Errorf("uuid = %q, want 32 hex chars", result.UUID)
		}

		fix.delivery().WaitAsync()

		rows := fix.messages(t)
		if len(rows) != 1 {
			t.Fatalf("messages = %d, want 1", len(rows))
		}
		if rows[0].Status != StatusSuccess {
			t.Errorf("message status = %q, want success after convergence", rows[0].Status)
		}
		deliveries := fix.deliveries(t, rows[0].ID)
		if len(deliveries) != 1 || deliveries[0].Status != StatusSuccess {
			t.Fatalf("deliveries = %+v, want one successful row", deliveries)
		}
		if events := fix.events.of(realtime.EventDeliveryUpdated); len(events) != 1 {
			t.Errorf("delivery.updated events = %d, want 1", len(events))
		}
	})

	t.Run("async converges to failed when the adapter fails [go]", func(t *testing.T) {
		adapter := &stubAdapter{channelType: "sms", result: failureResult("boom")}
		fix := newFixture(t, adapter)
		owner := insertUserNamed(t, fix.handle, "sms-one", userSpec{username: "root", allowSaveMessage: true})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "sms-one", channelType: "sms", enabled: true,
		})
		if _, err := fix.service.Push(context.Background(), "root", Params{Async: strPtr("true")}); err != nil {
			t.Fatalf("Push: %v", err)
		}
		fix.delivery().WaitAsync()
		if rows := fix.messages(t); rows[0].Status != StatusFailed {
			t.Errorf("message status = %q, want failed after convergence", rows[0].Status)
		}
	})

	t.Run("async message starts as async_pending [go]", func(t *testing.T) {
		// The row must exist before the goroutine finishes so the SSE
		// message.created event can carry the uuid the caller received.
		release := make(chan struct{})
		adapter := &blockingAdapter{channelType: "sms", release: release, result: successResult()}
		fix := newFixture(t, adapter)
		owner := insertUserNamed(t, fix.handle, "sms-one", userSpec{username: "root", allowSaveMessage: true})
		insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "sms-one", channelType: "sms", enabled: true,
		})
		if _, err := fix.service.Push(context.Background(), "root", Params{Async: strPtr("true")}); err != nil {
			t.Fatalf("Push: %v", err)
		}
		rows := fix.messages(t)
		if len(rows) != 1 {
			t.Fatalf("messages = %d, want the row to exist immediately", len(rows))
		}
		if rows[0].Status != StatusAsyncPending {
			t.Errorf("status = %q, want async_pending while the delivery runs", rows[0].Status)
		}
		close(release)
		fix.delivery().WaitAsync()
		if got := fix.messages(t)[0].Status; got != StatusSuccess {
			t.Errorf("status after convergence = %q, want success", got)
		}
	})
}

// TestDeliveryReuseEntryPoint documents the surface T3.3/T3.8 will call: Send
// with an explicit target list and no push-specific input.
func TestDeliveryReuseEntryPoint(t *testing.T) {
	t.Run("send with an explicit target list writes one row per channel [go]", func(t *testing.T) {
		adapter := &stubAdapter{channelType: "sms", result: successResult()}
		fix := newFixture(t, adapter)
		owner := insertUserNamed(t, fix.handle, "sms-one", userSpec{username: "root", allowSaveMessage: true})
		channelID := insertChannel(t, fix.handle, channelSpec{
			ownerID: owner, name: "sms-one", channelType: "sms", enabled: true,
		})
		channel, err := fix.queries.GetChannelByIDAndOwner(context.Background(), db.GetChannelByIDAndOwnerParams{
			ID: channelID, OwnerID: owner,
		})
		if err != nil {
			t.Fatalf("GetChannelByIDAndOwner: %v", err)
		}
		outcomes, failed := fix.delivery().DeliverAll(context.Background(),
			[]db.Channel{channel},
			SendParams{
				OwnerID:          owner,
				Username:         "root",
				AllowSaveMessage: true,
				Message:          channels.Message{Title: strPtr("t")},
				To:               "sms-one",
			})
		if failed {
			t.Errorf("failed = true, want false")
		}
		if len(outcomes) != 1 || outcomes[0].Status != StatusSuccess {
			t.Fatalf("outcomes = %+v, want one success", outcomes)
		}
	})
}

// blockingAdapter blocks until release is closed, so a test can observe the
// async_pending state.
type blockingAdapter struct {
	channelType string
	release     chan struct{}
	result      channels.Result
}

// Type implements channels.Adapter.
func (b *blockingAdapter) Type() string { return b.channelType }

// Send implements channels.Adapter.
func (b *blockingAdapter) Send(ctx context.Context, cfg map[string]string, msg channels.Message, sc channels.SendContext) channels.Result {
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return b.result
}

// itoa renders an int64 the way the group config encodes channel ids.
func itoa(value int64) string { return strconv.FormatInt(value, 10) }

func TestPersistenceFailure(t *testing.T) {
	for _, operation := range []string{"INSERT", "UPDATE"} {
		t.Run(operation, func(t *testing.T) {
			a := &stubAdapter{channelType: "sms", result: successResult()}
			f := newFixture(t, a)
			id := insertUserNamed(t, f.handle, "test", userSpec{username: "u", allowSaveMessage: true})
			insertChannel(t, f.handle, channelSpec{ownerID: id, name: "test", channelType: "sms", enabled: true})
			if _, err := f.handle.ExecContext(t.Context(), "CREATE TRIGGER fail BEFORE "+operation+" ON MessageDelivery BEGIN SELECT RAISE(ABORT,'error'); END"); err != nil {
				t.Fatal(err)
			}
			_, err := f.service.Push(t.Context(), "u", Params{})
			want := 0
			if operation == "UPDATE" {
				want = 1
			}
			if err == nil || a.callCount() != want {
				t.Fatalf("calls=%d,err=%v", a.callCount(), err)
			}
		})
	}
}

func TestAsyncWriteBackFailure(t *testing.T) {
	for _, tc := range []struct{ table, parent, child string }{
		{"MessageDelivery", StatusFailed, StatusPending},
		{"Message", StatusAsyncPending, StatusSuccess},
	} {
		t.Run(tc.table, func(t *testing.T) {
			a := &stubAdapter{channelType: "sms", result: successResult()}
			f := newFixture(t, a)
			id := insertUserNamed(t, f.handle, "test", userSpec{username: "u", allowSaveMessage: true})
			insertChannel(t, f.handle, channelSpec{ownerID: id, name: "test", channelType: "sms", enabled: true})
			if _, err := f.handle.ExecContext(t.Context(), "CREATE TRIGGER fail_async BEFORE UPDATE ON "+tc.table+" BEGIN SELECT RAISE(ABORT,'injected'); END"); err != nil {
				t.Fatal(err)
			}
			result, err := f.service.Push(t.Context(), "u", Params{Async: strPtr("true")})
			if err != nil || !result.Success {
				t.Fatalf("async acceptance: success=%t err=%v", result.Success, err)
			}
			f.delivery().WaitAsync()
			rows := f.messages(t)
			if len(rows) != 1 || rows[0].Uuid != result.UUID || rows[0].Status != tc.parent {
				t.Fatalf("expected one accepted message with status %s", tc.parent)
			}
			deliveries := f.deliveries(t, rows[0].ID)
			if len(deliveries) != 1 || deliveries[0].Status != tc.child || a.callCount() != 1 {
				t.Fatalf("expected one %s delivery and one adapter call, got %d rows, %d calls", tc.child, len(deliveries), a.callCount())
			}
		})
	}
}

func TestAsyncPartialPersistsBothOutcomes(t *testing.T) {
	fix := newFixture(t, &stubAdapter{channelType: "success", result: successResult()}, &stubAdapter{channelType: "failure", result: failureResult("offline")})
	owner := insertUserNamed(t, fix.handle, "success", userSpec{username: "owner", allowSaveMessage: true})
	for _, name := range []string{"success", "failure"} {
		insertChannel(t, fix.handle, channelSpec{ownerID: owner, name: name, channelType: name, enabled: true})
	}
	result, err := fix.service.Push(t.Context(), "owner", Params{To: strPtr("@all"), Async: strPtr("true")})
	if err != nil || !result.Success {
		t.Fatalf("async acceptance: %v", err)
	}
	fix.delivery().WaitAsync()
	messages := fix.messages(t)
	if len(messages) != 1 || messages[0].Status != "partial" || messages[0].Uuid != result.UUID {
		t.Fatal("missing partial status for the accepted UUID")
	}
	rows := fix.deliveries(t, messages[0].ID)
	if len(rows) != 2 || rows[0].Status != "success" || rows[1].Status != "failed" {
		t.Fatal("mixed delivery outcomes not preserved")
	}
}
