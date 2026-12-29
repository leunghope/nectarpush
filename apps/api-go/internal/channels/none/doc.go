// Package none is the 不推送 (store only, never send anywhere) channel type.
//
// Node counterpart: apps/api/src/channels/none/none.adapter.ts (NoneAdapter).
//
// This package intentionally holds no sender. Unlike the other 15 channel
// types, `none` was already implemented in Go before stage 4, in the push
// module:
//
//   - apps/api-go/internal/modules/push/adapters.go:24-44 — the adapter itself
//     (NoneAdapter: Type() "none", Send() always succeeds with 已入库（不推送）);
//   - apps/api-go/internal/modules/push/adapters.go:70 — registered in
//     DefaultRegistry as channels.TypeNone;
//   - apps/api-go/internal/modules/channels/validate.go:153-155 — the
//     validateConfig counterpart (always valid);
//   - apps/api-go/internal/channels/registry.go:553-572 — the descriptor
//     (display name 不推送, hidden, capabilities, guide).
//
// That implementation is already the faithful port: it matches
// none.adapter.ts:19 (`validateConfig` → always valid) and none.adapter.ts:21-23
// (`send` → `{ success: true, message: '已入库（不推送）' }`) line for line, and
// it is covered by the push module's own tests
// (internal/modules/push/email_test.go:182 TestNoneAdapter).
//
// Re-declaring the same three-line sender here would create a second source of
// truth for one Chinese string and one registration, with no behavioural gain.
// Importing the push module from a channel package would be worse: it inverts
// the layering (adapters must not depend on the delivery module) and would turn
// the obvious stage-4 cleanup — registering `none.New()` from
// internal/modules/push/adapters.go — into an import cycle.
//
// So this package deliberately stays a documented forwarder: it exists to mark
// the ownership boundary, and none_test.go pins the reused implementation
// against the Node copy. If a later stage moves NoneAdapter into this package,
// only internal/modules/push/adapters.go has to change (its doc comment already
// anticipates that: "Stage 4 may move it next to the other senders unchanged").
package none
