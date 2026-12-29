// Package channels defines the push-channel adapter contract and the channel
// type metadata (descriptors served by GET /api/channels/types).
//
// Each channel type has its own subpackage under this directory
// (internal/channels/<type>/), exporting New() that returns the sender for that
// type; internal/modules/push/adapters.go assembles them into the registry the
// delivery core consumes. Keeping one package per type lets the stage-4 waves
// implement senders in parallel without touching a shared file.
//
// This is the transport-adapter layer. Channel administration CRUD lives in
// internal/modules/channels; keep the two layers separate.
package channels
