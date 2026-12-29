package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Discovery constants from apps/api/src/modules/oauth/discovery.ts:23-25.
const (
	// WellKnownPath is the suffix every OIDC discovery document lives under.
	WellKnownPath = "/.well-known/openid-configuration"
	// MaxDiscoveryBytes caps the discovery document at 512 KiB.
	MaxDiscoveryBytes = 512 * 1024
	// DiscoveryTimeout matches AbortSignal.timeout(8_000).
	DiscoveryTimeout = 8 * time.Second
	// IdentityTimeout is the token/userinfo request window (10_000 in
	// AuthService.fetchIdentity).
	IdentityTimeout = 10 * time.Second
)

// DiscoveryResult mirrors the DiscoveryResult interface of discovery.ts.
type DiscoveryResult struct {
	Issuer          *string  `json:"issuer"`
	AuthorizeURL    string   `json:"authorize_url"`
	TokenURL        string   `json:"token_url"`
	UserinfoURL     string   `json:"userinfo_url"`
	Scope           string   `json:"scope"`
	MapUsername     string   `json:"map_username"`
	MapEmail        string   `json:"map_email"`
	ScopesSupported []string `json:"scopes_supported"`
	Warnings        []string `json:"warnings"`
}

// schemePrefix matches /^([a-z][a-z0-9+.-]*):\/\//i.
var schemePrefix = regexp.MustCompile(`(?i)^([a-z][a-z0-9+.-]*):\/\/`)

// schemeExtraSlashes collapses "scheme:////host" onto "scheme://host". The
// WHATWG URL parser behind Node's `new URL()` treats a run of slashes after a
// special scheme as a single authority separator, so `//sso.example.com/app`
// (which becomes `https:////sso.example.com/app`) resolves to host
// sso.example.com. Go's net/url instead reports an empty host and would reject
// the value, so the run is collapsed before parsing.
var schemeExtraSlashes = regexp.MustCompile(`(?i)^([a-z][a-z0-9+.-]*:)//+`)

// defaultHTTPClient follows redirects (Node's `redirect: 'follow'`) and has no
// global timeout: each request gets a context deadline instead.
var defaultHTTPClient = &http.Client{}

// NormalizeDiscoveryURL mirrors normalizeDiscoveryUrl: trim, default the scheme
// to https, reject non-http(s), then append the well-known suffix unless the
// input already contains it (in which case query/fragment are preserved as-is).
func NormalizeDiscoveryURL(input string) (string, error) {
	raw := strings.TrimSpace(input)
	if raw == "" {
		return "", NewError(CodeValidationFailed, "请输入发现端点地址")
	}
	if match := schemePrefix.FindStringSubmatch(raw); match != nil {
		scheme := strings.ToLower(match[1])
		if scheme != "http" && scheme != "https" {
			return "", NewError(CodeValidationFailed, "发现端点仅支持 http/https")
		}
	} else {
		raw = "https://" + raw
	}
	raw = schemeExtraSlashes.ReplaceAllString(raw, "$1//")
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return "", NewError(CodeValidationFailed, "发现端点地址格式不正确")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", NewError(CodeValidationFailed, "发现端点仅支持 http/https")
	}
	// WHATWG lowercases the scheme and the host (never the path or the
	// userinfo), and net/url keeps them verbatim, so normalise them here to
	// keep the stored discovery URL byte-identical with Node.
	parsed.Scheme = scheme
	parsed.Host = strings.ToLower(parsed.Host)
	// WHATWG drops the default port (:80 for http, :443 for https).
	switch scheme {
	case "https":
		parsed.Host = strings.TrimSuffix(parsed.Host, ":443")
	case "http":
		parsed.Host = strings.TrimSuffix(parsed.Host, ":80")
	}
	if !strings.Contains(parsed.Path, WellKnownPath) {
		escaped := strings.TrimRight(parsed.EscapedPath(), "/")
		trimmed := strings.TrimRight(parsed.Path, "/")
		parsed.Path = trimmed + WellKnownPath
		// Keep the original escaping when it differs from the decoded path:
		// clearing RawPath would turn an escaped "%2F" into a path separator
		// and change which document gets fetched.
		if escaped != "" && escaped != trimmed {
			parsed.RawPath = escaped + WellKnownPath
		} else {
			parsed.RawPath = ""
		}
		parsed.RawQuery = ""
		parsed.Fragment = ""
	}
	return parsed.String(), nil
}

// DiscoverOIDC mirrors discoverOidc: fetch the well-known document and map it
// onto the settings form defaults. Every failure is OAUTH_DISCOVERY_FAILED
// (502) with the Node message — there is no UPSTREAM_ERROR code in the
// contract (apps/api/src/common/errors.ts:4-30).
func DiscoverOIDC(ctx context.Context, input string, client *http.Client) (DiscoveryResult, error) {
	endpoint, err := NormalizeDiscoveryURL(input)
	if err != nil {
		return DiscoveryResult{}, err
	}
	if client == nil {
		client = defaultHTTPClient
	}
	requestCtx, cancel := context.WithTimeout(ctx, DiscoveryTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return DiscoveryResult{}, NewError(CodeOAuthDiscoveryFailed, "无法访问发现端点："+endpoint)
	}
	request.Header.Set("accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return DiscoveryResult{}, NewError(CodeOAuthDiscoveryFailed, "无法访问发现端点："+endpoint)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return DiscoveryResult{}, NewError(CodeOAuthDiscoveryFailed, fmt.Sprintf("发现端点返回 HTTP %d", response.StatusCode))
	}
	// Node reads the full text and then checks its UTF-16 length; reading one
	// byte past the cap is enough to detect an oversized document.
	body, readErr := io.ReadAll(io.LimitReader(response.Body, MaxDiscoveryBytes+1))
	if readErr != nil {
		// `await res.text().catch(() => '')` → an empty body reaches the JSON
		// parser, which reports the "not a JSON object" message.
		body = nil
	}
	if len(body) > MaxDiscoveryBytes {
		return DiscoveryResult{}, NewError(CodeOAuthDiscoveryFailed, "发现文档过大，已停止解析")
	}
	var document map[string]any
	if err := json.Unmarshal(body, &document); err != nil || document == nil {
		return DiscoveryResult{}, NewError(CodeOAuthDiscoveryFailed, "发现端点返回的不是合法的 JSON 对象")
	}
	authorize := asHTTPURL(document["authorization_endpoint"])
	token := asHTTPURL(document["token_endpoint"])
	if authorize == "" {
		return DiscoveryResult{}, NewError(CodeOAuthDiscoveryFailed, "发现文档缺少 authorization_endpoint")
	}
	if token == "" {
		return DiscoveryResult{}, NewError(CodeOAuthDiscoveryFailed, "发现文档缺少 token_endpoint")
	}
	userinfo := asHTTPURL(document["userinfo_endpoint"])
	scopesSupported := make([]string, 0)
	if values, ok := document["scopes_supported"].([]any); ok {
		for _, value := range values {
			if scope, ok := value.(string); ok {
				scopesSupported = append(scopesSupported, scope)
			}
		}
	}
	warnings := make([]string, 0, 1)
	if userinfo == "" {
		warnings = append(warnings, "发现文档未提供 userinfo_endpoint，请手动填写用户信息端点")
	}
	scope := defaultScope
	if len(scopesSupported) > 0 {
		scope = suggestScope(scopesSupported)
	}
	return DiscoveryResult{
		Issuer:          asString(document["issuer"]),
		AuthorizeURL:    authorize,
		TokenURL:        token,
		UserinfoURL:     userinfo,
		Scope:           scope,
		MapUsername:     "sub",
		MapEmail:        "email",
		ScopesSupported: scopesSupported,
		Warnings:        warnings,
	}, nil
}

// asHTTPURL mirrors asHttpUrl: only an absolute http(s) URL survives.
func asHTTPURL(value any) string {
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) == "" {
		return ""
	}
	parsed, err := url.Parse(text)
	if err != nil {
		return ""
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return ""
	}
	return parsed.String()
}

// asString mirrors asString: a non-blank string, else nil.
func asString(value any) *string {
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) == "" {
		return nil
	}
	return &text
}

// suggestScope mirrors suggestScope: keep the wanted OIDC scopes in order,
// otherwise the first three advertised scopes.
func suggestScope(scopes []string) string {
	wanted := make([]string, 0, 3)
	for _, candidate := range []string{"openid", "profile", "email"} {
		for _, advertised := range scopes {
			if advertised == candidate {
				wanted = append(wanted, candidate)
				break
			}
		}
	}
	if len(wanted) > 0 {
		return strings.Join(wanted, " ")
	}
	limit := len(scopes)
	if limit > 3 {
		limit = 3
	}
	if limit == 0 {
		return defaultScope
	}
	return strings.Join(scopes[:limit], " ")
}
