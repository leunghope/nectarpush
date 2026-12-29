package http

import (
	"io"
	stdhttp "net/http"
	"os"
	"strconv"
	"strings"
)

// This file transcribes @fastify/cors as registered by
// apps/api/src/main.ts:76-81:
//
//	await app.register(fastifyCors, {
//	  origin: corsOrigins.length > 0 ? corsOrigins : true,
//	  credentials: true,
//	});
//
// Every value below was measured against the real Node service on port 3100
// (CORS_ORIGINS unset = origin:true) and port 3200 (CORS_ORIGINS allowlist);
// the raw curl -i transcripts are stored in
// docs/qa-evidence/go-migration/t2.7-run.txt. The behaviours that are easy to
// get wrong and are therefore spelled out here:
//
//   - Vary: Origin is sent on *every* reply, including 404s and replies to
//     requests that carry no Origin header. @fastify/cors adds it because the
//     origin option is not a static string (index.js:addCorsHeadersHandler).
//   - Access-Control-Allow-Credentials: true is sent unconditionally, even
//     when the request Origin is not on the allowlist and even when there is
//     no Origin header at all (measured cases 5, A5, A6).
//   - Access-Control-Allow-Origin is the reflected request Origin in reflect
//     mode and in allowlist mode when it matches exactly. A miss writes no
//     header at all — the request still succeeds (no error status), which is
//     how @fastify/cors behaves.
//   - Preflight is OPTIONS + Origin + Access-Control-Request-Method. Missing
//     either header yields 400 text/plain "Invalid Preflight Request"
//     (strictPreflight default true), not the JSON envelope.
//   - Preflight success is 204 with Content-Length: 0,
//     Access-Control-Allow-Methods: "GET,HEAD,PUT,PATCH,POST,DELETE",
//     Access-Control-Allow-Headers echoing the request's
//     Access-Control-Request-Headers (omitted when absent) and no
//     Access-Control-Max-Age (the maxAge option is null).
//   - A "*" entry in CORS_ORIGINS is special-cased by the plugin into a static
//     origin option: Access-Control-Allow-Origin: * is sent on every reply and
//     Vary is not used (normalizeCorsOptions).

// corsAllowMethods is @fastify/cors defaultOptions.methods, verbatim (no
// spaces, uppercase) — measured on the wire in preflight replies.
const corsAllowMethods = "GET,HEAD,PUT,PATCH,POST,DELETE"

// invalidPreflightBody is the strictPreflight rejection body. Node answers
// 400 text/plain with exactly 25 bytes and no trailing newline.
const invalidPreflightBody = "Invalid Preflight Request"

const (
	corsHeaderAllowOrigin      = "Access-Control-Allow-Origin"
	corsHeaderAllowCredentials = "Access-Control-Allow-Credentials"
	corsHeaderAllowMethods     = "Access-Control-Allow-Methods"
	corsHeaderAllowHeaders     = "Access-Control-Allow-Headers"
	corsHeaderRequestMethod    = "Access-Control-Request-Method"
	corsHeaderRequestHeaders   = "Access-Control-Request-Headers"
	corsHeaderOrigin           = "Origin"
	corsHeaderVary             = "Vary"
)

// CORS wraps next with the CORS middleware, reading the CORS_ORIGINS allowlist
// from the process environment — the same variable apps/api/src/main.ts:72
// reads. Call it once when the handler tree is built.
//
// T2.9 wiring: use (*Server).corsMiddleware when Config is already available,
// which avoids a second environment read; both produce identical policies.
func CORS(next stdhttp.Handler) stdhttp.Handler {
	return CORSWithOrigins(parseOrigins(os.Getenv("CORS_ORIGINS")), next)
}

// CORSWithOrigins is the injectable form of CORS. An empty origins slice means
// "allow any origin and reflect it" (Node's origin:true), which is what the
// Node service does when CORS_ORIGINS is unset.
func CORSWithOrigins(origins []string, next stdhttp.Handler) stdhttp.Handler {
	policy := newCORSPolicy(origins)
	return stdhttp.HandlerFunc(func(w stdhttp.ResponseWriter, r *stdhttp.Request) {
		policy.apply(w, r)
		if r.Method == stdhttp.MethodOptions {
			// apply already wrote the preflight reply (or the strict 400);
			// OPTIONS never reaches the wrapped handler.
			return
		}
		next.ServeHTTP(w, r)
	})
}

// corsMiddleware is the exact shape of router.go's @hook: cors placeholder
// (`handler = corsMiddleware(s)(handler)`), so T2.9 only has to uncomment the
// line. It is a package-level function because method values cannot be called
// as corsMiddleware(s); (*Server).corsMiddleware reads the same Config.
func corsMiddleware(s *Server) func(stdhttp.Handler) stdhttp.Handler {
	return func(next stdhttp.Handler) stdhttp.Handler { return s.corsMiddleware(next) }
}

// corsMiddleware is the Config-bound flavour: it takes the allowlist from the
// parsed Config instead of re-reading the environment, and reads it per request
// (a slice copy, no mutable state).
func (s *Server) corsMiddleware(next stdhttp.Handler) stdhttp.Handler {
	return CORSWithOrigins(parseOrigins(s.cfg.CORSOrigins), next)
}

// parseOrigins splits CORS_ORIGINS the way main.ts:72-75 does:
//
//	(process.env.CORS_ORIGINS ?? '').split(',').map(trim).filter(Boolean)
//
// The result keeps input order and duplicates (Node does not deduplicate).
func parseOrigins(raw string) []string {
	parts := strings.Split(raw, ",")
	origins := make([]string, 0, len(parts))
	for _, part := range parts {
		if origin := strings.TrimSpace(part); origin != "" {
			origins = append(origins, origin)
		}
	}
	return origins
}

// corsPolicy is the immutable decision table derived from an allowlist.
type corsPolicy struct {
	// allowAny reflects any request Origin (Node origin:true).
	allowAny bool
	// wildcard is the CORS_ORIGINS=* case, which @fastify/cors rewrites into a
	// static "*" origin option: ACAO: * on every reply and no Vary: Origin.
	wildcard bool
	// origins is the explicit allowlist (exact, case-sensitive match).
	origins []string
}

func newCORSPolicy(origins []string) corsPolicy {
	policy := corsPolicy{allowAny: len(origins) == 0, origins: origins}
	for _, origin := range origins {
		if origin == "*" {
			policy.wildcard = true
			policy.allowAny = false
			break
		}
	}
	return policy
}

// apply writes the CORS response headers for r and, for preflight requests,
// terminates the response exactly like @fastify/cors.
func (p corsPolicy) apply(w stdhttp.ResponseWriter, r *stdhttp.Request) {
	h := w.Header()

	origin := r.Header.Get(corsHeaderOrigin)

	if p.wildcard {
		// Static origin option: no Vary, ACAO: * even without a request Origin.
		h.Set(corsHeaderAllowOrigin, "*")
	} else {
		// Non-static origin option → always Vary: Origin.
		addVary(h, corsHeaderOrigin)
		if origin != "" && (p.allowAny || p.allows(origin)) {
			h.Set(corsHeaderAllowOrigin, origin)
		}
	}

	// credentials: true — unconditional in @fastify/cors, including for
	// disallowed origins and origin-less requests (measured).
	h.Set(corsHeaderAllowCredentials, "true")

	if r.Method != stdhttp.MethodOptions {
		return
	}

	// strictPreflight: an OPTIONS request without Origin or without
	// Access-Control-Request-Method is not a preflight request at all.
	if origin == "" || r.Header.Get(corsHeaderRequestMethod) == "" {
		h.Set("Content-Type", "text/plain")
		h.Set("Content-Length", strconv.Itoa(len(invalidPreflightBody)))
		w.WriteHeader(stdhttp.StatusBadRequest)
		_, _ = io.WriteString(w, invalidPreflightBody)
		return
	}

	// allowedHeaders is null in main.ts, so the plugin echoes the request
	// header and registers Access-Control-Request-Headers in Vary even when
	// the request did not send it (measured case 23).
	addVary(h, corsHeaderRequestHeaders)
	if requestHeaders := r.Header.Get(corsHeaderRequestHeaders); requestHeaders != "" {
		h.Set(corsHeaderAllowHeaders, requestHeaders)
	}
	h.Set(corsHeaderAllowMethods, corsAllowMethods)
	h.Set("Content-Length", "0")
	w.WriteHeader(stdhttp.StatusNoContent)
}

func (p corsPolicy) allows(origin string) bool {
	for _, allowed := range p.origins {
		if allowed == origin {
			return true
		}
	}
	return false
}

// addVary appends field to the Vary header once, the way
// @fastify/cors/vary.js does (case-insensitive containment, ", " separator,
// "*" stays untouched).
func addVary(h stdhttp.Header, field string) {
	existing := h.Get(corsHeaderVary)
	if existing == "" {
		h.Set(corsHeaderVary, field)
		return
	}
	if existing == "*" {
		return
	}
	for _, part := range strings.Split(existing, ",") {
		if strings.EqualFold(strings.TrimSpace(part), field) {
			return
		}
	}
	h.Set(corsHeaderVary, existing+", "+field)
}
