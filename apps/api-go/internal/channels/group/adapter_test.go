package group

import (
	"context"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

func strPtr(s string) *string { return &s }

// TestType pins the registry key. Node: group.adapter.ts:11 `readonly type = 'group'`.
func TestType(t *testing.T) {
	if got := New().Type(); got != channels.TypeGroup {
		t.Fatalf("Type() = %q, want %q", got, channels.TypeGroup)
	}
}

// TestSendReturnsFanOutMessage covers group.adapter.ts:31-34 verbatim. The
// adapter is never supposed to run: DeliveryService fans out first, so this
// text is the programming-error signal.
func TestSendReturnsFanOutMessage(t *testing.T) {
	result := New().Send(context.Background(), map[string]string{"other": "1,2"}, channels.Message{
		Title:   strPtr("t"),
		Content: strPtr("c"),
	}, channels.SendContext{UserID: 1, ChannelName: "g"})

	if result.Success {
		t.Error("Success = true, want false")
	}
	const want = "群组通道由发送管道直接扇出，不应调用 adapter.send"
	if result.Message != want {
		t.Errorf("Message = %q, want %q", result.Message, want)
	}
	if result.LatencyMS != nil {
		t.Errorf("LatencyMS = %v, want nil (Node's group send sets none)", *result.LatencyMS)
	}
	if result.Raw != nil {
		t.Errorf("Raw = %q, want nil", *result.Raw)
	}
}

// TestSendPerformsNoConfigValidation documents the ownership split: the
// adapter ignores cfg entirely, so even an invalid `other` value produces the
// fan-out message rather than Node's 子通道 ID 列表必须为逗号分隔的数字 id.
// That validation lives in internal/modules/channels/validate.go:156-161
// (Node: group.adapter.ts:24-29) and is covered by
// internal/modules/channels/channels_test.go:621 — implementing it a second
// time here would fork the copy.
func TestSendPerformsNoConfigValidation(t *testing.T) {
	for _, cfg := range []map[string]string{
		nil,
		{},
		{"other": ""},
		{"other": "abc"},
		{"other": "1,2"},
	} {
		result := New().Send(context.Background(), cfg, channels.Message{}, channels.SendContext{})
		if result.Message != "群组通道由发送管道直接扇出，不应调用 adapter.send" {
			t.Errorf("cfg %v: Message = %q, want the fan-out text", cfg, result.Message)
		}
		if result.Success {
			t.Errorf("cfg %v: Success = true, want false", cfg)
		}
	}
}
