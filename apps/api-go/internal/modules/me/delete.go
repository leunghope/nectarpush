package me

import (
	"context"
	"strconv"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// DeleteAccount implements DELETE /api/me (me.service.ts deleteAccount).
//
// Deletion is a soft delete that also anonymises: the username becomes
// `deleted_<id>`, the display name `已注销用户<id>`, and the email, password hash
// and push token are cleared so nothing in the row can be used to sign in or
// push. The remaining inbound references are dropped in the same order Node
// drops them: OAuth bindings, then channels, then webhooks (messages are
// detached from their channel by the ON DELETE SET NULL foreign key).
//
// The root account is refused: it owns the instance, so transferring ownership
// has to come first.
func (s *Service) DeleteAccount(ctx context.Context, userID int64) error {
	row, err := s.activeUser(ctx, userID)
	if err != nil {
		return err
	}
	if row.Role == "root" {
		return newError(CodeForbidden, msgRootCannotDelete)
	}
	suffix := strconv.FormatInt(row.ID, 10)
	return db.SoftDeleteAccount(ctx, s.database, db.SoftDeleteUserParams{
		Username:    "deleted_" + suffix,
		DisplayName: msgDeletedDisplayNamePrefix + suffix,
		DeletedAt:   s.nowMillis(),
		ID:          row.ID,
	})
}
