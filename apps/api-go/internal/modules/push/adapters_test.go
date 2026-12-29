package push

import (
	"context"
	"strings"
	"testing"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

// registryChannelTypes is every channel type the registry must resolve, in
// registry order. `group` is included even though the delivery core fans a
// group out to its sub-channels (delivery.go:442) and never calls the group
// adapter's Send, exactly like Node.
//
// Stage 4 filled these types with real senders one wave at a time, so the
// message a push produces is no longer a constant: an unimplemented wave still
// answers 尚未实现, a finished adapter answers with its own validation failure
// (empty config never reaches the network) and a draft answers with Node's
// draft sentence. The wiring invariant this test locks is therefore *negative*:
// no registered type may fall through to the delivery core's
// `不支持的通道类型：<type>` fallback.
var registryChannelTypes = []string{
	channels.TypeTelegram,
	channels.TypeDiscord,
	channels.TypeDing,
	channels.TypeLark,
	channels.TypeBark,
	channels.TypeWebhook,
	channels.TypeClient,
	channels.TypeGroup,
	channels.TypeTest,
	channels.TypeCorpApp,
	channels.TypeCorp,
	channels.TypeLarkApp,
	channels.TypeOneBot,
	channels.TypeTencentAlarm,
}

// TestPushToRegisteredChannelSkipsUnknownTypeFallback is the T4.1 wiring proof,
// at the same level the HTTP handler uses: a service built the way production
// builds it (New, no Registry override, so DefaultRegistry applies) resolves
// every stage-4 type, so a channel of that type never reaches the delivery
// core's `不支持的通道类型：<type>` fallback. Before T4.1, 14 of the 16 types hit
// that fallback.
//
// The channel config is empty on purpose: every adapter validates its required
// fields before dialling, so this stays offline and fast. A type that starts
// talking to the network with an empty config would fail here — which is the
// signal we want, not a nuisance.
func TestPushToRegisteredChannelSkipsUnknownTypeFallback(t *testing.T) {
	fix := newFixture(t)
	ownerID := insertUserNamed(t, fix.handle, "email", userSpec{username: "root", allowSaveMessage: true})
	service := New(fix.handle, Config{
		Decrypt:  identityDecrypt,
		Registry: DefaultRegistry(fix.queries),
	})

	for _, channelType := range registryChannelTypes {
		t.Run(channelType, func(t *testing.T) {
			name := "ch-" + channelType
			insertChannel(t, fix.handle, channelSpec{
				ownerID:     ownerID,
				name:        name,
				channelType: channelType,
				enabled:     true,
			})

			result, err := service.Push(context.Background(), "root", Params{
				Title:   strPtr("x"),
				Channel: strPtr(name),
			})
			if err != nil {
				t.Fatalf("Push: %v", err)
			}
			if strings.Contains(result.Message, "不支持的通道类型") {
				t.Errorf("Message = %q, want a registered adapter, not the unknown-type fallback", result.Message)
			}
			// A registered adapter with empty config always fails, and the
			// delivery core reports that failure as success=false.
			if result.Success {
				t.Errorf("Success = true, want false with an empty channel config")
			}
		})
	}
}

// TestRegistryMarksGroupAsRegistered covers the one type the loop above skips:
// group must still be registered (Node has a GroupAdapter, even though the
// delivery core handles the fan-out), otherwise the channel-test endpoint and
// later waves would see it as unsupported.
func TestRegistryMarksGroupAsRegistered(t *testing.T) {
	fix := newFixture(t)
	registry := DefaultRegistry(fix.queries)
	adapter, ok := registry.Get(channels.TypeGroup)
	if !ok {
		t.Fatalf("registry.Get(group) = missing, want the group adapter")
	}
	if got := adapter.Type(); got != channels.TypeGroup {
		t.Errorf("adapter.Type() = %q, want %q", got, channels.TypeGroup)
	}
	if result := adapter.Send(context.Background(), map[string]string{}, channels.Message{}, channels.SendContext{}); result.Success || result.Message != "群组通道由发送管道直接扇出，不应调用 adapter.send" {
		t.Errorf("group Send() = %+v, want Node's fixed sentence", result)
	}
}
