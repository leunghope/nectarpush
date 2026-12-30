package http

// Realtime wiring (SSE + WebSocket) for stage 2, task T2.8.
//
// Two endpoints, both transcribed from the Node backend:
//
//   GET /api/events      Server-Sent Events; the console subscribes once and
//                        receives message.created / delivery.updated frames
//                        (apps/api/src/realtime/events.controller.ts:8-31).
//   GET /ws/client       bare WebSocket upgrade, outside /api and outside the
//                        generated operation set; credentials travel in the
//                        query string (apps/api/src/realtime/ws-server.ts:31-95).
//
// This file only bridges HTTP concerns to internal/realtime: session actors for
// SSE, the database-backed handshake authenticator for WebSocket. The protocol
// itself (frame formats, hub registry, keepalive) lives in internal/realtime.
//
// Wiring for T2.9, one line under router.go's "@hook: websocket" marker:
//
//	mux.Handle("/ws/client", s.RealtimeHandler())
//
// SSE needs no route of its own: GET /api/events is a generated operation, and
// SubscribeEvents below returns the streaming response object, so the endpoint
// becomes live as soon as the session middleware populates the request actor
// (stage 2 task T2.2). Until then ActorFrom fails and the endpoint answers 401,
// which is the correct unauthenticated answer rather than a 501 stub.

import (
	"context"
	stdhttp "net/http"
	"strings"

	"github.com/leunghope/nectarpush/apps/api-go/api"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/realtime"
)

// sseResponse is the SubscribeEventsResponseObject that streams events. The
// generated api.SubscribeEvents200TexteventStreamResponse only sets
// "Content-Type: text/event-stream" and io.Copy's a pre-built reader, which
// cannot express a long-lived stream nor the Node response headers
// (events.controller.ts:19-24). Implementing the interface keeps full control
// of the writer while staying inside the strict handler contract.
type sseResponse struct {
	ctx    context.Context
	hub    *realtime.Hub
	userID int64
}

// VisitSubscribeEventsResponse streams until the client disconnects. A failed
// write only means the console went away: ServeSSE has already removed the
// subscriber, and returning nil prevents the strict handler from attempting a
// JSON error envelope on a response that is already committed as event-stream.
func (r sseResponse) VisitSubscribeEventsResponse(w stdhttp.ResponseWriter) error {
	_ = r.hub.ServeSSE(r.ctx, w, r.userID)
	return nil
}

// sseErrorResponse answers SubscribeEvents with the standard JSON error
// envelope (401 when the session is missing/expired, 403 when the user is
// disabled or must change the password). It mirrors the SessionGuard applied to
// the Node controller (events.controller.ts:12).
type sseErrorResponse struct {
	err *APIError
}

// VisitSubscribeEventsResponse writes the error envelope.
func (r sseErrorResponse) VisitSubscribeEventsResponse(w stdhttp.ResponseWriter) error {
	WriteError(w, nil, r.err)
	return nil
}

// eventsResponse builds the SSE response object for the current actor. The
// checks are the ones RequireActor performs (internal/http/session.go), reused
// here because the actor is already in the context when the generated handler
// runs.
func (s *Server) eventsResponse(ctx context.Context) api.SubscribeEventsResponseObject {
	actor, ok := ActorFrom(ctx)
	if !ok {
		return sseErrorResponse{err: NewAPIError(CodeUnauthorized, "")}
	}
	if actor.Status == "disabled" {
		return sseErrorResponse{err: NewAPIError(CodeUserDisabled, "")}
	}
	if actor.MustChangePassword {
		return sseErrorResponse{err: NewAPIError(CodePasswordChangeRequired, "")}
	}
	return sseResponse{ctx: ctx, hub: realtime.Default(), userID: actor.ID}
}

// RealtimeHandler returns the bare /ws/client handler. T2.9 mounts it as
//
//	mux.Handle("/ws/client", s.RealtimeHandler())
//
// A net/http.Handler (rather than a bare func) so it can be swapped for a
// middleware-wrapped variant without touching the router again.
func (s *Server) RealtimeHandler() stdhttp.Handler {
	return stdhttp.HandlerFunc(s.handleWSClient)
}

// handleWSClient serves the WebSocket upgrade for /ws/client.
//
// Node only takes over upgrade requests (ws-server.ts:31-37); a plain GET to the
// same path falls through to the HTTP router and gets the JSON 404 envelope. The
// net/http mux has no such fall-through once the path is mounted, so the
// behaviour is reproduced here explicitly.
func (s *Server) handleWSClient(w stdhttp.ResponseWriter, r *stdhttp.Request) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		handleNotFound(w, r)
		return
	}
	hub := realtime.Default()
	var authenticator realtime.ClientAuthenticator
	if s.deps.DB != nil {
		// Decrypt is internal/http's crypto helper; it is passed in as a func so
		// internal/realtime does not import this package (import cycle).
		authenticator = realtime.NewDBAuthenticator(db.ForDB(s.deps.DB), Decrypt)
	}
	hub.ServeWS(w, r, realtime.WSOptions{
		Authenticator: authenticator,
		PingInterval:  realtime.DefaultPingInterval,
		PongTimeout:   realtime.DefaultPongTimeout,
	})
}
