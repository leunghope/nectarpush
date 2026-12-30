// Package http owns routing, middleware, sessions, rate limiting, error
// envelopes and request validation for the Go API.
//
// The package is named http after its directory; importers that also need
// the standard library package should alias it (for example
// `stdhttp "net/http"`) to keep both visible. The same alias is used inside
// this package.
package http

import (
	"database/sql"
	"errors"
	"sync"
	"time"

	stdhttp "net/http"

	"github.com/leunghope/nectarpush/apps/api-go/api"
)

// Config is the subset of process configuration the HTTP layer needs.
//
// Field names mirror the environment variables parsed by cmd/np so the same
// deployment inputs keep working after the Go service replaces the Node one.
type Config struct {
	// Version is the instance version supplied by the environment or build.
	Version string
	// Commit is GIT_COMMIT; empty renders as JSON null (Node parity).
	Commit string
	// DatabaseURL is the SQLite DSN (DATABASE_URL, e.g. file:/tmp/np.db).
	DatabaseURL string
	// SessionSecret, EncryptionKey and PublicBaseURL are consumed by the
	// session/cookie layer in T2.2 and kept here so NewServer stays a single
	// injection point for later tasks.
	SessionSecret string
	EncryptionKey string
	PublicBaseURL string
	// CORSOrigins is the comma-separated allowlist used by T2.7.
	CORSOrigins string
	// TrustProxy mirrors TRUST_PROXY (main.ts:56): when true, the leftmost
	// X-Forwarded-For hop is used as the rate-limit client key. Only enable it
	// behind a proxy that overwrites the header; the default is false so a
	// spoofed X-Forwarded-For cannot rotate buckets.
	TrustProxy bool
}

// Deps holds the process-wide dependencies handed to the HTTP layer.
//
// Later stages only add fields here (realtime hub, mailer, …) so the
// NewServer signature stays stable.
type Deps struct {
	Async *sync.WaitGroup
	// DB is the SQLite connection used by the health probe (and later by the
	// modules). It may be nil when DATABASE_URL is unset: health then reports
	// database=degraded instead of failing to start.
	DB *sql.DB
}

// Server implements api.StrictServerInterface in the domain-specific handlers_*.go files.
type Server struct {
	cfg       Config
	deps      Deps
	startedAt time.Time
}

// errNotImplemented is returned by every stub handler. The strict-server error
// hook translates it into the 501 envelope required by T2.1.
var errNotImplemented = errors.New("未实现")

// successEnvelope is the runtime success envelope measured on the Node
// service (stage-2 §0): {success, message, data}. The OpenAPI schemas for
// health/version omit message, but Node always emits it, and parity compares
// bodies verbatim, so responses are rendered through this type.
type successEnvelope struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Data    any    `json:"data"`
}

// errorEnvelope is the runtime failure envelope measured on the Node service
// (stage-2 §0): {success:false, message, code}. It is NOT {error:{...}} — the
// plan text in T2.5 is stale, stage-2 §0 is authoritative.
type errorEnvelope struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Code    string `json:"code"`
}

// writeJSON renders v through the shared envelope serializer so the staged
// responses (health, version) carry the Node byte contract: Content-Type
// "application/json; charset=utf-8" and no trailing newline. See
// writeEnvelopeJSON in envelope.go for the measured byte sizes.
//
// T2.9 note: this used to call json.Encoder.Encode directly, which appended
// "\n" and wrote a charset-less Content-Type; no caller relies on that, and
// WriteOK/WriteError are the preferred writers for new code.
func writeJSON(w stdhttp.ResponseWriter, status int, v any) error {
	return writeEnvelopeJSON(w, status, v)
}

// healthResponse implements api.HealthResponseObject so the strict wrapper can
// emit the Node runtime envelope instead of the narrower contract schema.
type healthResponse struct {
	data   api.HealthData
	engine string
}

// VisitHealthResponse renders the health envelope.
func (r healthResponse) VisitHealthResponse(w stdhttp.ResponseWriter) error {
	if r.engine != "" {
		w.Header().Set("X-NectarPush-Database-Engine", r.engine)
	}
	return writeJSON(w, stdhttp.StatusOK, successEnvelope{Success: true, Message: "", Data: r.data})
}

// versionResponse implements api.VersionResponseObject for the same reason.
type versionResponse struct {
	data api.VersionData
}

// VisitVersionResponse renders the version envelope.
func (r versionResponse) VisitVersionResponse(w stdhttp.ResponseWriter) error {
	return writeJSON(w, stdhttp.StatusOK, successEnvelope{Success: true, Message: "", Data: r.data})
}
