// Realtime contract handlers.
//
// Covers GET /api/events (SSE); the bare /ws/client route has no generated
// method and is mounted by the router hook (see events.go / RealtimeHandler).
//
// This file was the T2.1 stub until T2.8 implemented the endpoint; the name is
// kept so the parallel stage-3 module split (T2.10) does not have to change.
// The protocol lives in internal/realtime; events.go builds the streaming
// response and applies the session checks. Do not edit api/openapi.gen.go by
// hand.
package http

import (
	"context"

	"github.com/leunghope/nectarpush/apps/api-go/api"
)

// SubscribeEvents subscribes the current session to the SSE stream
// (apps/api/src/realtime/events.controller.ts:11-31).
//
// It never returns an error: authentication failures are encoded as a
// SubscribeEventsResponseObject that writes the standard JSON envelope, and a
// streaming failure is the client disconnecting.
func (s *Server) SubscribeEvents(ctx context.Context, _ api.SubscribeEventsRequestObject) (api.SubscribeEventsResponseObject, error) {
	return s.eventsResponse(ctx), nil
}
