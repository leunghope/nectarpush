package users

import (
	"context"
	"database/sql"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// CreateInput is the parsed POST /api/users body.
type CreateInput struct {
	Username    string
	Password    string
	DisplayName *string
	Role        *string
}

// Create inserts a user. It mirrors users.service.ts create():
//   - the role defaults to 'user';
//   - an actor may only create users strictly below their own rank;
//   - a live username collision is 422 DUPLICATE_NAME '用户名已存在';
//   - a collision against a soft-deleted row (which still occupies the unique
//     index) is 422 DUPLICATE_NAME '用户名已存在（含已删除账号）'.
func (s *Service) Create(ctx context.Context, actorRole string, input CreateInput) (UserView, error) {
	role := "user"
	if input.Role != nil {
		role = *input.Role
	}
	if rank(role) >= rank(actorRole) {
		return UserView{}, newError(CodeForbidden, msgCannotCreateHigher)
	}

	if _, err := s.q.GetUserByUsername(ctx, input.Username); err == nil {
		return UserView{}, newError(CodeDuplicateName, msgDuplicateName)
	} else if err != sql.ErrNoRows {
		return UserView{}, err
	}

	displayName := input.Username
	if input.DisplayName != nil {
		displayName = *input.DisplayName
	}

	passwordHash, err := s.hashPassword(input.Password)
	if err != nil {
		return UserView{}, err
	}

	row, err := s.q.CreateUser(ctx, db.CreateUserParams{
		Username:               input.Username,
		DisplayName:            displayName,
		PasswordHash:           sql.NullString{String: passwordHash, Valid: true},
		Role:                   role,
		Email:                  sql.NullString{},
		MustChangePassword:     false,
		AllowSendEmailToOthers: false,
		AllowSaveMessage:       true,
		CreatedAt:              s.nowMillis(),
	})
	if err != nil {
		// Soft-deleted accounts keep their username in the unique index, so the
		// insert can still collide even though the pre-check passed.
		if isUniqueViolation(err) {
			return UserView{}, newError(CodeDuplicateName, msgDuplicateNameDeleted)
		}
		return UserView{}, err
	}
	return toView(row), nil
}
