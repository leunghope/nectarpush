package oauth

import (
	"context"
	"fmt"
	"net/url"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// Provider message templates from AuthService.getProvider.
const (
	msgProviderNotConfigured = "OAuth Provider %s 未配置"
	msgProviderDisabled      = "OAuth Provider %s 已停用"
	msgProviderIncomplete    = "OAuth Provider %s 端点未配置完整"
)

// listAllProviders mirrors AuthService.listAllProviders: a malformed stored
// value degrades to "no providers" instead of failing the request.
func listAllProviders(settings Settings) []Provider {
	normalized, err := NormalizeProviders(ParseProvidersJSON(settings.Get("OAuth2Providers")))
	if err != nil {
		return nil
	}
	return normalized
}

// ListProviders mirrors AuthService.listProviders: only enabled providers with
// a client id are advertised to the login page.
func (s *Service) ListProviders(ctx context.Context) ([]Provider, error) {
	settings, err := s.LoadSettings(ctx)
	if err != nil {
		return nil, err
	}
	providers := listAllProviders(settings)
	out := make([]Provider, 0, len(providers))
	for _, provider := range providers {
		if provider.Enabled && provider.ClientID != "" {
			out = append(out, provider)
		}
	}
	return out, nil
}

// GetProvider mirrors AuthService.getProvider.
func (s *Service) GetProvider(ctx context.Context, providerID string) (Provider, error) {
	settings, err := s.LoadSettings(ctx)
	if err != nil {
		return Provider{}, err
	}
	return getProvider(listAllProviders(settings), providerID)
}

func getProvider(providers []Provider, providerID string) (Provider, error) {
	var found *Provider
	for index := range providers {
		if providers[index].ID == providerID {
			found = &providers[index]
			break
		}
	}
	if found == nil || found.ClientID == "" {
		return Provider{}, NewError(CodeOAuthProviderNotConfig, fmt.Sprintf(msgProviderNotConfigured, providerID))
	}
	if !found.Enabled {
		return Provider{}, NewError(CodeOAuthProviderNotConfig, fmt.Sprintf(msgProviderDisabled, providerID))
	}
	if found.ID != GitHubProviderID && (found.AuthorizeURL == "" || found.TokenURL == "" || found.UserinfoURL == "") {
		return Provider{}, NewError(CodeOAuthProviderNotConfig, fmt.Sprintf(msgProviderIncomplete, providerID))
	}
	return *found, nil
}

// BuildAuthorizeURL mirrors AuthService.buildAuthorizeUrl: mint a single-use
// state, remember the mode (login/bind) and the binding user id, then compose
// the provider redirect.
func (s *Service) BuildAuthorizeURL(ctx context.Context, providerID, mode string, userID int64) (string, error) {
	settings, err := s.LoadSettings(ctx)
	if err != nil {
		return "", err
	}
	provider, err := getProvider(listAllProviders(settings), providerID)
	if err != nil {
		return "", err
	}
	if mode == "" {
		mode = "login"
	}
	state, err := randomToken(12)
	if err != nil {
		return "", err
	}
	s.states.Put(state, StatePayload{
		ExpiresAt: s.now().Add(stateTTL).UnixMilli(),
		Mode:      mode,
		UserID:    userID,
	})
	return buildAuthorizeURL(provider, callbackURL(settings, providerID), state)
}

// buildAuthorizeURL mirrors the URLSearchParams half of buildAuthorizeUrl. The
// parameter order is the Node insertion order so the Location header matches
// byte for byte.
func buildAuthorizeURL(provider Provider, redirectURI, state string) (string, error) {
	parsed, err := url.Parse(provider.AuthorizeURL)
	if err != nil {
		return "", NewError(CodeOAuthProviderNotConfig, fmt.Sprintf(msgProviderIncomplete, provider.ID))
	}
	if parsed.Path == "" {
		// WHATWG URLs always serialize an empty path as "/".
		parsed.Path = "/"
	}
	pairs := parseQueryPairs(parsed.RawQuery)
	pairs = setQueryValue(pairs, "client_id", provider.ClientID)
	pairs = setQueryValue(pairs, "redirect_uri", redirectURI)
	pairs = setQueryValue(pairs, "response_type", "code")
	pairs = setQueryValue(pairs, "state", state)
	if provider.Scope != "" {
		pairs = setQueryValue(pairs, "scope", provider.Scope)
	}
	parsed.RawQuery = encodeQueryPairs(pairs)
	parsed.Fragment = ""
	return parsed.String(), nil
}

// CallbackResult is the outcome of a provider callback: the browser redirect
// and, on a successful login, the account the session cookie must represent.
type CallbackResult struct {
	Location   string
	User       *db.User
	SetSession bool
}

// Callback mirrors the oauthCallback controller action: validate the state,
// exchange the code, then either sign the account in or bind the identity.
//
// Documented deviation: Node also accepts the provider's `error` query
// parameter and slugs it (e.g. access_denied). The contract in
// docs/openapi.yaml only models `code` and `state`, and the generated request
// object exposes only those, so a provider-reported error is indistinguishable
// from a missing code here → `missing_code`.
func (s *Service) Callback(ctx context.Context, providerID, code, state string) (CallbackResult, error) {
	settings, err := s.LoadSettings(ctx)
	if err != nil {
		return CallbackResult{}, err
	}
	base := PublicBase(settings)
	var payload StatePayload
	hasPayload := false
	if state != "" {
		payload, hasPayload = s.states.Consume(state)
	}
	mode := "login"
	if hasPayload && payload.Mode != "" {
		mode = payload.Mode
	}
	fail := func(reason string) CallbackResult {
		path := "/login"
		if mode == "bind" {
			path = "/me"
		}
		return CallbackResult{Location: base + path + "?oauth_error=" + encodeURIComponent(reason)}
	}
	if !hasPayload {
		return fail("state_mismatch"), nil
	}
	if code == "" {
		return fail("missing_code"), nil
	}
	provider, err := getProvider(listAllProviders(settings), providerID)
	if err != nil {
		return fail(ErrorSlug(err)), nil
	}
	redirectURI := callbackURL(settings, providerID)
	if payload.Mode == "bind" {
		if payload.UserID == 0 {
			return fail("state_mismatch"), nil
		}
		user, err := s.OAuthBind(ctx, payload.UserID, provider, code, redirectURI)
		if err != nil {
			return fail(ErrorSlug(err)), nil
		}
		return CallbackResult{Location: base + "/me?oauth_bound=" + encodeURIComponent(providerID), User: user}, nil
	}
	user, err := s.OAuthLogin(ctx, provider, code, redirectURI)
	if err != nil {
		return fail(ErrorSlug(err)), nil
	}
	if user == nil {
		return fail("oauth_failed"), nil
	}
	if user.Status == "disabled" {
		// OAuthLogin already raises USER_DISABLED; kept for parity with the
		// controller's own guard.
		return fail("user_disabled"), nil
	}
	return CallbackResult{Location: base + "/?oauth=ok", User: user, SetSession: true}, nil
}

// ErrorSlug mirrors oauthErrorSlug: map a domain error onto the slug the SPA
// reads from `?oauth_error=`.
func ErrorSlug(err error) string {
	code, ok := CodeOf(err)
	if !ok {
		return "oauth_failed"
	}
	switch code {
	case CodeOAuthAlreadyBound:
		return "already_bound"
	case CodeUserDisabled:
		return "user_disabled"
	case CodeUserNotFound:
		return "user_not_found"
	case CodeOAuthProviderNotConfig:
		return "provider_not_configured"
	case CodeForbidden:
		return "register_disabled"
	case CodeUnauthorized:
		return "unauthorized"
	}
	switch code {
	case "access_denied", "missing_code", "state_mismatch", "unauthorized", "user_disabled",
		"user_not_found", "already_bound", "provider_not_configured", "register_disabled", "oauth_failed":
		return code
	}
	return "oauth_failed"
}
