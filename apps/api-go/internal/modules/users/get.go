package users

import (
	"context"
	"database/sql"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// Get returns one live (not soft-deleted) user. Soft-deleted rows answer
// USER_NOT_FOUND, exactly like users.service.ts get().
func (s *Service) Get(ctx context.Context, actorRole string, id int64) (UserView, error) {
	row, err := s.activeUser(ctx, id)
	if err != nil {
		return UserView{}, err
	}
	if forbidden := assertLowerRole(actorRole, row.Role); forbidden != nil {
		return UserView{}, forbidden
	}
	return toView(row), nil
}

// activeUser loads a user by id with `deletedAt IS NULL`, mapping a missing row
// to USER_NOT_FOUND '用户不存在'.
func (s *Service) activeUser(ctx context.Context, id int64) (db.User, error) {
	row, err := s.q.GetActiveUserByID(ctx, id)
	if err == sql.ErrNoRows {
		return db.User{}, newError(CodeUserNotFound, msgUserNotFound)
	}
	if err != nil {
		return db.User{}, err
	}
	return row, nil
}
