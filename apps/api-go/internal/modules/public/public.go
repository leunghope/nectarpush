// Package public answers the login-free endpoints the SPA calls on first
// paint: GET /api/public/about|announcement|footer|branding|turnstile-sitekey.
//
// Authority is the NestJS controller
// apps/api/src/modules/public/public.controller.ts together with the Option
// cache in apps/api/src/modules/options/options.service.ts. Every value is read
// from the Option key/value table and resolved exactly like
// OptionsService.get: `cache.get(key) ?? DEFAULT_OPTIONS[key] ?? ”`, so a
// missing row and a row holding an empty string both fall back to the default.
//
// Only these public keys are ever read here — About, Notice, Footer,
// SystemName, SiteEnglishName, SiteIcon, TurnstileCheckEnabled,
// TurnstileSiteKey. The sensitive keys the admin endpoints manage
// (TurnstileSecretKey, SMTPToken, …) are deliberately absent from this package,
// which is the same implicit allow-list the Node controller relies on.
package public

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// Site branding defaults, also used as DEFAULT_OPTIONS entries below. The
// branding controller hardcodes the same two literals
// (apps/api/src/modules/public/public.controller.ts:22-26).
const (
	defaultSiteName   = "蜂鸟推送"
	defaultSiteNameEn = "NectarPush"
)

// Defaults is a verbatim copy of DEFAULT_OPTIONS in
// apps/api/src/modules/options/options.service.ts (the OptionsService map).
// Keep it byte-identical: it is what makes a fresh database answer like a fresh
// Node install, and the admin module (stage 3) is expected to reuse it.
var Defaults = map[string]string{
	"SystemName":                defaultSiteName,
	"SiteEnglishName":           defaultSiteNameEn,
	"SiteIcon":                  "",
	"ServerAddress":             "",
	"RegisterEnabled":           "true",
	"PasswordLoginEnabled":      "true",
	"EmailVerificationEnabled":  "false",
	"MessagePersistenceEnabled": "true",
	"MessageRenderEnabled":      "true",
	"SMTPServer":                "",
	"SMTPAccount":               "",
	"SMTPPort":                  "465",
	"SMTPToken":                 "",
	"OAuth2Providers":           "[]",
	"TurnstileCheckEnabled":     "false",
	"TurnstileSiteKey":          "",
	"TurnstileSecretKey":        "",
	"Notice":                    "",
	"About":                     "",
	"Footer":                    "",
	"HomePageLink":              "",
}

// ErrNoDatabase is returned when the service was built without a connection
// (DATABASE_URL unset). Node cannot boot without a database; the Go service
// keeps /api/health alive on purpose, so the public endpoints surface the
// broken dependency as a 500 instead of inventing empty branding that would
// make the SPA render placeholder content.
var ErrNoDatabase = errors.New("public: database not configured")

// Service resolves the public endpoints from the Option table.
type Service struct {
	database *sql.DB
}

// New builds a Service over the shared connection. database may be nil when
// DATABASE_URL is unset; every endpoint then reports ErrNoDatabase.
func New(database *sql.DB) *Service {
	return &Service{database: database}
}

// values loads the whole Option table, the Go equivalent of OptionsService's
// in-memory cache (options.service.ts load()): one query, then plain lookups.
// Node loads the cache once at boot and refreshes it on writes; the Go port
// reads per request, so an Option change is visible without a restart and two
// concurrent requests never share mutable state.
func (s *Service) values(ctx context.Context) (map[string]string, error) {
	if s.database == nil {
		return nil, ErrNoDatabase
	}
	rows, err := db.ForDB(s.database).ListOptions(ctx)
	if err != nil {
		return nil, fmt.Errorf("load options: %w", err)
	}
	values := make(map[string]string, len(rows))
	for _, row := range rows {
		values[row.Key] = row.Value
	}
	return values, nil
}

// optionValue is OptionsService.get: the stored value, else the default, else
// the empty string.
func optionValue(values map[string]string, key string) string {
	if value, ok := values[key]; ok {
		return value
	}
	if value, ok := Defaults[key]; ok {
		return value
	}
	return ""
}

// orDefault applies the `||` the Node controller puts after some lookups: an
// Option row that exists but is empty must still fall back to the literal.
func orDefault(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

// About is GET /api/public/about: `{content: this.options.get('About') || ”}`.
func (s *Service) About(ctx context.Context) (string, error) {
	return s.text(ctx, "About")
}

// Announcement is GET /api/public/announcement: `get('Notice') || ”`. The
// endpoint name and the Option key differ in Node; do not "fix" one to match
// the other.
func (s *Service) Announcement(ctx context.Context) (string, error) {
	return s.text(ctx, "Notice")
}

// Footer is GET /api/public/footer: `get('Footer') || ”`.
func (s *Service) Footer(ctx context.Context) (string, error) {
	return s.text(ctx, "Footer")
}

func (s *Service) text(ctx context.Context, key string) (string, error) {
	values, err := s.values(ctx)
	if err != nil {
		return "", err
	}
	return optionValue(values, key), nil
}

// Branding is the payload of GET /api/public/branding.
type Branding struct {
	SiteName   string
	SiteNameEn string
	Icon       string
}

// Branding is GET /api/public/branding:
//
//	{site_name: get('SystemName') || '蜂鸟推送',
//	 site_name_en: get('SiteEnglishName') || 'NectarPush',
//	 icon: get('SiteIcon') || ''}
//
// SiteIcon is a data: URL (or empty); it is passed through untouched, because
// the SPA puts it straight into an <img src>.
func (s *Service) Branding(ctx context.Context) (Branding, error) {
	values, err := s.values(ctx)
	if err != nil {
		return Branding{}, err
	}
	return Branding{
		SiteName:   orDefault(optionValue(values, "SystemName"), defaultSiteName),
		SiteNameEn: orDefault(optionValue(values, "SiteEnglishName"), defaultSiteNameEn),
		Icon:       optionValue(values, "SiteIcon"),
	}, nil
}

// Turnstile is the payload of GET /api/public/turnstile-sitekey.
type Turnstile struct {
	Enabled bool
	SiteKey string
}

// Turnstile is GET /api/public/turnstile-sitekey:
//
//	{enabled: getBool('TurnstileCheckEnabled'), site_key: get('TurnstileSiteKey') || ''}
//
// getBool is a strict string comparison in Node, so only the literal "true"
// enables the widget — "TRUE" or "1" stay disabled. A disabled widget still
// returns the object with site_key resolved, never a bare false or an empty
// body: the SPA branches on data.enabled.
func (s *Service) Turnstile(ctx context.Context) (Turnstile, error) {
	values, err := s.values(ctx)
	if err != nil {
		return Turnstile{}, err
	}
	return Turnstile{
		Enabled: optionValue(values, "TurnstileCheckEnabled") == "true",
		SiteKey: optionValue(values, "TurnstileSiteKey"),
	}, nil
}
