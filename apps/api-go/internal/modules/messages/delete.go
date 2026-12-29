package messages

import (
	"context"
	"database/sql"
	"errors"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// Remove implements messages.service.ts remove(): ownership is checked first
// (foreign/missing id -> 404 "消息不存在"), then the row is deleted. The
// MessageDelivery rows go with it through the ON DELETE CASCADE foreign key in
// internal/db/schema.sql:96-97 — Node relies on the same cascade, so there is no
// explicit delete here.
func (s *Service) Remove(ctx context.Context, ownerID, id int64) error {
	if _, err := s.queries.GetMessageByIDAndOwner(ctx, db.GetMessageByIDAndOwnerParams{ID: id, OwnerID: ownerID}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return newMessageNotFound()
		}
		return err
	}
	if err := s.queries.DeleteMessage(ctx, id); err != nil {
		return err
	}
	return nil
}

// RemoveAll implements messages.service.ts removeAll() plus the controller's
// scope rules: scope defaults to "own", an unknown scope is a 422, and
// scope=all is root-only (403).
//
// The returned string is the envelope message Node emits — the controller's
// handler result is `{message}`, so the interceptor answers
// `{success:true, message}` with no data block.
func (s *Service) RemoveAll(ctx context.Context, actor Actor, scope *string) (string, error) {
	normalized := "own"
	if scope != nil && *scope != "" {
		normalized = *scope
	}
	if normalized != "own" && normalized != "all" {
		return "", newValidation("scope 仅支持 own 或 all")
	}
	if normalized == "all" {
		if actor.Role != "root" {
			return "", newForbidden("仅超级管理员可清空全部用户的消息")
		}
		if _, err := s.queries.DeleteAllMessages(ctx); err != nil {
			return "", err
		}
		return "已清空全部用户的消息", nil
	}
	if _, err := s.queries.DeleteMessagesByOwner(ctx, actor.ID); err != nil {
		return "", err
	}
	return "已清空全部消息", nil
}
