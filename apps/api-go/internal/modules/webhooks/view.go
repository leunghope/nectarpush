package webhooks

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/push"
)

// View is the webhook response view shared by list/detail/create/update
// (toView in webhooks.service.ts). created_at is pre-formatted because Node
// renders it with Date.prototype.toISOString(), which always carries exactly
// three fractional digits and a Z suffix; time.Time's default encoding would
// drop trailing zeros and emit an offset instead.
//
// Neither link nor trigger_url is a secret in the Node design: link IS the
// public trigger path, so it is echoed. ownerId is never exposed.
type View struct {
	ID            int64          `json:"id"`
	Name          string         `json:"name"`
	Link          string         `json:"link"`
	TargetChannel string         `json:"target_channel"`
	Enabled       bool           `json:"enabled"`
	TriggerURL    string         `json:"trigger_url"`
	ExtractRule   map[string]any `json:"extract_rule"`
	ConstructRule map[string]any `json:"construct_rule"`
	CreatedAt     string         `json:"created_at"`
}

// PageMeta mirrors the Page<T> meta object of the contract.
type PageMeta struct {
	Page       int `json:"page"`
	PageSize   int `json:"page_size"`
	Total      int `json:"total"`
	TotalPages int `json:"total_pages"`
}

// ListData is the GET /api/webhooks payload.
type ListData struct {
	Items []View   `json:"items"`
	Page  PageMeta `json:"page"`
}

// pageMeta reproduces webhooks.service.ts list():
//
//	page = { page: 1, page_size: Math.max(items.length, 1), total: items.length,
//	         total_pages: items.length > 0 ? 1 : 0 }
func pageMeta(total int) PageMeta {
	size := total
	if size < 1 {
		size = 1
	}
	totalPages := 1
	if total == 0 {
		totalPages = 0
	}
	return PageMeta{Page: 1, PageSize: size, Total: total, TotalPages: totalPages}
}

// formatTimestamp renders a Unix-millisecond timestamp exactly like
// Date.prototype.toISOString().
func formatTimestamp(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

// triggerBase mirrors the base URL resolution of toView:
//
//	options.get('ServerAddress') || process.env.PUBLIC_BASE_URL ||
//	  `http://127.0.0.1:${process.env.PORT || '3000'}`
//
// and the trailing-slash trim (`base.replace(/\/+$/,”)`).
func (s *Service) triggerBase(options push.Options) string {
	base := options.Get("ServerAddress")
	if base == "" {
		base = s.publicBaseURL
	}
	if base == "" {
		base = "http://127.0.0.1:" + s.port
	}
	return strings.TrimRight(base, "/")
}

// parseRuleObject mirrors the `JSON.parse(...)` inside try/catch of toView and
// the trigger: a stored rule is echoed as a JSON object, while a broken or
// non-object value degrades to `{}` instead of failing the request. Node would
// echo a non-object JSON value verbatim; the contract declares an object, so
// narrowing to an object here is deliberate (documented in the evidence file).
func parseRuleObject(raw string) map[string]any {
	out := map[string]any{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return out
	}
	if decoded == nil {
		return out
	}
	return decoded
}

// parseExtractRule decodes the extract rule into the string map the extractor
// needs. A stored value that is not a JSON object of strings yields an empty
// map, matching readJsonPath's "unresolvable path yields ”" behaviour.
func parseExtractRule(raw string) map[string]string {
	out := map[string]string{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	var decoded map[string]string
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return out
	}
	for key, value := range decoded {
		out[key] = value
	}
	return out
}

// toView mirrors webhooks.service.ts toView().
func (s *Service) toView(ctx context.Context, row db.Webhook) (View, error) {
	options, err := s.optionsFor(ctx)
	if err != nil {
		return View{}, err
	}
	return s.toViewWithBase(row, s.triggerBase(options)), nil
}

// toViewWithBase is the pure mapper; the caller resolves the base once so a
// list of N webhooks costs one Option query instead of N.
func (s *Service) toViewWithBase(row db.Webhook, base string) View {
	return View{
		ID:            row.ID,
		Name:          row.Name,
		Link:          row.Link,
		TargetChannel: row.TargetChannel,
		Enabled:       row.Enabled,
		TriggerURL:    base + "/webhook/" + row.Link,
		ExtractRule:   parseRuleObject(row.ExtractRule),
		ConstructRule: parseRuleObject(row.ConstructRule),
		CreatedAt:     formatTimestamp(row.CreatedAt),
	}
}
