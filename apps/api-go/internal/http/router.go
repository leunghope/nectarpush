// Package http owns routing, middleware, sessions, rate limiting, error
// envelopes and request validation for the Go API.
//
// The package is named http after its directory; importers that also need
// the standard library package should alias it (for example
// `stdhttp "net/http"`) to keep both visible. The same alias is used inside
// this package.
package http

import (
	"errors"
	"strings"
	"time"

	stdhttp "net/http"

	"github.com/leunghope/nectarpush/apps/api-go/api"
)

// NewServer wires the generated strict-server, the non-contract routes and the
// three whole-handler middleware into the process-wide HTTP handler.
//
// The request lifecycle reproduced from apps/api/src/main.ts (T2.9) is:
//
//	CORS (@fastify/cors, registered first)
//	  → rate limit (Fastify preHandler, shouldRateLimit)
//	    → session resolution (SessionGuard's cookie/Bearer lookup + D-02 gate)
//	      → contract route (401 when session-guarded and anonymous, then the
//	        strict handler)
//	      → static/SPA + JSON 404 for everything outside the contract
//
// CORS must be outermost so a 429 still carries the CORS headers, and so an
// OPTIONS preflight short-circuits before the limiter (Node's @fastify/cors
// answers preflight in an onRequest hook). Session must be innermost of the
// three: it is the only layer that touches the database for every /api call,
// and Node resolves the session inside the guard, after the preHandler.
func NewServer(cfg Config, deps Deps) stdhttp.Handler {
	if cfg.Version == "" {
		cfg.Version = "0.2.0" // parity with apps/api/src/common/app-version.ts
	}

	s := &Server{cfg: cfg, deps: deps, startedAt: time.Now()}
	// contractMux wraps net/http.ServeMux and folds the one ambiguous contract
	// pair (GET /api/messages/{id} vs {uuid}) into a Node-compatible dispatcher;
	// all other 66 operations mount on the standard ServeMux verbatim.
	mux := newContractMux()

	// Routing hook for the bare WebSocket upgrade. It is not an OpenAPI
	// operation, is never rate limited (ShouldRateLimit excludes /ws) and does
	// not resolve a session: T2.8 authenticates the token inside the upgrade.
	//
	// @hook: websocket
	mux.HandleFunc("/ws/client", s.handleWSClient)

	// withBodyShapeCheck is the Zod pipe's object-shape rule (JSON null) that
	// the generated binder cannot report: encoding/json decodes null into a
	// struct without an error. It is a per-operation middleware, i.e. it runs
	// after the session guard and after binding — the position Nest's pipe has.
	//
	// @hook: body-shape
	strict := api.NewStrictHandlerWithOptions(s, []api.StrictMiddlewareFunc{withBodyShapeCheck}, api.StrictHTTPServerOptions{
		RequestErrorHandlerFunc:  requestError,
		ResponseErrorHandlerFunc: responseError,
	})

	// sessionGuardMux decorates every generated contract route with the 401
	// that Node's per-controller SessionGuard raises before the controller
	// runs. It is part of the session hook: SessionMiddleware resolves the
	// actor (and enforces mustChangePassword → 403), but leaves the "no actor"
	// decision to the handler's RequireActor call — and the stage-2 handlers
	// are still 501 stubs, which would otherwise answer 401 as 501.
	//
	// Only contract routes go through this mux; unknown paths never match a
	// generated handler and fall through to the static catch-all below, which
	// keeps their JSON 404 envelope (e.g. GET /api/nope). Fastify's
	// exposeHeadRoutes dispatches HEAD to the GET controller, so HEAD borrows
	// the GET entry of sessionGuarded's public table.
	handler := api.HandlerWithOptions(strict, api.StdHTTPServerOptions{
		BaseRouter:       sessionGuardMux{mux},
		ErrorHandlerFunc: requestError,
		// The generated strict-server request objects carry path, query and body
		// only — never headers — so `Authorization: Bearer <push token>` would
		// otherwise be invisible to the push handlers (T3.1 G1: Node 200, Go
		// 401). Copying the raw header into the context is the single wiring
		// step internal/modules/push expects (WithPushAuthorization); the
		// middleware runs before the strict handler binds the request, so the
		// value is there when the handler reads it.
		//
		// withPushParamLimit is the outermost: Fastify's router rejects an
		// over-long {username} while matching the route, i.e. before anything
		// else runs, so it must answer before the header/query copies.
		//
		// withPushQuery captures the raw query for the same query/body merge
		// semantics as Node on both POST routes.
		//
		// @hook: push-authorization
		Middlewares: []api.MiddlewareFunc{withPushQuery, withPushAuthorization, withPushParamLimit},
	})

	// Static hook. StaticHandler already contains the "API prefix → JSON 404"
	// and "unknown non-API path → index.html" branches, so it replaces the old
	// `mux.HandleFunc("/", handleNotFound)` catch-all (registering both would
	// panic in Go 1.22+: duplicate "/" pattern). It is mounted on "/" rather
	// than "GET /" so unknown non-GET paths keep the package's JSON 404
	// envelope instead of ServeMux's plain-text 404; StaticHandler itself
	// rejects non-GET/HEAD with writeStaticNotFound.
	//
	// It must be registered after the contract routes; precedence is by pattern
	// specificity, not registration order, but keeping it last documents that
	// it is the fallback.
	//
	// @hook: static
	mux.HandleFunc("/", s.staticHandler().ServeHTTP)

	// Whole-handler middleware, applied inside-out: the last wrap is the
	// outermost layer. CORS → rate limit → session therefore means session is
	// applied first, CORS last.
	//
	// @hook: session
	handler = s.SessionMiddleware(handler) // T2.2 np_session + Bearer resolution, D-02 gate
	//
	// @hook: body-parse
	// Fastify's body-parse phase sits between the preHandler limiter and Nest's
	// guards: T3.12 measured that a malformed JSON body on an anonymous
	// POST /api/channels answers 400, not 401, and that a logged-in
	// must-change-password user with a malformed body answers 400, not 403.
	// The wrap therefore has to run before the session middleware.
	handler = withBodyParse(handler)
	//
	// @hook: rate-limit
	handler = rateLimitMiddleware(s)(handler) // T2.4 buckets incl. Retry-After, TRUST_PROXY-aware
	//
	// @hook: cors
	handler = corsMiddleware(s)(handler) // T2.7 CORS_ORIGINS allowlist + credentials
	//
	// @hook: events
	// SSE needs no extra route: GET /api/events is a generated contract route,
	// T2.8's SubscribeEvents streams through eventsResponse, and no timeout
	// middleware is installed anywhere, so the stream is never truncated here.

	return handler
}

// sessionGuardMux is the api.ServeMux the generated router mounts on. It wraps
// each contract handler with the session guard 401 (see NewServer) while
// leaving the embedded contractMux's routing and the message-id/uuid fold
// untouched.
type sessionGuardMux struct {
	*contractMux
}

// HandleFunc implements api.ServeMux. The guard runs before the generated
// strict wrapper, i.e. before request binding, which matches Nest: guards run
// before pipes, so an anonymous request with an invalid body answers 401 rather
// than 400.
func (m sessionGuardMux) HandleFunc(pattern string, handler func(stdhttp.ResponseWriter, *stdhttp.Request)) {
	inner := handler
	m.contractMux.HandleFunc(pattern, func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		if sessionGuarded(sessionGuardMethod(r.Method), r.URL.Path) {
			if _, ok := ActorFrom(r.Context()); !ok {
				WriteError(w, r, NewAPIError(CodeUnauthorized, ""))
				return
			}
		}
		inner(w, r)
	})
}

// sessionGuardMethod maps HEAD to GET because Fastify's exposeHeadRoutes (on by
// default) dispatches HEAD to the GET controller. sessionGuarded's public table
// is keyed by the controller's decorator, which for those routes is GET.
func sessionGuardMethod(method string) string {
	if method == stdhttp.MethodHead {
		return stdhttp.MethodGet
	}
	return method
}

// withPushAuthorization records the raw Authorization header on the request
// context. It is installed as a generated-operation middleware (see NewServer)
// and is the only place the header can enter the strict-server call chain: the
// generated request objects model path, query and body, not headers.
//
// The header is copied verbatim, so internal/modules/push keeps owning every
// rule: the case-insensitive Bearer scheme, and the body > query > Bearer token
// precedence. It must NOT be replaced by "reuse the token the session layer
// already resolved": a browser holding an np_session cookie would then satisfy
// the channel/user token that Node requires explicitly, silently bypassing
// Q-02/FR-042 for exactly the clients that carry the cookie.
//
// @hook: push-authorization
func withPushAuthorization(next stdhttp.Handler) stdhttp.Handler {
	return stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		next.ServeHTTP(w, r.WithContext(WithPushAuthorization(r.Context(), r.Header.Get("Authorization"))))
	})
}

// withPushParamLimit reproduces Fastify's maxParamLength routing rejection for
// the POST push routes when {username} exceeds maxParamLength (100).
//
// Node rejects the request while the router matches the path, so the handler
// never runs and the body is never parsed. The generated strict server binds
// the body first: POST /api/v1/push/{username} always binds a JSON body, so an
// empty or malformed body would answer 400 VALIDATION_FAILED before the
// handler's own overParamLimit check (which still covers the GET → SPA 404
// branch and the POST /push branch, where no Content-Type means no binding).
// Answering 414 here keeps the routing-before-parsing order that Node has.
//
// @hook: push-param-limit
func withPushParamLimit(next stdhttp.Handler) stdhttp.Handler {
	return stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		if r.Method == stdhttp.MethodPost {
			if username, ok := pushUsernameFromPath(r.URL.Path); ok && overParamLimit(username) {
				_ = pushURIErrorResponse{path: r.URL.Path}.write(w)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// pushUsernameFromPath extracts a single-segment {username} from the two push
// POST routes. Anything longer (a nested path, a trailing slash) is not this
// route and must keep flowing to the generated 404.
func pushUsernameFromPath(path string) (string, bool) {
	for _, prefix := range []string{"/push/", "/api/v1/push/"} {
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		username := path[len(prefix):]
		if username == "" || strings.Contains(username, "/") {
			return "", false
		}
		return username, true
	}
	return "", false
}

// responseError maps handler errors to the JSON error envelope. Stub handlers
// return errNotImplemented, which becomes the T2.1 501 contract; anything else
// is an internal error.
func responseError(w stdhttp.ResponseWriter, r *stdhttp.Request, err error) {
	if errors.Is(err, errNotImplemented) {
		WriteError(w, r, NewAPIErrorWithStatus(CodeInternalError, "未实现", stdhttp.StatusNotImplemented))
		return
	}
	logHTTPError("strict handler failed", r, err, stdhttp.StatusInternalServerError)
	WriteError(w, r, NewAPIError(CodeInternalError, "服务器内部错误"))
}

// handleNotFound renders the contract's JSON 404 envelope. It is no longer the
// "/" catch-all (the static handler owns that); it remains the 404 for the
// merged message dispatcher's invalid-key branch and for non-upgrade requests
// to /ws/client.
func handleNotFound(w stdhttp.ResponseWriter, r *stdhttp.Request) {
	WriteError(w, r, NewAPIError(CodeNotFound, "资源不存在"))
}
