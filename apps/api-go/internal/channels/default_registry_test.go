package channels_test

// Stage-4 registry guard tests (T4.1).
//
// The same 16 channel types are described twice: registry.go holds the metadata
// (descriptors, served verbatim by GET /api/channels/types) and
// internal/modules/push/adapters.go holds the senders. They live in different
// packages because the senders need the Adapter contract and the email sender
// needs the query handle, but nothing in the type system stops one list from
// drifting from the other. These tests pin the two together, and pin both to
// the Node original (apps/api/src/channels/registry.ts:23-39).
//
// They live in the external test package on purpose: package channels cannot
// import package push (push imports channels), but channels_test can.

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/push"
)

// nodeAdapterOrder is the adapter registration order of
// apps/api/src/channels/registry.ts:23-39, verbatim: EmailAdapter,
// TelegramAdapter, DiscordAdapter, DingAdapter, LarkAdapter, BarkAdapter,
// WebhookAdapter, ClientAdapter, GroupAdapter, NoneAdapter, TestWechatAdapter,
// CorpAppAdapter, CorpAdapter, LarkAppAdapter, OneBotAdapter,
// TencentAlarmAdapter.
var nodeAdapterOrder = []string{
	"email",
	"telegram",
	"discord",
	"ding",
	"lark",
	"bark",
	"webhook",
	"client",
	"group",
	"none",
	"test",
	"corp_app",
	"corp",
	"lark_app",
	"one_bot",
	"tencent_alarm",
}

// newRegistry builds the registry the way production does (push.DefaultRegistry
// over a query handle). Only Type() is ever called, so the database is an empty
// in-memory one and no schema is needed.
func newRegistry(t *testing.T) channels.MapRegistry {
	t.Helper()
	handle, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = handle.Close() })
	return push.DefaultRegistry(db.New(handle))
}

// TestRegistryCoversDescriptors checks both directions: every descriptor has a
// registered adapter serving exactly that type, and every registered adapter
// corresponds to a descriptor (no orphan registration, no phantom descriptor).
func TestRegistryCoversDescriptors(t *testing.T) {
	descriptors := channels.List()
	registry := newRegistry(t)

	if len(descriptors) != len(nodeAdapterOrder) {
		t.Fatalf("descriptor count = %d, want %d (registry.go and registry.ts drifted)", len(descriptors), len(nodeAdapterOrder))
	}

	described := make(map[string]bool, len(descriptors))
	for _, descriptor := range descriptors {
		described[descriptor.Type] = true
		adapter, ok := registry.Get(descriptor.Type)
		if !ok {
			t.Errorf("descriptor %q has no adapter in push.DefaultRegistry", descriptor.Type)
			continue
		}
		if got := adapter.Type(); got != descriptor.Type {
			t.Errorf("adapter registered as %q reports Type() = %q", descriptor.Type, got)
		}
	}

	for channelType, adapter := range registry {
		if !described[channelType] {
			t.Errorf("registry registers %q but no descriptor declares that type", channelType)
		}
		if got := adapter.Type(); got != channelType {
			t.Errorf("registry key %q holds an adapter whose Type() = %q", channelType, got)
		}
	}

	if len(registry) != len(descriptors) {
		t.Errorf("registry size = %d, descriptor count = %d", len(registry), len(descriptors))
	}
}

// TestRegistryOrder pins channels.Types() to the Node adapter order. Order is
// observable: the channel picker lists types in registration order and the
// parity cases replay GET /api/channels/types byte for byte.
func TestRegistryOrder(t *testing.T) {
	got := channels.Types()
	if len(got) != len(nodeAdapterOrder) {
		t.Fatalf("Types() length = %d, want %d: %v", len(got), len(nodeAdapterOrder), got)
	}
	for i, want := range nodeAdapterOrder {
		if got[i] != want {
			t.Errorf("Types()[%d] = %q, want %q (order drifted from registry.ts:23-39)", i, got[i], want)
		}
	}
}

// TestReservedNames pins the reserved channel-name set to
// RESERVED_CHANNEL_NAMES in apps/api/src/channels/registry.ts:52. The set is
// small (one entry) precisely because a name may only be reserved while it
// means something to /push/{username}; "email" is the built-in mailbox channel.
func TestReservedNames(t *testing.T) {
	got := channels.ReservedNames()
	if len(got) != 1 || got[0] != channels.TypeEmail {
		t.Fatalf("ReservedNames() = %v, want [%q]", got, channels.TypeEmail)
	}

	// A reserved name must still be a real channel type: it names the built-in
	// mailbox, not a phantom entry.
	if _, ok := channels.Get(got[0]); !ok {
		t.Errorf("reserved name %q is not a declared channel type", got[0])
	}

	// Callers get a fresh slice, so a careless caller cannot mutate the set.
	got[0] = "mutated"
	if again := channels.ReservedNames(); len(again) != 1 || again[0] != channels.TypeEmail {
		t.Errorf("ReservedNames() = %v after caller mutation, want [%q]", again, channels.TypeEmail)
	}
}
