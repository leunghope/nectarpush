// Package options implements the system-settings surface of the Go API
// (T3.9): the Option key/value table, the OAuth2 provider JSON transform and
// the two OAuth2 helper endpoints that live under /api/options.
//
// The reference implementation is NestJS:
//
//	apps/api/src/modules/options/options.controller.ts
//	apps/api/src/modules/options/options.service.ts
//	apps/api/src/modules/oauth/providers.ts (normalize/merge/redact)
//	apps/api/src/modules/oauth/discovery.ts (hydrateDiscovery)
//
// Observable behaviour is reproduced byte for byte: the 21-item default list
// ordering, the `…Enabled`-is-not-sensitive rule, the `token|secret|password`
// masking rule, `configured`, the provider redaction JSON key order measured
// against Node, and the Chinese business copy. Chinese strings are duplicated
// from the Node source rather than invented.
//
// No cache: Node keeps the Option table in an in-memory Map (loaded on module
// init, updated on every set) because the SMTP holder needs it. Go reads the
// table per request (SetMaxOpenConns(1) makes that cheap and always fresh), so
// there is nothing to invalidate — see internal/modules/options/options.go for
// the SMTP note.
package options

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"sort"
	"strings"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/oauth"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/public"
)

// Contract error codes reused by this module (apps/api/src/common/errors.ts).
const (
	CodeValidationFailed  = "VALIDATION_FAILED"
	CodeDependencyMissing = "DEPENDENCY_MISSING"
	CodeForbidden         = "FORBIDDEN"
)

// oauthProvidersKey is the one key whose stored value is a JSON document and
// therefore goes through normalize/merge/redact instead of plain echo.
const oauthProvidersKey = "OAuth2Providers"

// sensitiveKeyPattern mirrors isSensitiveKey's /token|secret|password/i.
var sensitiveKeyPattern = regexp.MustCompile(`(?i)token|secret|password`)

// httpURLPattern mirrors isHttpUrl: /^https?:\/\/\S+$/i.
var httpURLPattern = regexp.MustCompile(`(?i)^https?://\S+$`)

// Error is the module-level business error: contract code, Chinese wire
// message and the optional Zod-style details payload.
type Error struct {
	Code    string
	Message string
	Details any
}

// Error implements error. The text is for logs; Message is the wire value.
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

// AsError unwraps a *Error from err.
func AsError(err error) (*Error, bool) {
	var target *Error
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}

// newError builds a plain business error.
func newError(code, message string) *Error {
	return &Error{Code: code, Message: message}
}

// fromOAuthError converts the oauth module's error into this module's error so
// the handler renders it through one code path. Discovery failures carry
// OAUTH_DISCOVERY_FAILED, invalid discovery URLs VALIDATION_FAILED.
func fromOAuthError(err error) *Error {
	var target *oauth.Error
	if errors.As(err, &target) {
		return &Error{Code: target.Code, Message: target.Message}
	}
	return newError(CodeValidationFailed, err.Error())
}

// RequireRoot mirrors the controller's `@Roles('root')`: every endpoint in this
// module is root-only, and any other authenticated role gets 403 FORBIDDEN with
// the guard's copy ("无权执行该操作"). Anonymous requests never reach a handler
// (the session middleware answers 401 first).
func RequireRoot(role string) *Error {
	if role == "root" {
		return nil
	}
	return newError(CodeForbidden, "无权执行该操作")
}

// Config carries the process-level values the settings service needs.
type Config struct {
	// PublicBaseURL is PUBLIC_BASE_URL (already trimmed) — the second level of
	// the publicBase() precedence chain.
	PublicBaseURL string
}

// Service is the settings use case. It is built per request (like every other
// stage-3 module) and holds only the database handle plus Config.
type Service struct {
	queries db.Querier
	cfg     Config
}

// New builds a Service bound to database.
func New(database *sql.DB, cfg Config) *Service {
	return &Service{queries: db.ForDB(database), cfg: cfg}
}

// Item is one row of GET /api/options. Field order matches the measured Node
// payload: key, value, sensitive, configured.
type Item struct {
	Key        string `json:"key"`
	Value      string `json:"value"`
	Sensitive  bool   `json:"sensitive"`
	Configured bool   `json:"configured"`
}

// List is the GET /api/options data block.
type List struct {
	Items []Item `json:"items"`
}

// Base is GET /api/options/oauth2/callback's payload.
type Base struct {
	BaseURL string `json:"base_url"`
	Source  string `json:"source"`
}

// All renders every known option: the union of public.Defaults and the stored
// rows, sorted by key, with sensitive values masked and OAuth2Providers
// redacted. Mirrors OptionsService.all().
func (s *Service) All(ctx context.Context) (List, error) {
	rows, err := s.queries.ListOptions(ctx)
	if err != nil {
		return List{}, err
	}
	stored := make(map[string]string, len(rows))
	for _, row := range rows {
		stored[row.Key] = row.Value
	}
	keys := make([]string, 0, len(public.Defaults)+len(stored))
	for key := range public.Defaults {
		keys = append(keys, key)
	}
	for key := range stored {
		if _, ok := public.Defaults[key]; !ok {
			keys = append(keys, key)
		}
	}
	// Node's [...keys].sort() orders by UTF-16 code unit; sort.Strings compares
	// UTF-8 bytes. Both agree on the ASCII/Chinese keys this table holds (the
	// only divergence possible is a key mixing BMP text with astral characters).
	sort.Strings(keys)

	items := make([]Item, 0, len(keys))
	for _, key := range keys {
		raw, ok := stored[key]
		if !ok {
			raw = public.Defaults[key]
		}
		items = append(items, itemFor(key, raw))
	}
	return List{Items: items}, nil
}

// itemFor renders one option the way Node's all() does. Split out so the
// redaction rules stay testable without a database.
func itemFor(key, raw string) Item {
	if key == oauthProvidersKey {
		return Item{Key: key, Value: redactProvidersJSON(raw), Sensitive: false, Configured: true}
	}
	sensitive := isSensitiveKey(key)
	value := raw
	configured := true
	if sensitive {
		// Sensitive values are never echoed; `configured` still reports whether
		// a non-empty value is stored (measured: SMTPToken false → true after a
		// successful set).
		value = ""
		configured = raw != ""
	}
	return Item{Key: key, Value: value, Sensitive: sensitive, Configured: configured}
}

// isBooleanKey mirrors isBooleanKey: `…Enabled` switches are echoed verbatim.
func isBooleanKey(key string) bool {
	return strings.HasSuffix(key, "Enabled")
}

// isSensitiveKey mirrors isSensitiveKey: boolean switches are never secrets.
func isSensitiveKey(key string) bool {
	if isBooleanKey(key) {
		return false
	}
	return sensitiveKeyPattern.MatchString(key)
}

// Get returns one option with the DEFAULT_OPTIONS fallback chain
// (stored → public.Defaults → "").
func (s *Service) Get(ctx context.Context, key string) (string, error) {
	settings, err := s.settings(ctx)
	if err != nil {
		return "", err
	}
	return settings[key], nil
}

// settings loads the Option table over public.Defaults. Keys missing from both
// map to "" (Node's `?? ""` tail).
func (s *Service) settings(ctx context.Context) (map[string]string, error) {
	rows, err := s.queries.ListOptions(ctx)
	if err != nil {
		return nil, err
	}
	values := make(map[string]string, len(public.Defaults)+len(rows))
	for key, value := range public.Defaults {
		values[key] = value
	}
	for _, row := range rows {
		values[row.Key] = row.Value
	}
	return values, nil
}

// Set mirrors OptionsService.set(): dependency gate, provider transform, then a
// single upsert. Unknown keys are accepted (measured: NoSuchKey persisted).
func (s *Service) Set(ctx context.Context, key, value string) error {
	if err := s.assertDependencies(ctx, key, value); err != nil {
		return err
	}
	if key == oauthProvidersKey {
		prepared, err := s.prepareProviders(ctx, value)
		if err != nil {
			return err
		}
		value = prepared
	}
	return s.queries.UpsertOption(ctx, db.UpsertOptionParams{Key: key, Value: value})
}

// assertDependencies mirrors assertDependencies: enabling a switch that needs a
// configured backend answers 422 DEPENDENCY_MISSING before anything is stored.
func (s *Service) assertDependencies(ctx context.Context, key, value string) error {
	if value != "true" {
		return nil
	}
	switch key {
	case "EmailVerificationEnabled":
		settings, err := s.settings(ctx)
		if err != nil {
			return err
		}
		if settings["SMTPServer"] == "" || settings["SMTPAccount"] == "" {
			return newError(CodeDependencyMissing, "开启邮箱验证前需先配置 SMTP 发信服务")
		}
	case "TurnstileCheckEnabled":
		settings, err := s.settings(ctx)
		if err != nil {
			return err
		}
		if settings["TurnstileSiteKey"] == "" || settings["TurnstileSecretKey"] == "" {
			return newError(CodeDependencyMissing, "开启 Turnstile 前需先填写 SiteKey 与 SecretKey")
		}
	}
	return nil
}

// PublicBase mirrors publicBase(): ServerAddress → PUBLIC_BASE_URL → serverBase,
// each trimmed and stripped of trailing slashes, and only when it is a real
// http(s) URL. The source label is what the settings UI shows.
func (s *Service) PublicBase(ctx context.Context) (Base, error) {
	settings, err := s.settings(ctx)
	if err != nil {
		return Base{}, err
	}
	if address := normalizeBase(settings["ServerAddress"]); isHTTPURL(address) {
		return Base{BaseURL: address, Source: "server_address"}, nil
	}
	if env := normalizeBase(s.cfg.PublicBaseURL); isHTTPURL(env) {
		return Base{BaseURL: env, Source: "public_base_url"}, nil
	}
	return Base{BaseURL: serverBase(s.cfg.PublicBaseURL), Source: "fallback"}, nil
}

// normalizeBase mirrors the normalize helper: trim, then strip every trailing
// slash.
func normalizeBase(value string) string {
	return strings.TrimRight(strings.TrimSpace(value), "/")
}

// isHTTPURL mirrors isHttpUrl.
func isHTTPURL(value string) bool {
	return httpURLPattern.MatchString(value)
}

// Discover mirrors POST /api/options/oauth2/discover: the oauth module owns the
// network call and the document mapping, this wrapper only converts the error
// shape.
func (s *Service) Discover(ctx context.Context, rawURL string) (oauth.DiscoveryResult, error) {
	result, err := oauth.DiscoverOIDC(ctx, rawURL, nil)
	if err != nil {
		return oauth.DiscoveryResult{}, fromOAuthError(err)
	}
	// Node always emits arrays for these two members; the oauth module leaves
	// them nil when the document omits them.
	if result.ScopesSupported == nil {
		result.ScopesSupported = []string{}
	}
	if result.Warnings == nil {
		result.Warnings = []string{}
	}
	return result, nil
}
