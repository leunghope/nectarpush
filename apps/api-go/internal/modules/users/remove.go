package users

import (
	"context"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// Remove soft-deletes a user. It mirrors users.service.ts remove():
//   - only live users can be deleted (soft-deleted rows are USER_NOT_FOUND);
//   - root is protected with 403 FORBIDDEN '不能删除 root 用户', checked before
//     the rank ladder so an admin always sees the root-specific message;
//   - the row is anonymised to `deleted_<id>` / `已注销用户<id>`, its credentials
//     are nulled, status becomes 'disabled' and deletedAt is stamped;
//   - OAuth bindings, channels and webhooks owned by the user are deleted (D-03:
//     soft delete does not cascade through FKs, so the identity is released for
//     others to bind). Messages are intentionally left alone.
//
// Node returns {deleted: id}; the controller discards it and emits a
// message-only envelope, so the Go service returns no value.
func (s *Service) Remove(ctx context.Context, actorRole string, id int64) error {
	row, err := s.activeUser(ctx, id)
	if err != nil {
		return err
	}
	if row.Role == "root" {
		return newError(CodeForbidden, msgRootDelete)
	}
	if forbidden := assertLowerRole(actorRole, row.Role); forbidden != nil {
		return forbidden
	}

	return db.SoftDeleteAccount(ctx, s.db, db.SoftDeleteUserParams{
		Username:    deletedUsername(row.ID),
		DisplayName: deletedDisplayName(row.ID),
		DeletedAt:   s.nowMillis(),
		ID:          row.ID,
	})
}
