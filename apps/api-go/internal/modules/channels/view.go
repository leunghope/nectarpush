package channels

import (
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	corechannels "github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// maskValue is the literal the Node service substitutes for every secret
// config value (channels.service.ts maskConfig: '******').
const maskValue = "******"

// View is the channel response view shared by list/detail/update
// (ChannelView in channels.service.ts). created_at is pre-formatted because
// Node renders it with Date.prototype.toISOString(), which always carries
// exactly three fractional digits.
type View struct {
	ID          int64             `json:"id"`
	Name        string            `json:"name"`
	Type        string            `json:"type"`
	Description *string           `json:"description"`
	Enabled     bool              `json:"enabled"`
	Config      map[string]string `json:"config"`
	CreatedAt   string            `json:"created_at"`
}

// CreatedView is View plus the one-shot plaintext access token
// (ChannelCreated in the contract).
type CreatedView struct {
	View
	AccessToken *string `json:"access_token"`
}

// BriefView is the `brief=true` list item; it deliberately drops description,
// config and created_at.
type BriefView struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Enabled bool   `json:"enabled"`
}

// PageMeta mirrors the Page<T> meta object of the contract.
type PageMeta struct {
	Page       int `json:"page"`
	PageSize   int `json:"page_size"`
	Total      int `json:"total"`
	TotalPages int `json:"total_pages"`
}

// ListData is the list payload. Items is []View or []BriefView depending on the
// brief flag; it is typed as any so the two item shapes share one payload.
type ListData struct {
	Items any      `json:"items"`
	Page  PageMeta `json:"page"`
}

// pageMeta reproduces channels.controller.ts list():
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
// Date.prototype.toISOString(): UTC with three fractional digits and a Z
// suffix. time.Time's default JSON encoding drops a zero fraction, so the
// format string is explicit.
func formatTimestamp(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

// nullableString converts the nullable description column into the pointer the
// JSON view needs (null in the contract when the column is NULL).
func nullableString(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	text := value.String
	return &text
}

// nullStringValue builds the nullable column value for a pointer input.
func nullStringValue(value *string) sql.NullString {
	if value == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *value, Valid: true}
}

// lookupDescriptor resolves the static registry entry for a channel type.
func lookupDescriptor(channelType string) (corechannels.Descriptor, bool) {
	return corechannels.Get(channelType)
}

// toView mirrors channels.service.ts toView().
func (s *Service) toView(row db.Channel) View {
	return View{
		ID:          row.ID,
		Name:        row.Name,
		Type:        row.Type,
		Description: nullableString(row.Description),
		Enabled:     row.Enabled,
		Config:      s.maskConfig(row.Type, s.decryptConfig(row.Config)),
		CreatedAt:   formatTimestamp(row.CreatedAt),
	}
}

// briefView mirrors the inline mapping of the brief list branch.
func briefView(row db.Channel) BriefView {
	return BriefView{ID: row.ID, Name: row.Name, Type: row.Type, Enabled: row.Enabled}
}

// secretKeys returns the set of config keys whose values must be encrypted at
// rest and masked in responses for this channel type. The Node service reads
// them from the adapter's configSchema; the Go registry exposes the same
// metadata through internal/channels.Get.
func secretKeys(channelType string) map[string]bool {
	descriptor, ok := lookupDescriptor(channelType)
	if !ok {
		return map[string]bool{}
	}
	keys := map[string]bool{}
	for _, field := range descriptor.ConfigSchema.Fields {
		if field.Secret {
			keys[field.Key] = true
		}
	}
	return keys
}

// decryptConfig mirrors channels.service.ts decryptConfig(): a JSON object
// whose string values may be `enc:`-sealed. Unparseable stored config yields an
// empty map, non-string values are skipped and a failed decryption drops the
// key instead of leaking the ciphertext.
func (s *Service) decryptConfig(raw string) map[string]string {
	out := map[string]string{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	var stored map[string]any
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return out
	}
	for key, value := range stored {
		text, ok := value.(string)
		if !ok {
			continue
		}
		if strings.HasPrefix(text, "enc:") {
			plain, err := s.decrypt(text[len("enc:"):])
			if err != nil {
				continue
			}
			out[key] = plain
			continue
		}
		out[key] = text
	}
	return out
}

// maskConfig mirrors channels.service.ts maskConfig(): every secret key keeps
// its position but its value becomes `******`.
func (s *Service) maskConfig(channelType string, cfg map[string]string) map[string]string {
	secrets := secretKeys(channelType)
	out := make(map[string]string, len(cfg))
	for key, value := range cfg {
		if secrets[key] {
			out[key] = maskValue
			continue
		}
		out[key] = value
	}
	return out
}

// encryptConfig mirrors channels.service.ts encryptConfig(): secret fields are
// sealed with the `enc:` prefix, blank secrets keep the previously stored value
// (update) or are dropped (create), and every other value is stored verbatim.
func (s *Service) encryptConfig(channelType string, cfg, previous map[string]string) (string, error) {
	secrets := secretKeys(channelType)
	merged := make(map[string]string, len(previous)+len(cfg))
	for key, value := range previous {
		merged[key] = value
	}
	for key, value := range cfg {
		if value == "" && secrets[key] && merged[key] != "" {
			continue // blank secret = unchanged
		}
		if value == "" {
			delete(merged, key)
			continue
		}
		merged[key] = value
	}
	stored := make(map[string]string, len(merged))
	for key, value := range merged {
		if !secrets[key] {
			stored[key] = value
			continue
		}
		sealed, err := s.encrypt(value)
		if err != nil {
			return "", err
		}
		stored[key] = "enc:" + sealed
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// mergeConfig mirrors channels.service.ts mergeConfig(): the incoming values
// overlay the decrypted stored ones, except blank secrets which mean "keep".
func (s *Service) mergeConfig(row db.Channel, incoming map[string]string) map[string]string {
	previous := s.decryptConfig(row.Config)
	secrets := secretKeys(row.Type)
	merged := make(map[string]string, len(previous)+len(incoming))
	for key, value := range previous {
		merged[key] = value
	}
	for key, value := range incoming {
		if value == "" && secrets[key] {
			continue // blank secret = unchanged
		}
		merged[key] = value
	}
	return merged
}
