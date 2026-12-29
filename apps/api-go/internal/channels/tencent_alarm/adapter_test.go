package tencent_alarm

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

// wantDraftMessage is the byte-for-byte text Node returns for this adapter:
// DraftAdapterBase.send interpolates `this.displayName` into
// `通道 ${displayName} 为骨架实现（draft），尚未真实联调`
// (apps/api/src/channels/adapter.base.ts:125) and TencentAlarmAdapter sets
// displayName = '腾讯云告警' (draft.adapters.ts:7).
const wantDraftMessage = "通道 腾讯云告警 为骨架实现（draft），尚未真实联调"

// TestDraftMessageMatchesNode pins the sentence, including the ASCII spaces
// around the channel name and the full-width parentheses.
func TestDraftMessageMatchesNode(t *testing.T) {
	if got := draftMessage(); got != wantDraftMessage {
		t.Fatalf("draftMessage() = %q, want %q", got, wantDraftMessage)
	}

	// Guard the punctuation that a "helpful" rewrite tends to normalise: the
	// parentheses are full-width （）, not ASCII ().
	if strings.Contains(wantDraftMessage, "(draft)") {
		t.Fatal("expected full-width parentheses around draft")
	}
	if !strings.Contains(wantDraftMessage, "（draft）") {
		t.Fatal("expected full-width （draft） in the sentence")
	}
	// The stub placeholder this package replaced must be gone for good.
	if strings.Contains(wantDraftMessage, "尚未实现") {
		t.Fatal("stage-4 stub text 尚未实现 leaked into the draft sentence")
	}
}

// TestDraftMessageInterpolatesDisplayName proves the sentence is built from the
// display name rather than hard-coded, matching the base class's template
// literal.
func TestDraftMessageInterpolatesDisplayName(t *testing.T) {
	if got := fmt.Sprintf(draftMessageFormat, "其他通道"); got != "通道 其他通道 为骨架实现（draft），尚未真实联调" {
		t.Fatalf("template interpolation = %q", got)
	}
	descriptor, ok := channels.Get(channels.TypeTencentAlarm)
	if !ok {
		t.Fatalf("registry has no %q descriptor", channels.TypeTencentAlarm)
	}
	if descriptor.DisplayName != displayName {
		t.Fatalf("registry display name = %q, package constant = %q", descriptor.DisplayName, displayName)
	}
	if got := fmt.Sprintf(draftMessageFormat, descriptor.DisplayName); got != wantDraftMessage {
		t.Fatalf("message from registry display name = %q, want %q", got, wantDraftMessage)
	}
	if descriptor.Status != channels.StatusDraft {
		t.Fatalf("registry status = %q, want %q", descriptor.Status, channels.StatusDraft)
	}
}

// TestType pins the registered slug.
func TestType(t *testing.T) {
	if got := New().Type(); got != channels.TypeTencentAlarm {
		t.Fatalf("Type() = %q, want %q", got, channels.TypeTencentAlarm)
	}
}

// TestSendIgnoresConfigAndMessage mirrors DraftAdapterBase.send, which takes no
// arguments at all: a draft channel fails with the fixed sentence whatever the
// configuration or message is, and reports no latencyMs (the base class does
// not use withLatency, so Node's result has no latencyMs and the test endpoint
// serialises it as null).
func TestSendIgnoresConfigAndMessage(t *testing.T) {
	override := "someone-else"
	cases := []struct {
		name string
		cfg  map[string]string
		msg  channels.Message
		sc   channels.SendContext
	}{
		{name: "empty", cfg: map[string]string{}, msg: channels.Message{}},
		{
			name: "fully configured",
			cfg:  map[string]string{"secret_id": "id", "secret": "key", "other": "policy-1"},
			msg: channels.Message{
				Title:       str("T"),
				Description: str("D"),
				Content:     str("C"),
				URL:         str("https://example.com"),
				RenderMode:  channels.RenderCode,
			},
			sc: channels.SendContext{UserID: 7, Username: "root", OverrideTo: &override},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			result := New().Send(context.Background(), testCase.cfg, testCase.msg, testCase.sc)
			if result.Success {
				t.Error("Success = true, want false: a draft adapter cannot deliver")
			}
			if result.Message != wantDraftMessage {
				t.Errorf("Message = %q, want %q", result.Message, wantDraftMessage)
			}
			if result.LatencyMS != nil {
				t.Errorf("LatencyMS = %d, want nil (DraftAdapterBase has no withLatency)", *result.LatencyMS)
			}
			if result.Raw != nil {
				t.Errorf("Raw = %q, want nil (draft never calls upstream)", *result.Raw)
			}
		})
	}
}

// str is a local helper for the pointer fields of channels.Message.
func str(value string) *string { return &value }
