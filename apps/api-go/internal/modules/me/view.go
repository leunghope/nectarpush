package me

import (
	"database/sql"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/oauth"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/userview"
)

// This file owns every JSON shape the me endpoints return, so the wire format
// has one place to compare against apps/api/src/modules/users/users.service.ts
// toView and me.service.ts settingsView/security.

type Permissions = userview.Permissions
type UserView = userview.UserView

func toUserView(user db.User) UserView { return userview.FromUser(user) }

// nullableString maps a Prisma String? column onto *string.
func nullableString(column sql.NullString) *string {
	if !column.Valid {
		return nil
	}
	value := column.String
	return &value
}

// PushSettingsView mirrors me.service.ts settingsView.
type PushSettingsView struct {
	Username       string            `json:"username"`
	DefaultChannel *string           `json:"default_channel"`
	TokenMasked    *string           `json:"token_masked"`
	PushEndpoint   string            `json:"push_endpoint"`
	Examples       map[string]string `json:"examples"`
}

// TokenResult mirrors me.service.ts issueToken's `{token}`.
type TokenResult struct {
	Token string `json:"token"`
}

// EmailChangeResult mirrors me.service.ts requestEmailChange's three branches.
type EmailChangeResult struct {
	Sent     bool   `json:"sent"`
	Required bool   `json:"required"`
	Message  string `json:"message"`
}

// SecurityView mirrors me.service.ts security.
type SecurityView struct {
	HasPassword              bool              `json:"has_password"`
	EmailVerificationEnabled bool              `json:"email_verification_enabled"`
	EmailChangeRequiresCode  bool              `json:"email_change_requires_code"`
	Oauth                    OAuthSecurityView `json:"oauth"`
}

// OAuthSecurityView is the oauth sub-object of the security overview.
type OAuthSecurityView struct {
	Bindings  []OAuthBindingView  `json:"bindings"`
	Providers []OAuthProviderView `json:"providers"`
}

// OAuthBindingView is one linked third-party identity.
type OAuthBindingView struct {
	Provider    string `json:"provider"`
	DisplayName string `json:"display_name"`
	OAuthID     string `json:"oauth_id"`
}

// OAuthProviderView is one configured provider the user could bind. Icon is
// omitted when empty, exactly like Node's `...(p.icon ? {icon} : {})`.
type OAuthProviderView struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Icon        string `json:"icon,omitempty"`
}

// providerSummaries maps the configured providers onto the wire shape. Node:
//
//	allProviders.filter(p => p.enabled !== false && p.client_id)
//	  .map(p => ({id, display_name: p.display_name || p.id, ...(p.icon ? {icon} : {})}))
func providerSummaries(providers []oauth.Provider) []OAuthProviderView {
	views := make([]OAuthProviderView, 0, len(providers))
	for _, provider := range providers {
		if !provider.Enabled || provider.ClientID == "" {
			continue
		}
		name := provider.DisplayName
		if name == "" {
			name = provider.ID
		}
		views = append(views, OAuthProviderView{
			ID:          provider.ID,
			DisplayName: name,
			Icon:        provider.Icon,
		})
	}
	return views
}

// bindingViews maps the stored bindings onto the wire shape. Node resolves the
// display name with `?.display_name ?? b.provider`, i.e. a configured provider
// with an empty display name yields "" (not the id) — a nil-ish fallback only
// applies when the provider is gone.
func bindingViews(bindings []db.OAuthBinding, providers []oauth.Provider) []OAuthBindingView {
	views := make([]OAuthBindingView, 0, len(bindings))
	for _, binding := range bindings {
		name := binding.Provider
		for _, provider := range providers {
			if provider.ID == binding.Provider {
				name = provider.DisplayName
				break
			}
		}
		views = append(views, OAuthBindingView{
			Provider:    binding.Provider,
			DisplayName: name,
			OAuthID:     binding.OauthId,
		})
	}
	return views
}

// maskToken mirrors me.service.ts settingsView token masking: a decryption
// failure yields "••••", and so does a plaintext of eight characters or fewer.
func (s *Service) maskToken(ciphertext sql.NullString) *string {
	if !ciphertext.Valid || ciphertext.String == "" {
		return nil
	}
	blank := "••••"
	plain, err := s.cfg.Decrypt(ciphertext.String)
	if err != nil {
		s.warn("me: decrypt access token: " + err.Error())
		return &blank
	}
	if len([]rune(plain)) <= 8 {
		return &blank
	}
	runes := []rune(plain)
	masked := string(runes[:4]) + "••••" + string(runes[len(runes)-3:])
	return &masked
}
