package users

import (
	"context"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// List returns a page of users. It mirrors users.service.ts list():
// soft-deleted accounts are hidden unless includeDeleted is set, keyword
// matches username or display name (SQLite LIKE, ASCII case-insensitive),
// rows are ordered by id ascending and total_pages is ceil(total/pageSize).
func (s *Service) List(ctx context.Context, keyword string, page, pageSize int, includeDeleted bool) (UserPage, error) {
	filters := db.CountUsersParams{IncludeDeleted: includeDeleted, Keyword: keyword}
	total, err := s.q.CountUsers(ctx, filters)
	if err != nil {
		return UserPage{}, err
	}

	rows, err := s.q.ListUsers(ctx, db.ListUsersParams{
		IncludeDeleted: includeDeleted,
		Keyword:        keyword,
		Offset:         int64(page-1) * int64(pageSize),
		Limit:          int64(pageSize),
	})
	if err != nil {
		return UserPage{}, err
	}

	items := make([]UserView, 0, len(rows))
	for _, row := range rows {
		items = append(items, toView(row))
	}

	totalPages := int64(0)
	if pageSize > 0 {
		totalPages = (total + int64(pageSize) - 1) / int64(pageSize)
	}

	return UserPage{
		Items: items,
		Page: PageMeta{
			Page:       page,
			PageSize:   pageSize,
			Total:      total,
			TotalPages: totalPages,
		},
	}, nil
}
