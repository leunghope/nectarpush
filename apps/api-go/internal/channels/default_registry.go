package channels

// Stage-4 registry surface.
//
// The senders themselves live in per-type subpackages under this directory
// (internal/channels/<type>/, each exporting New() channels.Adapter) and are
// assembled by push.DefaultRegistry in internal/modules/push/adapters.go. The
// assembler cannot live here: every adapter imports this package for the
// Adapter contract, and the email adapter needs the query handle from
// internal/db, so assembling them in package channels would be an import cycle.
// A per-type subpackage also gives each stage-4 wave its own directory, so
// implementing one sender never edits a file another wave is editing.
//
// What stays in this package is the metadata half — the ordered type list and
// the reserved channel names — which tests and callers can use without pulling
// in a sender. The source of truth for the order and the set is registry.go
// (`var registry`), which mirrors apps/api/src/channels/registry.ts:23-39.

// Types returns the channel type slugs in registry order — the same order as
// apps/api/src/channels/registry.ts:23-39. It is derived from the descriptor
// list, so adding or reordering a descriptor changes it automatically;
// TestRegistryOrder pins the result to the Node original.
func Types() []string {
	types := make([]string, 0, len(registry))
	for _, descriptor := range registry {
		types = append(types, descriptor.Type)
	}
	return types
}

// ReservedNames returns the channel *names* users may not take, mirroring
// RESERVED_CHANNEL_NAMES in apps/api/src/channels/registry.ts:52. The name
// "email" belongs to the built-in mailbox channel (/push/{username} resolves it
// to the account's email channel), so a custom channel may not shadow it; a
// channel of type email is still allowed to be named "email".
//
// internal/modules/channels derives its membership set from this function
// (service.go reservedChannelNames), so the reserved-name rule has one source.
func ReservedNames() []string {
	return []string{TypeEmail}
}
