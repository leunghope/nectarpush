// Package none_test pins the `none` channel type against its Node copy
// (apps/api/src/channels/none/none.adapter.ts) without adding a second
// implementation. See doc.go for why the sender stays in
// internal/modules/push/adapters.go.
//
// External test package on purpose: it imports the push module, which imports
// every channel package — including this one. An in-package test would be an
// import cycle; the external form is the same pattern
// internal/channels/default_registry_test.go already uses.
package none_test

import (
	"context"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/push"
)

const noneMessage = "已入库（不推送）"

func strPtr(s string) *string { return &s }

// TestNoneAdapterIsTheImplementationEveryChannelNeeds documents the reuse
// decision as a compile-time fact: the adapter the delivery core resolves for
// `none` is push.NoneAdapter, and it satisfies the shared contract.
func TestNoneAdapterIsTheImplementationEveryChannelNeeds(t *testing.T) {
	var _ channels.Adapter = push.NoneAdapter{}
}

// TestNoneAdapterType mirrors none.adapter.ts:6 `readonly type = 'none'`.
func TestNoneAdapterType(t *testing.T) {
	if got := (push.NoneAdapter{}).Type(); got != channels.TypeNone {
		t.Fatalf("Type() = %q, want %q", got, channels.TypeNone)
	}
}

// TestNoneAdapterSend mirrors none.adapter.ts:21-23: always succeeds with the
// verbatim 已入库（不推送）, and carries neither latency nor raw output (Node's
// none send is not wrapped in withLatency).
func TestNoneAdapterSend(t *testing.T) {
	result := (push.NoneAdapter{}).Send(context.Background(), map[string]string{}, channels.Message{
		Title:      strPtr("t"),
		Content:    strPtr("c"),
		RenderMode: channels.RenderMarkdown,
	}, channels.SendContext{UserID: 1, ChannelName: "n"})

	if !result.Success {
		t.Error("Success = false, want true")
	}
	if result.Message != noneMessage {
		t.Errorf("Message = %q, want %q", result.Message, noneMessage)
	}
	if result.LatencyMS != nil {
		t.Errorf("LatencyMS = %d, want nil", *result.LatencyMS)
	}
	if result.Raw != nil {
		t.Errorf("Raw = %q, want nil", *result.Raw)
	}
}

// TestNoneAdapterIgnoresConfigAndMessage mirrors none.adapter.ts's ignored
// arguments: no config schema, no recipient, every payload stored as-is. Send
// must not validate or reject anything.
func TestNoneAdapterIgnoresConfigAndMessage(t *testing.T) {
	for _, cfg := range []map[string]string{nil, {}, {"secret": ""}, {"to": "x"}} {
		result := (push.NoneAdapter{}).Send(context.Background(), cfg, channels.Message{}, channels.SendContext{})
		if !result.Success || result.Message != noneMessage {
			t.Errorf("cfg %v: result = %+v, want the fixed success", cfg, result)
		}
	}
}

// TestNoneRegisteredInDefaultRegistry mirrors none.adapter.ts's registration in
// apps/api/src/channels/registry.ts (the NoneAdapter entry) and the Go
// registration at internal/modules/push/adapters.go:70: the delivery core must
// resolve `none` to the same sender rather than fall back to
// 不支持的通道类型：none.
//
// DefaultRegistry is called with nil queries on purpose: building the map must
// not touch the database, and the lookup only compares behaviour.
func TestNoneRegisteredInDefaultRegistry(t *testing.T) {
	registry := push.DefaultRegistry(nil)

	adapter, ok := registry.Get(channels.TypeNone)
	if !ok || adapter == nil {
		t.Fatalf("DefaultRegistry has no %q adapter", channels.TypeNone)
	}
	if _, isNone := adapter.(push.NoneAdapter); !isNone {
		t.Fatalf("registered %q adapter is %T, want push.NoneAdapter", channels.TypeNone, adapter)
	}
	result := adapter.Send(context.Background(), nil, channels.Message{}, channels.SendContext{})
	if !result.Success || result.Message != noneMessage {
		t.Fatalf("registered adapter result = %+v, want the fixed success", result)
	}
}

// TestNoneDescriptor mirrors the metadata half of none.adapter.ts:6-17, which
// Go keeps in internal/channels/registry.go:553-572 rather than in the adapter
// package: display name 不推送, hidden, empty config schema, and the
// description/content/url capabilities with to_mode 'none'.
func TestNoneDescriptor(t *testing.T) {
	desc, ok := channels.Get(channels.TypeNone)
	if !ok {
		t.Fatalf("channels.Get(%q) = missing", channels.TypeNone)
	}
	if desc.DisplayName != "不推送" {
		t.Errorf("DisplayName = %q, want %q", desc.DisplayName, "不推送")
	}
	if !desc.Hidden {
		t.Error("Hidden = false, want true (none.adapter.ts:13)")
	}
	if desc.Status != channels.StatusCore {
		t.Errorf("Status = %q, want %q", desc.Status, channels.StatusCore)
	}
	if len(desc.ConfigSchema.Fields) != 0 {
		t.Errorf("ConfigSchema fields = %+v, want empty (none.adapter.ts:17)", desc.ConfigSchema.Fields)
	}
	caps := desc.Capabilities
	if caps.Title {
		t.Error("Capabilities.Title = true, want false (none.adapter.ts:14-16)")
	}
	if !caps.Description || !caps.Content || !caps.URL {
		t.Errorf("Capabilities = %+v, want description/content/url true", caps)
	}
	if caps.To || caps.Markdown {
		t.Errorf("Capabilities = %+v, want to/markdown false", caps)
	}
	if caps.ToMode != channels.ToModeNone {
		t.Errorf("ToMode = %q, want %q", caps.ToMode, channels.ToModeNone)
	}
}
