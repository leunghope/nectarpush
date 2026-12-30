// Package oauth implements the OAuth2/OIDC half of the Go migration
// (stage 3, T3.5): provider metadata, OIDC discovery, the authorize redirect,
// the callback state machine and the account-binding writes.
//
// Node sources of truth:
//   - apps/api/src/modules/oauth/providers.ts      (metadata + wire helpers)
//   - apps/api/src/modules/oauth/discovery.ts      (URL normalisation + discovery)
//   - apps/api/src/modules/auth/auth.service.ts    (list/get/build/fetch/login/bind)
//   - apps/api/src/modules/auth/auth.controller.ts (providers/start/callback)
//
// The package never writes HTTP itself: internal/http renders the responses so
// api/openapi.gen.go stays the contract authority. Nothing here logs a client
// secret or an access token — failures carry only the messages the Node code
// already puts on the wire.
package oauth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/public"
)

// Contract error codes this package can raise
// (apps/api/src/common/errors.ts:4-30, mirrored by internal/http/errors.go).
const (
	CodeValidationFailed       = "VALIDATION_FAILED"
	CodeOAuthProviderNotConfig = "OAUTH_PROVIDER_NOT_CONFIGURED"
	CodeOAuthAlreadyBound      = "OAUTH_ALREADY_BOUND"
	CodeOAuthDiscoveryFailed   = "OAUTH_DISCOVERY_FAILED"
	CodeUnauthorized           = "UNAUTHORIZED"
	CodeForbidden              = "FORBIDDEN"
	CodeUserDisabled           = "USER_DISABLED"
	CodeUserNotFound           = "USER_NOT_FOUND"
	CodeDuplicateName          = "DUPLICATE_NAME"
)

// optionBoolTrue is the only value OptionsService.getBool accepts
// (`get(key) === 'true'`).
const optionBoolTrue = "true"

// stateTTL matches the 10 minute window in AuthService.buildAuthorizeUrl.
const stateTTL = 10 * time.Minute

// ErrNoDatabase is returned when the service was built without a handle.
var ErrNoDatabase = errors.New("oauth: database not configured")

// Error is an OAuth-domain failure carrying a contract error code and the
// Chinese message Node puts on the wire. It deliberately does not depend on
// internal/http (which imports this package) — the handler converts it.
type Error struct {
	Code    string
	Message string
}

// Error implements error.
func (e *Error) Error() string { return e.Message }

// NewError builds an *Error.
func NewError(code, message string) *Error {
	return &Error{Code: code, Message: message}
}

// CodeOf reports the contract code carried by err, if any.
func CodeOf(err error) (string, bool) {
	var target *Error
	if errors.As(err, &target) {
		return target.Code, true
	}
	return "", false
}

// Service is the shared OAuth service. Every HTTP request builds one; the only
// cross-request state (the single-use `state` map) lives in a package store,
// exactly like AuthService's private Map in Nest.
type Service struct {
	database *sql.DB
	states   *StateStore
	client   *http.Client
	now      func() time.Time
}

// New builds the service bound to the given database.
func New(database *sql.DB) *Service {
	return &Service{
		database: database,
		states:   defaultStates,
		client:   defaultHTTPClient,
		now:      time.Now,
	}
}

// WithStates overrides the state store (tests).
func (s *Service) WithStates(states *StateStore) *Service {
	clone := *s
	clone.states = states
	return &clone
}

// WithHTTPClient overrides the outbound client (tests, future TLS pinning).
func (s *Service) WithHTTPClient(client *http.Client) *Service {
	clone := *s
	clone.client = client
	return &clone
}

// WithClock overrides the clock (tests).
func (s *Service) WithClock(now func() time.Time) *Service {
	clone := *s
	clone.now = now
	return &clone
}

// Settings is a snapshot of the Option table resolved the way
// apps/api/src/modules/options/options.service.ts resolves it:
//
//	get(key)     = cache.get(key) ?? DEFAULT_OPTIONS[key] ?? ''
//	getBool(key) = get(key) === 'true'
//
// A stored row wins even when it is the empty string (Node's `??` only falls
// through on undefined), so public.Defaults is copied first and every row
// overwrites it.
type Settings struct {
	values map[string]string
}

// Get mirrors OptionsService.get.
func (s Settings) Get(key string) string {
	if value, ok := s.values[key]; ok {
		return value
	}
	return public.Defaults[key]
}

// Bool mirrors OptionsService.getBool.
func (s Settings) Bool(key string) bool {
	return s.Get(key) == optionBoolTrue
}

// LoadSettings reads the whole Option table (one SELECT) over public.Defaults.
func (s *Service) LoadSettings(ctx context.Context) (Settings, error) {
	if s.database == nil {
		return Settings{}, ErrNoDatabase
	}
	values := make(map[string]string, len(public.Defaults))
	for key, value := range public.Defaults {
		values[key] = value
	}
	rows, err := db.ForDB(s.database).ListOptions(ctx)
	if err != nil {
		return Settings{}, err
	}
	for _, row := range rows {
		values[row.Key] = row.Value
	}
	return Settings{values: values}, nil
}

// PublicBase mirrors OptionsService.publicBase(): the stored ServerAddress
// wins, then PUBLIC_BASE_URL, then http://127.0.0.1:PORT (apps/api/src/common/http-base.ts).
func PublicBase(settings Settings) string {
	normalize := func(value string) string {
		return strings.TrimRight(strings.TrimSpace(value), "/")
	}
	if address := normalize(settings.Get("ServerAddress")); isHTTPURL(address) {
		return address
	}
	if env := normalize(os.Getenv("PUBLIC_BASE_URL")); isHTTPURL(env) {
		return env
	}
	fallback := os.Getenv("PUBLIC_BASE_URL")
	if fallback == "" {
		port := os.Getenv("PORT")
		if port == "" {
			port = "3000"
		}
		fallback = "http://127.0.0.1:" + port
	}
	return strings.TrimRight(fallback, "/")
}

// CallbackURL mirrors OptionsService.oauthCallbackUrl: the redirect URI the
// provider was registered with must be stable across restarts.
func (s *Service) CallbackURL(ctx context.Context, providerID string) (string, error) {
	settings, err := s.LoadSettings(ctx)
	if err != nil {
		return "", err
	}
	return callbackURL(settings, providerID), nil
}

func callbackURL(settings Settings, providerID string) string {
	return PublicBase(settings) + "/api/auth/oauth/" + encodeURIComponent(providerID) + "/callback"
}

// randomToken mirrors apps/api/src/common/crypto.ts:117
// randomToken(bytes) = randomBytes(bytes).toString('hex').
func randomToken(size int) (string, error) {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// encodeURIComponent mirrors the JS builtin for the characters that can show
// up in a provider id (unreserved marks: A-Za-z0-9 - _ . ! ~ * ' ( )).
func encodeURIComponent(value string) string {
	const hexDigits = "0123456789ABCDEF"
	var builder strings.Builder
	builder.Grow(len(value))
	for i := 0; i < len(value); i++ {
		ch := value[i]
		switch {
		case 'a' <= ch && ch <= 'z', 'A' <= ch && ch <= 'Z', '0' <= ch && ch <= '9':
			builder.WriteByte(ch)
		case ch == '-', ch == '_', ch == '.', ch == '!', ch == '~', ch == '*', ch == '\'', ch == '(', ch == ')':
			builder.WriteByte(ch)
		default:
			builder.WriteByte('%')
			builder.WriteByte(hexDigits[ch>>4])
			builder.WriteByte(hexDigits[ch&0x0f])
		}
	}
	return builder.String()
}
