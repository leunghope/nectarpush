package users

import (
	"context"
	"database/sql"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/oauth"
)

// ValidateProvider replicates the controller-level check on the {provider}
// path segment: `if (!provider || provider.length > 32)` → 422
// VALIDATION_FAILED '提供方标识无效'. provider.length is JavaScript's UTF-16
// length, so a non-BMP character counts twice.
func ValidateProvider(provider string) *Error {
	if provider == "" || jsStringLength(provider) > 32 {
		return newError(CodeValidationFailed, msgInvalidProvider)
	}
	return nil
}

// OAuthBindingList is the body of GET /api/users/{id}/oauth: {items: [...]}.
type OAuthBindingList struct {
	Items []OAuthBindingView `json:"items"`
}

// ListOAuth returns the third-party identities bound to a live user, ordered by
// binding id. Display names fall back to the provider id when the configured
// provider list has no entry (or cannot be parsed).
func (s *Service) ListOAuth(ctx context.Context, actorRole string, id int64) (OAuthBindingList, error) {
	row, err := s.activeUser(ctx, id)
	if err != nil {
		return OAuthBindingList{}, err
	}
	if forbidden := assertLowerRole(actorRole, row.Role); forbidden != nil {
		return OAuthBindingList{}, forbidden
	}
	bindings, err := s.q.ListOAuthBindingsByUser(ctx, id)
	if err != nil {
		return OAuthBindingList{}, err
	}
	names := s.oauthDisplayNames(ctx)
	items := make([]OAuthBindingView, 0, len(bindings))
	for _, binding := range bindings {
		displayName, ok := names[binding.Provider]
		if !ok || displayName == "" {
			displayName = binding.Provider
		}
		items = append(items, toOAuthBindingView(binding, displayName))
	}
	return OAuthBindingList{Items: items}, nil
}

// RemoveOAuth deletes one binding. It mirrors users.service.ts removeOAuth():
//   - a missing user is USER_NOT_FOUND, a missing binding is
//     OAUTH_BINDING_NOT_FOUND '该用户未绑定此第三方登录';
//   - a target without a password hash cannot be unbound (422
//     '该用户尚未设置登录密码，解绑后将无法登录，请先重置密码') because that would
//     lock the account out;
//   - the success message is '已解绑 <display name>' with the same fallback to
//     the provider id.
func (s *Service) RemoveOAuth(ctx context.Context, actorRole string, id int64, provider string) (string, error) {
	row, err := s.activeUser(ctx, id)
	if err != nil {
		return "", err
	}
	if forbidden := assertLowerRole(actorRole, row.Role); forbidden != nil {
		return "", forbidden
	}
	binding, err := s.q.GetOAuthBindingByUserAndProvider(ctx, db.GetOAuthBindingByUserAndProviderParams{
		UserID:   id,
		Provider: provider,
	})
	if err == sql.ErrNoRows {
		return "", newError(CodeOAuthBindingNotFound, msgOAuthNotFound)
	}
	if err != nil {
		return "", err
	}
	if !row.PasswordHash.Valid || row.PasswordHash.String == "" {
		return "", newError(CodeValidationFailed, msgOAuthNoPassword)
	}
	if err := s.q.DeleteOAuthBinding(ctx, binding.ID); err != nil {
		return "", err
	}
	name := provider
	if displayName, ok := s.oauthDisplayNames(ctx)[provider]; ok && displayName != "" {
		name = displayName
	}
	return msgUnboundPrefix + name, nil
}

// oauthDisplayNames maps provider id → display name from the "OAuth2Providers"
// option. A missing option, invalid JSON or a provider that fails normalisation
// all degrade to an empty map, exactly like Node's try/catch: the setting page
// owns repairing broken configuration, this endpoint only needs the fallback.
func (s *Service) oauthDisplayNames(ctx context.Context) map[string]string {
	names := make(map[string]string)
	raw := "[]"
	if row, err := s.optionValue(ctx, "OAuth2Providers"); err == nil && row != "" {
		raw = row
	}
	providers, err := oauth.NormalizeProviders(oauth.ParseProvidersJSON(raw))
	if err != nil {
		return names
	}
	for _, provider := range providers {
		if provider.DisplayName != "" {
			names[provider.ID] = provider.DisplayName
			continue
		}
		names[provider.ID] = provider.ID
	}
	return names
}

// optionValue reads one Option row, returning "" when the key is absent.
func (s *Service) optionValue(ctx context.Context, key string) (string, error) {
	options, err := s.q.ListOptions(ctx)
	if err != nil {
		return "", err
	}
	for _, option := range options {
		if option.Key == key {
			return option.Value, nil
		}
	}
	return "", nil
}
