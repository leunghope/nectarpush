package users

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// RestoreInput is the optional POST /api/users/{id}/restore body.
type RestoreInput struct {
	Username *string
}

// Restore undoes a soft delete. It mirrors users.service.ts restore():
//   - only soft-deleted rows qualify (a live user answers USER_NOT_FOUND);
//   - the desired name is `trim(input.username)` when given, otherwise the
//     anonymised `deleted_<id>` name currently stored on the row;
//   - an explicitly requested name that is taken by another live user is 422
//     DUPLICATE_NAME '用户名已存在' (no fallback);
//   - when the stored anonymised name was re-registered by someone else, the
//     service walks `restored_<id>_<n>` until it finds a free name;
//   - the account is reactivated, deletedAt cleared and sessionsRevokedAt
//     stamped so pre-deletion session cookies stay dead.
func (s *Service) Restore(ctx context.Context, actorRole string, id int64, input RestoreInput) (UserView, error) {
	row, err := s.q.GetDeletedUserByID(ctx, id)
	if err == sql.ErrNoRows {
		return UserView{}, newError(CodeUserNotFound, msgUserNotFound)
	}
	if err != nil {
		return UserView{}, err
	}
	if forbidden := assertLowerRole(actorRole, row.Role); forbidden != nil {
		return UserView{}, forbidden
	}

	username := row.Username
	explicit := ""
	if input.Username != nil {
		explicit = trimSpace(*input.Username)
		if explicit != "" {
			username = explicit
		}
	}

	taken := func(name string) (bool, error) {
		_, err := s.q.GetUserByUsernameExcludingID(ctx, db.GetUserByUsernameExcludingIDParams{
			Username: name,
			ID:       id,
		})
		switch err {
		case nil:
			return true, nil
		case sql.ErrNoRows:
			return false, nil
		default:
			return false, err
		}
	}

	if input.Username != nil && explicit != "" {
		isTaken, err := taken(username)
		if err != nil {
			return UserView{}, err
		}
		if isTaken {
			return UserView{}, newError(CodeDuplicateName, msgDuplicateName)
		}
	} else if isTaken, err := taken(username); err != nil {
		return UserView{}, err
	} else if isTaken {
		// The anonymised name was registered by someone else in the meantime;
		// fall back to restored_<id>_<n> (D-06).
		for n := 1; ; n++ {
			candidate := fmt.Sprintf("restored_%d_%d", id, n)
			free, err := taken(candidate)
			if err != nil {
				return UserView{}, err
			}
			if !free {
				username = candidate
				break
			}
		}
	}

	if err := s.q.RestoreUser(ctx, db.RestoreUserParams{
		Username:          username,
		SessionsRevokedAt: s.nowMillis(),
		ID:                id,
	}); err != nil {
		return UserView{}, err
	}
	updated, err := s.q.GetActiveUserByID(ctx, id)
	if err != nil {
		return UserView{}, err
	}
	return toView(updated), nil
}

// trimSpace mirrors JavaScript's String#trim() for the inputs this endpoint can
// receive. strings.TrimSpace trims unicode.IsSpace plus U+0085, which covers
// every code point JS trims except the (deprecated) U+FEFF byte-order mark; JS
// also trims U+FEFF, Go does not, so it is handled explicitly.
func trimSpace(value string) string {
	return strings.Trim(strings.TrimSpace(value), "\uFEFF")
}
