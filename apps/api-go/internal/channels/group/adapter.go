// Package group is the 群组 channel adapter.
//
// Node counterpart: apps/api/src/channels/group/group.adapter.ts
// (GroupAdapter).
//
// The fan-out is not an adapter responsibility and never was: Node's
// DeliveryService detects `group` channels before resolving an adapter and
// delivers to each child channel itself (apps/api/src/modules/push/
// delivery.service.ts, deliverGroup). Its adapter therefore only answers one
// fixed failure when send() is reached by mistake (group.adapter.ts:31-34),
// and the same split already exists on the Go side:
//
//   - dispatch: internal/modules/push/delivery.go:442-480 (deliverGroup,
//     groupChildIDs at delivery.go:667-673);
//   - config validation: internal/modules/channels/validate.go:156-161
//     (case "group", allNumericIDs at validate.go:246-254);
//   - channel-test aggregation: internal/modules/channels/test.go
//     (testGroupChannel).
//
// So this package only reproduces send(). validateConfig has no counterpart in
// channels.Adapter — the Go contract has no validation method by design, and
// the module-level validator already owns that rule with its own test
// (internal/modules/channels/channels_test.go:621). Re-adding it here would
// create a second source of truth for the same Chinese error text.
package group

import (
	"context"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
)

// sendIsNotAdapterJob is the verbatim Node copy (group.adapter.ts:33). It is a
// programming-error signal, not a delivery failure a user can act on: reaching
// it means the caller bypassed the delivery pipeline's group fan-out.
const sendIsNotAdapterJob = "群组通道由发送管道直接扇出，不应调用 adapter.send"

// adapter implements channels.Adapter for the `group` channel type.
type adapter struct{}

// New returns the group adapter. The constructor is the registration contract:
// internal/modules/push/adapters.go calls it once (line 69).
func New() channels.Adapter { return adapter{} }

// Type implements channels.Adapter.
func (adapter) Type() string { return channels.TypeGroup }

// Send implements channels.Adapter by mirroring group.adapter.ts:31-34: the
// delivery core must fan out to the child channels before this point, so an
// actual call is reported as a failure instead of silently doing nothing.
func (adapter) Send(context.Context, map[string]string, channels.Message, channels.SendContext) channels.Result {
	return channels.Result{Success: false, Message: sendIsNotAdapterJob}
}
