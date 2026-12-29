package auth

import (
	"context"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/public"
)

// optionBoolTrue is the only value OptionsService.getBool accepts
// (`get(key) === 'true'`), so a stored "1"/"yes" reads as false.
const optionBoolTrue = "true"

// Settings is a snapshot of the Option table resolved the way
// apps/api/src/modules/options/options.service.ts resolves it:
//
//	get(key)     = cache.get(key) ?? DEFAULT_OPTIONS[key] ?? ''
//	getBool(key) = get(key) === 'true'
//
// A row holding an empty string wins over the default (Node's `??` only falls
// through on undefined), so the defaults map is copied first and every stored
// row — empty strings included — overwrites it.
//
// push.Options in internal/modules/push is the same resolver. The copy is
// deliberate: auth must not depend on a business module for settings, and stage
// 4 is expected to lift both into a shared options package (see
// docs/qa-evidence/go-migration/t3.2-run.txt, 未验证项).
type Settings struct {
	values map[string]string
}

// loadSettings reads the whole Option table (one SELECT) and merges it over
// public.Defaults, which is a verbatim copy of DEFAULT_OPTIONS.
func loadSettings(ctx context.Context, queries *db.Queries) (Settings, error) {
	values := make(map[string]string, len(public.Defaults))
	for key, value := range public.Defaults {
		values[key] = value
	}
	rows, err := queries.ListOptions(ctx)
	if err != nil {
		return Settings{}, err
	}
	for _, row := range rows {
		values[row.Key] = row.Value
	}
	return Settings{values: values}, nil
}

// Get mirrors OptionsService.get: a row that exists wins even when it is the
// empty string (`cache.get(key) ?? DEFAULT_OPTIONS[key] ?? ”` only falls
// through on undefined), and a key with no row falls back to the default.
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

// SMTPConfig is the mail transport configuration derived from the Option table
// (SmtpOptions in apps/api/src/common/smtp-state.ts).
type SMTPConfig struct {
	Host    string
	Port    int
	Account string
	Token   string
}

// SMTP resolves the transport settings the way OptionsService.applySmtp() does:
//
//	if (host && account) setSmtpOptions({host, port: Number(get('SMTPPort')) || 465, account, token: get('SMTPToken')})
//	else setSmtpOptions(null)
//
// ok is false when either host or account is missing — the branch that makes
// sendEmail answer `邮件服务未配置` (422 SMTP_NOT_CONFIGURED).
func (s Settings) SMTP() (SMTPConfig, bool) {
	host := s.Get("SMTPServer")
	account := s.Get("SMTPAccount")
	if host == "" || account == "" {
		return SMTPConfig{}, false
	}
	port := 465
	if raw := s.Get("SMTPPort"); raw != "" {
		// Number('') is 0 and `|| 465` kicks in; a non-numeric value is NaN,
		// also falsy, so only a clean positive integer overrides the default.
		if parsed, err := parsePort(raw); err == nil && parsed > 0 {
			port = parsed
		}
	}
	return SMTPConfig{Host: host, Port: port, Account: account, Token: s.Get("SMTPToken")}, true
}

// settings loads the Option snapshot for one request.
func (s *Service) settings(ctx context.Context) (Settings, error) {
	if s.q == nil {
		return Settings{}, nil
	}
	return loadSettings(ctx, s.q)
}
