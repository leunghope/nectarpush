package oauth

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf16"
)

// Git Provider identifiers, limits and the form content type. The values are
// the wire-level constants of apps/api/src/modules/oauth/providers.ts.
const (
	GitHubProviderID         = "github"
	MaxProviders             = 20
	MaxIconLength            = 300_000
	TokenRequestContentType  = "application/x-www-form-urlencoded"
	validateFailurePrefix    = "参数校验失败：OAuth2 提供方配置无效："
	authorizationCodeGrant   = "authorization_code"
	defaultScope             = "openid profile email"
	defaultGitHubScope       = "read:user user:email"
	defaultOAuthUsernamePath = "preferred_username"
)

// iconDataURL mirrors ICON_DATA_URL:
// /^data:image\/(png|jpe?g|gif|webp|svg\+xml);base64,[a-z0-9+/=\s]+$/i
var iconDataURL = regexp.MustCompile(`(?i)^data:image/(png|jpe?g|gif|webp|svg\+xml);base64,[a-z0-9+/=\s]+$`)

// Provider is the normalized provider configuration. It is what the runtime
// flow consumes and what the settings endpoint stores (client_secret included
// only on the write path; RedactProviders drops it for reads).
type Provider struct {
	ID           string `json:"id"`
	DisplayName  string `json:"display_name"`
	Enabled      bool   `json:"enabled"`
	Icon         string `json:"icon"`
	AuthorizeURL string `json:"authorize_url"`
	TokenURL     string `json:"token_url"`
	UserinfoURL  string `json:"userinfo_url"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret,omitempty"`
	Scope        string `json:"scope"`
	MapUsername  string `json:"map_username"`
	MapEmail     string `json:"map_email"`
	// DiscoveryURL is nil when the key was absent from the stored JSON (merge
	// semantics: absent keeps the previous value, "" clears it).
	DiscoveryURL *string `json:"discovery_url,omitempty"`
}

// GitHubPreset mirrors GITHUB_PRESET: admins only fill client_id/secret.
func GitHubPreset() Provider {
	return Provider{
		ID:           GitHubProviderID,
		DisplayName:  "GitHub",
		Enabled:      true,
		AuthorizeURL: "https://github.com/login/oauth/authorize",
		TokenURL:     "https://github.com/login/oauth/access_token",
		UserinfoURL:  "https://api.github.com/user",
		Scope:        defaultGitHubScope,
		MapUsername:  "login",
		MapEmail:     "email",
	}
}

// ProviderInput is one raw provider object as it arrives from the settings
// JSON. Values stay untyped so the validator can reproduce Node's type checks
// (typeof p.enabled === 'boolean', …) instead of silently coercing.
type ProviderInput struct {
	ID           string
	DisplayName  any
	Enabled      any
	Icon         any
	AuthorizeURL any
	TokenURL     any
	UserinfoURL  any
	ClientID     any
	ClientSecret any
	Scope        any
	MapUsername  any
	MapEmail     any
	DiscoveryURL any
}

// ParseProvidersJSON mirrors parseProvidersJson: lenient, non-array or
// malformed JSON yields nothing, entries without a string id are dropped.
func ParseProvidersJSON(raw string) []ProviderInput {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var elements []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &elements); err != nil {
		return nil
	}
	out := make([]ProviderInput, 0, len(elements))
	for _, element := range elements {
		var object map[string]any
		if err := json.Unmarshal(element, &object); err != nil || object == nil {
			continue
		}
		id, ok := object["id"].(string)
		if !ok {
			continue
		}
		out = append(out, ProviderInput{
			ID:           id,
			DisplayName:  object["display_name"],
			Enabled:      object["enabled"],
			Icon:         object["icon"],
			AuthorizeURL: object["authorize_url"],
			TokenURL:     object["token_url"],
			UserinfoURL:  object["userinfo_url"],
			ClientID:     object["client_id"],
			ClientSecret: object["client_secret"],
			Scope:        object["scope"],
			MapUsername:  object["map_username"],
			MapEmail:     object["map_email"],
			DiscoveryURL: object["discovery_url"],
		})
	}
	return out
}

// NormalizeProviders mirrors normalizeProviders: GitHub fills from the preset,
// custom providers get the OIDC defaults, id/URLs/ids are trimmed.
func NormalizeProviders(list []ProviderInput) ([]Provider, error) {
	githubCount := 0
	for _, item := range list {
		if item.ID == GitHubProviderID {
			githubCount++
		}
	}
	if githubCount > 1 {
		return nil, NewError(CodeValidationFailed, "参数校验失败：GitHub 提供方只能添加一次")
	}
	out := make([]Provider, 0, len(list))
	for _, item := range list {
		out = append(out, normalizeProvider(item))
	}
	return out, nil
}

func normalizeProvider(item ProviderInput) Provider {
	id := strings.TrimSpace(item.ID)
	isGitHub := id == GitHubProviderID
	preset := GitHubPreset()
	displayFallback := id
	if isGitHub {
		displayFallback = preset.DisplayName
	}
	provider := Provider{
		ID:          id,
		DisplayName: pick(item.DisplayName, displayFallback),
		Enabled:     enabledValue(item.Enabled),
		ClientID:    trimmedString(item.ClientID),
		Icon:        rawString(item.Icon),
	}
	if isGitHub {
		provider.AuthorizeURL = pick(item.AuthorizeURL, preset.AuthorizeURL)
		provider.TokenURL = pick(item.TokenURL, preset.TokenURL)
		provider.UserinfoURL = pick(item.UserinfoURL, preset.UserinfoURL)
		provider.Scope = pick(item.Scope, preset.Scope)
		provider.MapUsername = pick(item.MapUsername, preset.MapUsername)
		provider.MapEmail = pick(item.MapEmail, preset.MapEmail)
	} else {
		provider.AuthorizeURL = trimmedString(item.AuthorizeURL)
		provider.TokenURL = trimmedString(item.TokenURL)
		provider.UserinfoURL = trimmedString(item.UserinfoURL)
		provider.Scope = pick(item.Scope, defaultScope)
		provider.MapUsername = pick(item.MapUsername, defaultOAuthUsernamePath)
		// Node keeps this one untrimmed (`p.map_email ?? ''`), so blanks survive.
		provider.MapEmail = rawString(item.MapEmail)
	}
	provider.ClientSecret = rawString(item.ClientSecret)
	discovery := ""
	if value, ok := item.DiscoveryURL.(string); ok {
		discovery = strings.TrimSpace(value)
	}
	provider.DiscoveryURL = &discovery
	return provider
}

// MergeProviders mirrors mergeProviders: a blank incoming secret keeps the
// stored one, an absent discovery_url keeps the stored one and an explicit ""
// clears it. Providers missing from incoming are dropped with their secret.
func MergeProviders(existing, incoming []Provider) []Provider {
	previous := make(map[string]Provider, len(existing))
	for _, provider := range existing {
		previous[provider.ID] = provider
	}
	out := make([]Provider, 0, len(incoming))
	for _, provider := range incoming {
		old := previous[provider.ID]
		merged := provider
		if strings.TrimSpace(merged.ClientSecret) == "" {
			merged.ClientSecret = old.ClientSecret
		}
		discovery := merged.DiscoveryURL
		if discovery == nil {
			discovery = old.DiscoveryURL
		}
		if discovery != nil && strings.TrimSpace(*discovery) == "" {
			discovery = nil
		}
		merged.DiscoveryURL = discovery
		out = append(out, merged)
	}
	return out
}

// RedactedProvider is the read-side view: client_secret becomes has_secret.
type RedactedProvider struct {
	ID           string  `json:"id"`
	DisplayName  string  `json:"display_name"`
	Enabled      bool    `json:"enabled"`
	Icon         string  `json:"icon"`
	AuthorizeURL string  `json:"authorize_url"`
	TokenURL     string  `json:"token_url"`
	UserinfoURL  string  `json:"userinfo_url"`
	ClientID     string  `json:"client_id"`
	Scope        string  `json:"scope"`
	MapUsername  string  `json:"map_username"`
	MapEmail     string  `json:"map_email"`
	DiscoveryURL *string `json:"discovery_url,omitempty"`
	HasSecret    bool    `json:"has_secret"`
}

// RedactProviders mirrors redactProviders: never echo a client secret.
func RedactProviders(list []Provider) []RedactedProvider {
	out := make([]RedactedProvider, 0, len(list))
	for _, provider := range list {
		out = append(out, RedactedProvider{
			ID:           provider.ID,
			DisplayName:  provider.DisplayName,
			Enabled:      provider.Enabled,
			Icon:         provider.Icon,
			AuthorizeURL: provider.AuthorizeURL,
			TokenURL:     provider.TokenURL,
			UserinfoURL:  provider.UserinfoURL,
			ClientID:     provider.ClientID,
			Scope:        provider.Scope,
			MapUsername:  provider.MapUsername,
			MapEmail:     provider.MapEmail,
			DiscoveryURL: provider.DiscoveryURL,
			HasSecret:    strings.TrimSpace(provider.ClientSecret) != "",
		})
	}
	return out
}

// ValidateProviders mirrors validateProviders (§4.4 of the OAuth form design):
// structure only, never a network call, and never clears stored config.
//
// Node's array/object guards cannot be expressed by a Go slice parameter, so
// the `必须是数组` and `第 N 项 不是对象` branches are unreachable here; both
// messages are still emitted by the same prefix contract.
func ValidateProviders(list []ProviderInput) error {
	if len(list) > MaxProviders {
		return NewError(CodeValidationFailed, fmt.Sprintf("%sOAuth2 提供方最多 %d 个", validateFailurePrefix, MaxProviders))
	}
	seen := make(map[string]bool, len(list))
	for index, item := range list {
		where := fmt.Sprintf("第 %d 项", index+1)
		id := item.ID
		if strings.TrimSpace(id) == "" {
			return NewError(CodeValidationFailed, fmt.Sprintf("%s%s 缺少 id", validateFailurePrefix, where))
		}
		if jsLength(id) > 32 {
			return NewError(CodeValidationFailed, fmt.Sprintf("%s%s 的 id 过长（最多 32 字符）", validateFailurePrefix, id))
		}
		if seen[id] {
			return NewError(CodeValidationFailed, fmt.Sprintf("%sid 重复（%s）", validateFailurePrefix, id))
		}
		seen[id] = true
		if item.DisplayName != nil {
			name, ok := item.DisplayName.(string)
			if !ok || jsLength(name) > 64 {
				return NewError(CodeValidationFailed, fmt.Sprintf("%s%s 的显示名称无效", validateFailurePrefix, id))
			}
		}
		if item.Enabled != nil {
			if _, ok := item.Enabled.(bool); !ok {
				return NewError(CodeValidationFailed, fmt.Sprintf("%s%s 的 enabled 必须是布尔值", validateFailurePrefix, id))
			}
		}
		if item.Icon != nil {
			icon, ok := item.Icon.(string)
			if !ok || icon != "" {
				if !ok || jsLength(icon) > MaxIconLength || !iconDataURL.MatchString(icon) {
					return NewError(CodeValidationFailed, fmt.Sprintf("%s%s 的图标必须是 300KB 以内的 PNG/JPEG/GIF/WebP/SVG 图片", validateFailurePrefix, id))
				}
			}
		}
		clientID, ok := item.ClientID.(string)
		if !ok || strings.TrimSpace(clientID) == "" {
			return NewError(CodeValidationFailed, fmt.Sprintf("%s%s 的 client_id 不能为空", validateFailurePrefix, id))
		}
		discovery, _ := item.DiscoveryURL.(string)
		hasDiscovery := strings.TrimSpace(discovery) != ""
		if hasDiscovery && !isHTTPURL(discovery) {
			return NewError(CodeValidationFailed, fmt.Sprintf("%s%s 的 discovery_url 不是合法 URL", validateFailurePrefix, id))
		}
		if id != GitHubProviderID {
			endpoints := []struct {
				key   string
				value any
			}{
				{"authorize_url", item.AuthorizeURL},
				{"token_url", item.TokenURL},
				{"userinfo_url", item.UserinfoURL},
			}
			for _, endpoint := range endpoints {
				if !truthy(endpoint.value) {
					continue
				}
				value, ok := endpoint.value.(string)
				if !ok || !isHTTPURL(value) {
					return NewError(CodeValidationFailed, fmt.Sprintf("%s%s 的 %s 不是合法 URL", validateFailurePrefix, id, endpoint.key))
				}
			}
			filled := isHTTPURL(rawString(item.AuthorizeURL)) &&
				isHTTPURL(rawString(item.TokenURL)) &&
				isHTTPURL(rawString(item.UserinfoURL))
			if !filled && !hasDiscovery {
				return NewError(CodeValidationFailed, fmt.Sprintf("%s%s 需要填写发现端点或三个端点地址", validateFailurePrefix, id))
			}
		}
		mapUsername, ok := item.MapUsername.(string)
		if !ok || strings.TrimSpace(mapUsername) == "" {
			return NewError(CodeValidationFailed, fmt.Sprintf("%s%s 的 map_username 不能为空", validateFailurePrefix, id))
		}
	}
	return nil
}

// BuildTokenRequestBody mirrors buildTokenRequestBody. The key order is the
// Node insertion order (client_id, client_secret, code, grant_type,
// redirect_uri) — RFC 6749 §4.1.3 requires redirect_uri to be repeated.
func BuildTokenRequestBody(provider Provider, code, redirectURI string) string {
	pairs := []queryPair{
		{key: "client_id", value: encodeFormComponent(provider.ClientID)},
		{key: "client_secret", value: encodeFormComponent(provider.ClientSecret)},
		{key: "code", value: encodeFormComponent(code)},
		{key: "grant_type", value: encodeFormComponent(authorizationCodeGrant)},
	}
	if redirectURI != "" {
		pairs = append(pairs, queryPair{key: "redirect_uri", value: encodeFormComponent(redirectURI)})
	}
	return encodeQueryPairs(pairs)
}

// ParseTokenResponse mirrors parseTokenResponse: JSON object first, then the
// GitHub-style application/x-www-form-urlencoded body, else empty.
func ParseTokenResponse(text string) map[string]any {
	if text == "" {
		return map[string]any{}
	}
	var parsed any
	if err := json.Unmarshal([]byte(text), &parsed); err == nil {
		if object, ok := parsed.(map[string]any); ok && object != nil {
			return object
		}
	}
	values, err := url.ParseQuery(text)
	if err != nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(values))
	for key, list := range values {
		if len(list) == 0 {
			continue
		}
		// URLSearchParams iteration overwrites duplicates, so the last wins.
		out[key] = list[len(list)-1]
	}
	return out
}

// queryPair is an already-encoded application/x-www-form-urlencoded pair.
type queryPair struct{ key, value string }

func (p queryPair) decodedKey() string {
	key, err := url.QueryUnescape(p.key)
	if err != nil {
		return p.key
	}
	return key
}

// parseQueryPairs splits an existing RawQuery without re-encoding untouched
// pairs, matching URL.searchParams.set (only the touched key changes).
func parseQueryPairs(raw string) []queryPair {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "&")
	pairs := make([]queryPair, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		key, value := part, ""
		if index := strings.IndexByte(part, '='); index >= 0 {
			key, value = part[:index], part[index+1:]
		}
		pairs = append(pairs, queryPair{key: key, value: value})
	}
	return pairs
}

// setQueryValue mirrors URLSearchParams.set: replace in place, drop duplicate
// keys and append when absent.
func setQueryValue(pairs []queryPair, key, value string) []queryPair {
	encodedKey := encodeFormComponent(key)
	encodedValue := encodeFormComponent(value)
	out := make([]queryPair, 0, len(pairs)+1)
	replaced := false
	for _, pair := range pairs {
		if pair.decodedKey() != key {
			out = append(out, pair)
			continue
		}
		if replaced {
			continue
		}
		out = append(out, queryPair{key: encodedKey, value: encodedValue})
		replaced = true
	}
	if !replaced {
		out = append(out, queryPair{key: encodedKey, value: encodedValue})
	}
	return out
}

func encodeQueryPairs(pairs []queryPair) string {
	var builder strings.Builder
	for index, pair := range pairs {
		if index > 0 {
			builder.WriteByte('&')
		}
		builder.WriteString(pair.key)
		builder.WriteByte('=')
		builder.WriteString(pair.value)
	}
	return builder.String()
}

// encodeFormComponent mirrors URLSearchParams serialization (the
// application/x-www-form-urlencoded percent-encode set: alphanumerics plus
// * - . _ stay, a space becomes '+').
func encodeFormComponent(value string) string {
	const hexDigits = "0123456789ABCDEF"
	var builder strings.Builder
	builder.Grow(len(value))
	for index := 0; index < len(value); index++ {
		ch := value[index]
		switch {
		case 'a' <= ch && ch <= 'z', 'A' <= ch && ch <= 'Z', '0' <= ch && ch <= '9',
			ch == '*', ch == '-', ch == '.', ch == '_':
			builder.WriteByte(ch)
		case ch == ' ':
			builder.WriteByte('+')
		default:
			builder.WriteByte('%')
			builder.WriteByte(hexDigits[ch>>4])
			builder.WriteByte(hexDigits[ch&0x0f])
		}
	}
	return builder.String()
}

// isHTTPURL mirrors providers.ts isHttpUrl: absolute http(s) URLs only.
func isHTTPURL(value string) bool {
	if strings.TrimSpace(value) == "" {
		return false
	}
	parsed, err := url.Parse(value)
	if err != nil {
		return false
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return false
	}
	return parsed.Host != ""
}

// pick mirrors providers.ts pick: a non-blank string wins, anything else falls
// back.
func pick(value any, fallback string) string {
	if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
		return text
	}
	return fallback
}

func trimmedString(value any) string {
	text, ok := value.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(text)
}

func rawString(value any) string {
	text, _ := value.(string)
	return text
}

// enabledValue mirrors `p.enabled !== false`: only a literal false disables.
func enabledValue(value any) bool {
	if enabled, ok := value.(bool); ok {
		return enabled
	}
	return true
}

// truthy mirrors JS truthiness for the JSON-decoded values this package sees.
func truthy(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case string:
		return typed != ""
	case float64:
		return typed != 0
	default:
		return true
	}
}

// jsLength counts UTF-16 code units, the unit JS string `.length` uses.
func jsLength(value string) int {
	units := 0
	for _, char := range value {
		units += utf16.RuneLen(char)
	}
	return units
}
