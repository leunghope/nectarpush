package messages

import (
	"context"
	"database/sql"
	"errors"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// Update implements PATCH /api/messages/{id}.
//
// Ownership is 404 (not 403). Only pending/failed messages are editable — a
// message that already went out is a 422 whose text points at resend, exactly
// like messages.service.ts:203-208. Only the supplied fields are written; an
// explicitly empty string is written as "" (Node checks `!== undefined`).
func (s *Service) Update(ctx context.Context, ownerID, id int64, input UpdateInput) (Detail, error) {
	// Nest runs the Zod pipe before the service, so a malformed body answers 422
	// even when the id does not exist.
	if err := ValidateUpdate(input); err != nil {
		return Detail{}, err
	}
	row, err := s.queries.GetMessageByIDAndOwner(ctx, db.GetMessageByIDAndOwnerParams{ID: id, OwnerID: ownerID})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Detail{}, newMessageNotFound()
		}
		return Detail{}, err
	}
	if row.Status != "pending" && row.Status != "failed" {
		return Detail{}, newValidation("仅待投递或投递失败的消息可编辑，已投递的消息请使用重发")
	}

	params := db.UpdateMessageParams{ID: id}
	if input.Title != nil {
		params.SetTitle = true
		params.Title = sql.NullString{String: *input.Title, Valid: true}
	}
	if input.Description != nil {
		params.SetDescription = true
		params.Description = sql.NullString{String: *input.Description, Valid: true}
	}
	if input.Content != nil {
		params.SetContent = true
		params.Content = sql.NullString{String: *input.Content, Valid: true}
	}
	if input.URL != nil {
		params.SetUrl = true
		params.Url = sql.NullString{String: *input.URL, Valid: true}
	}
	if input.RenderMode != nil {
		params.SetRenderMode = true
		params.RenderMode = normalizeRenderMode(input.RenderMode)
	}

	updated, err := s.queries.UpdateMessage(ctx, params)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Detail{}, newMessageNotFound()
		}
		return Detail{}, err
	}

	deliveries, err := s.queries.ListDeliveriesByMessageID(ctx, id)
	if err != nil {
		return Detail{}, err
	}
	return detailViewOf(updated, deliveries), nil
}
