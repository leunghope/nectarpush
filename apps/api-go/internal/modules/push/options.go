package push

import (
	"context"
	"strconv"
	"strings"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/public"
)

// optionBoolTrue is the only value OptionsService.getBool accepts
// (`get(key) === 'true'`), so a stored "1"/"yes" must read as false.
const optionBoolTrue = "true"

// Options is a snapshot of the Option table resolved exactly like
// apps/api/src/modules/options/options.service.ts:
//
//	get(key)    = cache.get(key) ?? DEFAULT_OPTIONS[key] ?? ''
//	getBool(key)= get(key) === 'true'
//
// A row holding an empty string wins over the default (Node's `??` only falls
// through on undefined), which is why the defaults map is seeded first and then
// overwritten by every stored row, empty strings included.
type Options struct {
	values map[string]string
}

// LoadOptions reads the whole Option table and merges it over public.Defaults.
// The whole table is read because push needs MessagePersistenceEnabled plus the
// four SMTP keys and ListOptions is a single cheap query (one SELECT).
func LoadOptions(ctx context.Context, q *db.Queries) (Options, error) {
	values := make(map[string]string, len(public.Defaults))
	for key, value := range public.Defaults {
		values[key] = value
	}
	rows, err := q.ListOptions(ctx)
	if err != nil {
		return Options{}, err
	}
	for _, row := range rows {
		values[row.Key] = row.Value
	}
	return Options{values: values}, nil
}

// Get mirrors OptionsService.get.
func (o Options) Get(key string) string {
	if o.values == nil {
		return public.Defaults[key]
	}
	return o.values[key]
}

// Bool mirrors OptionsService.getBool.
func (o Options) Bool(key string) bool {
	return o.Get(key) == optionBoolTrue
}

// SMTP is the mail transport configuration derived from the Option table.
type SMTP struct {
	Host    string
	Port    int
	Account string
	Token   string
}

// SMTP resolves the SMTP settings the same way applySmtp() does:
//
//	if (host && account) setSmtpOptions({host, port: Number(get('SMTPPort')) || 465, account, token: get('SMTPToken')})
//	else null
//
// ok is false when either host or account is missing, which is what makes the
// email adapter answer `邮件服务未配置`.
func (o Options) SMTP() (SMTP, bool) {
	host := o.Get("SMTPServer")
	account := o.Get("SMTPAccount")
	if host == "" || account == "" {
		return SMTP{}, false
	}
	port := 465
	if parsed, err := strconv.Atoi(strings.TrimSpace(o.Get("SMTPPort"))); err == nil && parsed > 0 {
		port = parsed
	}
	return SMTP{Host: host, Port: port, Account: account, Token: o.Get("SMTPToken")}, true
}
