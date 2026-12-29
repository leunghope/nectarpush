package messages

import (
	"context"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// ListQuery is the validated query input of GET /api/messages.
//
// Page and PageSize are pointers because Node distinguishes "absent"
// (defaults 1 / 20) from "provided": a provided-but-out-of-range value is a 422,
// not a silent clamp. Keyword/Status/Channel are passed through raw — the
// controller hands them to Prisma as-is, so an unknown status is an empty page,
// not a 422.
type ListQuery struct {
	Page     *int
	PageSize *int
	Keyword  *string
	Status   *string
	Channel  *string
	Since    *time.Time
	Until    *time.Time
}

// List implements messages.service.ts list().
//
// The filters are applied with 0/"" sentinels in SQL (see
// internal/db/queries/messages.sql), timestamps compare as Unix milliseconds,
// ordering is `id DESC` (NOT createdAt — see stage-3 T3.3 card's stale claim)
// and the page block is Math.ceil(total/page_size).
func (s *Service) List(ctx context.Context, ownerID int64, query ListQuery) (ListResult, error) {
	page, err := parsePage(query.Page)
	if err != nil {
		return ListResult{}, err
	}
	pageSize, err := parsePageSize(query.PageSize)
	if err != nil {
		return ListResult{}, err
	}

	params := db.CountMessagesParams{OwnerID: ownerID}
	if query.Channel != nil {
		params.ChannelName = *query.Channel
	}
	if query.Status != nil {
		params.Status = *query.Status
	}
	if query.Keyword != nil {
		params.Keyword = *query.Keyword
	}
	if query.Since != nil {
		params.Since = query.Since.UnixMilli()
	}
	if query.Until != nil {
		params.Until = query.Until.UnixMilli()
	}

	total, err := s.queries.CountMessages(ctx, params)
	if err != nil {
		return ListResult{}, err
	}

	rows, err := s.queries.ListMessages(ctx, db.ListMessagesParams{
		OwnerID:     params.OwnerID,
		ChannelName: params.ChannelName,
		Status:      params.Status,
		Since:       params.Since,
		Until:       params.Until,
		Keyword:     params.Keyword,
		Offset:      offsetOf(page, pageSize),
		Limit:       int64(pageSize),
	})
	if err != nil {
		return ListResult{}, err
	}

	items := make([]Summary, 0, len(rows))
	for _, row := range rows {
		items = append(items, summaryOf(row))
	}

	return ListResult{
		Items: items,
		Page: PageInfo{
			Page:       page,
			PageSize:   pageSize,
			Total:      int(total),
			TotalPages: totalPagesOf(int(total), pageSize),
		},
	}, nil
}

// parsePage mirrors parsePageParam (apps/api/src/common/params.ts:40-50):
// absent/"" -> 1, anything else must be a positive safe integer.
func parsePage(raw *int) (int, error) {
	if raw == nil {
		return 1, nil
	}
	value := *raw
	if value < 1 || value > maxSafeID {
		return 0, newValidation("参数校验失败：page 必须是大于 0 的整数")
	}
	return value, nil
}

// parsePageSize mirrors parsePageSizeParam (apps/api/src/common/params.ts:52-62):
// absent/"" -> 20, anything else must be 1..100.
func parsePageSize(raw *int) (int, error) {
	if raw == nil {
		return 20, nil
	}
	value := *raw
	if value < 1 || value > 100 {
		return 0, newValidation("参数校验失败：page_size 必须是 1 到 100 之间的整数")
	}
	return value, nil
}

// totalPagesOf mirrors Math.ceil(total/pageSize) with total=0 producing 0.
func totalPagesOf(total, pageSize int) int {
	if total <= 0 || pageSize <= 0 {
		return 0
	}
	return (total + pageSize - 1) / pageSize
}

// offsetOf computes skip=(page-1)*pageSize without overflowing int64. Node would
// hand Prisma a value beyond 32-bit and fail; SQLite clamps a huge OFFSET to "no
// rows", which is the observable behaviour we keep.
func offsetOf(page, pageSize int) int64 {
	if page <= 1 {
		return 0
	}
	limit := int64(^uint64(0) >> 1)
	if int64(page-1) > limit/int64(pageSize) {
		return limit
	}
	return int64(page-1) * int64(pageSize)
}
