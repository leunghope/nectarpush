package users

import (
	"context"
	"database/sql"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// UpdateInput is the parsed PATCH /api/users/{id} body. Nil means "absent" and
// therefore "leave unchanged"; an empty display_name is a real value and clears
// the field, matching Node's `input.display_name !== undefined` check.
type UpdateInput struct {
	Username    *string
	DisplayName *string
	Password    *string
}

// Update patches a live user. It mirrors users.service.ts update():
//   - renaming checks the new name against live rows only (422 DUPLICATE_NAME);
//   - display_name is written verbatim whenever present;
//   - a password reset also sets mustChangePassword=true and bumps
//     sessionsRevokedAt so every existing session is invalidated.
func (s *Service) Update(ctx context.Context, actorRole string, id int64, input UpdateInput) (UserView, error) {
	row, err := s.activeUser(ctx, id)
	if err != nil {
		return UserView{}, err
	}
	if forbidden := assertLowerRole(actorRole, row.Role); forbidden != nil {
		return UserView{}, forbidden
	}

	params := db.UpdateUserAdminParams{ID: id}

	if input.Username != nil && *input.Username != "" && *input.Username != row.Username {
		existing, err := s.q.GetUserByUsername(ctx, *input.Username)
		switch {
		case err == nil:
			_ = existing
			return UserView{}, newError(CodeDuplicateName, msgDuplicateName)
		case err != sql.ErrNoRows:
			return UserView{}, err
		}
		params.SetUsername = true
		params.Username = *input.Username
	}
	if input.DisplayName != nil {
		params.SetDisplayName = true
		params.DisplayName = *input.DisplayName
	}
	if input.Password != nil && *input.Password != "" {
		passwordHash, err := s.hashPassword(*input.Password)
		if err != nil {
			return UserView{}, err
		}
		params.SetPasswordHash = true
		params.PasswordHash = passwordHash
		// An admin reset forces a change on next login and revokes live sessions.
		params.SetMustChangePassword = true
		params.MustChangePassword = true
		params.SetSessionsRevokedAt = true
		params.SessionsRevokedAt = sql.NullInt64{Int64: s.nowMillis(), Valid: true}
	}

	updated, err := s.q.UpdateUserAdmin(ctx, params)
	if err != nil {
		if isUniqueViolation(err) {
			return UserView{}, newError(CodeDuplicateName, msgDuplicateName)
		}
		return UserView{}, err
	}
	return toView(updated), nil
}
