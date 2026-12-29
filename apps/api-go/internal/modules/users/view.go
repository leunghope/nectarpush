package users

import (
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/userview"
)

func isoMillis(ms int64) string { return userview.Millis(ms) }

type Permissions = userview.Permissions
type UserView = userview.UserView

func toView(user db.User) UserView { return userview.FromUser(user) }

// OAuthBindingView is one entry of GET /api/users/{id}/oauth. Field names match
// users.service.ts listOAuth exactly; created_at is an ISO string.
type OAuthBindingView struct {
	Provider    string `json:"provider"`
	DisplayName string `json:"display_name"`
	OAuthID     string `json:"oauth_id"`
	CreatedAt   string `json:"created_at"`
}

// toOAuthBindingView maps a binding row plus its resolved display name.
func toOAuthBindingView(binding db.OAuthBinding, displayName string) OAuthBindingView {
	return OAuthBindingView{
		Provider:    binding.Provider,
		DisplayName: displayName,
		OAuthID:     binding.OauthId,
		CreatedAt:   isoMillis(binding.CreatedAt),
	}
}

// PageMeta mirrors `page` in the list response; total_pages is
// Math.ceil(total/pageSize).
type PageMeta struct {
	Page       int   `json:"page"`
	PageSize   int   `json:"page_size"`
	Total      int64 `json:"total"`
	TotalPages int64 `json:"total_pages"`
}

// UserPage is the list response body: {items, page}.
type UserPage struct {
	Items []UserView `json:"items"`
	Page  PageMeta   `json:"page"`
}
