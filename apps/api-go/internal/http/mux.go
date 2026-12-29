package http

import (
	stdhttp "net/http"
	"regexp"
)

// The contract models GET /api/messages/{id} and GET /api/messages/{uuid} as
// two operations, but they are the same route shape: docs/openapi.yaml itself
// documents that the Node service merges them (numeric segment → session-
// guarded detail, 32-char hex → public view, anything else → 404). Go's
// net/http ServeMux panics when two patterns match the same request shape,
// which is exactly this pair, so the generated std-http mux cannot be used
// verbatim.
//
// contractMux keeps the standard library ServeMux for the other 66 operations
// and folds the two conflicting GETs into one dispatcher that replicates the
// Node branch logic:
//   - /^[0-9a-f]{32}$/ (lowercase hex uuid)  → GetPublicMessage
//   - /^\d+$/           (numeric id)        → GetMessage
//   - otherwise                             → JSON 404 envelope
//
// Everything else is delegated untouched, so the generated wrapper methods
// remain the single source of route registration (68 operations mounted).
var (
	numericMessageKey = regexp.MustCompile(`^\d+$`)
	uuidMessageKey    = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

type contractMux struct {
	inner *stdhttp.ServeMux

	messageByID   func(stdhttp.ResponseWriter, *stdhttp.Request)
	messageByUUID func(stdhttp.ResponseWriter, *stdhttp.Request)

	messageMerged bool
}

func newContractMux() *contractMux {
	return &contractMux{inner: stdhttp.NewServeMux()}
}

// HandleFunc implements the api.ServeMux interface consumed by
// api.HandlerWithOptions. The two message GETs are held back until both are
// known, then registered as one disambiguating pattern.
func (m *contractMux) HandleFunc(pattern string, handler func(stdhttp.ResponseWriter, *stdhttp.Request)) {
	switch pattern {
	case "GET /api/messages/{id}":
		m.messageByID = handler
	case "GET /api/messages/{uuid}":
		m.messageByUUID = handler
	default:
		m.inner.HandleFunc(pattern, handler)
		return
	}

	if m.messageByID != nil && m.messageByUUID != nil && !m.messageMerged {
		m.messageMerged = true
		m.inner.HandleFunc("GET /api/messages/{id}", m.dispatchMessage)
	}
}

func (m *contractMux) ServeHTTP(w stdhttp.ResponseWriter, r *stdhttp.Request) {
	m.inner.ServeHTTP(w, r)
}

func (m *contractMux) dispatchMessage(w stdhttp.ResponseWriter, r *stdhttp.Request) {
	key := r.PathValue("id")
	switch {
	case uuidMessageKey.MatchString(key):
		// The generated wrapper reads PathValue("uuid"); the wildcard name in
		// the registered pattern is "id", so hand the segment over under the
		// name the strict handler expects.
		r.SetPathValue("uuid", key)
		m.messageByUUID(w, r)
	case numericMessageKey.MatchString(key):
		m.messageByID(w, r)
	default:
		handleNotFound(w, r)
	}
}
