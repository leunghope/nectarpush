package me

import (
	"context"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// activeUser loads a non-deleted account (`findFirst({id, deletedAt: null})`),
// mapping a miss to USER_NOT_FOUND with the service's message.
func (s *Service) activeUser(ctx context.Context, userID int64) (db.User, error) {
	user, err := s.q.GetActiveUserByID(ctx, userID)
	if err != nil {
		if isNoRows(err) {
			return db.User{}, newError(CodeUserNotFound, msgUserNotFound)
		}
		return db.User{}, err
	}
	return user, nil
}

// Profile implements GET /api/me (me.service.ts profile).
func (s *Service) Profile(ctx context.Context, userID int64) (UserView, error) {
	user, err := s.activeUser(ctx, userID)
	if err != nil {
		return UserView{}, err
	}
	return toUserView(user), nil
}
