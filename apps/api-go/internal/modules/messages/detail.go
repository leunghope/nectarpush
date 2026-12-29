package messages

import (
	"context"
	"database/sql"
	"errors"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/modules/push"
)

// Detail implements messages.service.ts detail(): the row must belong to the
// actor. A foreign or missing id is the same 404 "消息不存在" — Node does not
// distinguish them, root included (the stage-3 card's "403 for other people's
// messages, root may read" note is stale).
func (s *Service) Detail(ctx context.Context, ownerID, id int64) (Detail, error) {
	row, err := s.queries.GetMessageByIDAndOwner(ctx, db.GetMessageByIDAndOwnerParams{ID: id, OwnerID: ownerID})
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
	return detailViewOf(row, deliveries), nil
}

// PublicByUUID serves a share link only while public rendering is enabled.
func (s *Service) PublicByUUID(ctx context.Context, uuid string) (Public, error) {
	options, err := push.LoadOptions(ctx, s.queries)
	if err != nil {
		return Public{}, err
	}
	if !options.Bool("MessageRenderEnabled") {
		return Public{}, newMessageNotFound()
	}
	row, err := s.queries.GetMessageByUUID(ctx, uuid)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Public{}, newMessageNotFound()
		}
		return Public{}, err
	}
	return publicViewOf(row), nil
}

// StatusByUUID implements GET /api/messages/{uuid}/status. Node's controller
// calls byUuid() (which also loads deliveries) and then keeps only uuid+status;
// the observable body is identical, so this reads just the message row.
func (s *Service) StatusByUUID(ctx context.Context, uuid string) (StatusResult, error) {
	row, err := s.queries.GetMessageByUUID(ctx, uuid)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return StatusResult{}, newMessageNotFound()
		}
		return StatusResult{}, err
	}
	return StatusResult{UUID: row.Uuid, Status: row.Status}, nil
}
