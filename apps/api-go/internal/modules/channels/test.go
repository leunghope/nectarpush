package channels

import (
	"context"
	"sort"
	"strings"
	"time"

	corechannels "github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// TestResult is the payload of POST /api/channels/{id}/test. Field names are
// snake_case on the wire (ChannelTestResultData in the contract).
type TestResult struct {
	Success   bool    `json:"success"`
	Message   string  `json:"message"`
	LatencyMS *int64  `json:"latency_ms"`
	Raw       *string `json:"raw"`
}

// testMessage is the fixed message the test endpoint sends
// (DeliveryService.testChannel).
func testMessage() corechannels.Message {
	title := "NectarPush 测试消息"
	description := "这是一条测试消息，如果你看到了说明通道配置正确"
	return corechannels.Message{
		Title:       &title,
		Description: &description,
		RenderMode:  corechannels.RenderMarkdown,
	}
}

// Test mirrors ChannelTestController.test + DeliveryService.testChannel:
// ownership and enabled state are enforced first, then the one-shot send.
func (s *Service) Test(ctx context.Context, ownerID, id int64, overrideTo *string) (TestResult, error) {
	row, err := s.q.GetChannelByIDAndOwner(ctx, db.GetChannelByIDAndOwnerParams{ID: id, OwnerID: ownerID})
	if err != nil {
		if isNoRows(err) {
			// The controller uses NOT_FOUND here, not CHANNEL_NOT_FOUND.
			return TestResult{}, newError(CodeNotFound, "渠道不存在")
		}
		return TestResult{}, err
	}
	if !row.Enabled {
		return TestResult{}, newError(CodeChannelDisabled, "通道已禁用，请先启用后再测试")
	}
	return s.testChannel(ctx, row, overrideTo)
}

// testChannel mirrors DeliveryService.testChannel.
func (s *Service) testChannel(ctx context.Context, row db.Channel, overrideTo *string) (TestResult, error) {
	if row.Type == "group" {
		return s.testGroupChannel(ctx, row, overrideTo)
	}
	adapter, ok := s.registry.Get(row.Type)
	if !ok {
		return TestResult{Success: false, Message: "不支持的通道类型：" + row.Type}, nil
	}
	username, allowOthers, err := s.ownerContext(ctx, row.OwnerId)
	if err != nil {
		return TestResult{}, err
	}
	result := adapter.Send(ctx, s.decryptConfig(row.Config), testMessage(), corechannels.SendContext{
		UserID:                 row.OwnerId,
		Username:               username,
		AllowSendEmailToOthers: allowOthers,
		ChannelName:            row.Name,
		OverrideTo:             overrideTo,
	})
	return TestResult{
		Success:   result.Success,
		Message:   result.Message,
		LatencyMS: result.LatencyMS,
		Raw:       result.Raw,
	}, nil
}

// testGroupChannel mirrors DeliveryService.testGroupChannel: fan out to the
// configured children, report each child on its own line and aggregate.
func (s *Service) testGroupChannel(ctx context.Context, row db.Channel, overrideTo *string) (TestResult, error) {
	childIDs := parseGroupChildIDs(valueOf(s.decryptConfig(row.Config), "other"))
	if len(childIDs) == 0 {
		return TestResult{Success: false, Message: "群组未配置子通道"}, nil
	}
	children, err := s.q.ListChannelsByIDsAndOwner(ctx, db.ListChannelsByIDsAndOwnerParams{OwnerID: row.OwnerId, Ids: childIDs})
	if err != nil {
		return TestResult{}, err
	}
	username, allowOthers, err := s.ownerContext(ctx, row.OwnerId)
	if err != nil {
		return TestResult{}, err
	}

	// ListChannelsByIDsAndOwner already orders by id ASC, but sort defensively so
	// the line order matches `orderBy: { id: 'asc' }` regardless of the query.
	sort.Slice(children, func(i, j int) bool { return children[i].ID < children[j].ID })

	started := time.Now()
	var lines []string
	okCount := 0
	enabledCount := 0
	for _, child := range children {
		prefix := child.Name + "（" + child.Type + "）："
		if !child.Enabled {
			lines = append(lines, prefix+"已禁用，已跳过")
			continue
		}
		enabledCount++
		adapter, ok := s.registry.Get(child.Type)
		if !ok {
			lines = append(lines, prefix+"不支持的通道类型")
			continue
		}
		result := adapter.Send(ctx, s.decryptConfig(child.Config), testMessage(), corechannels.SendContext{
			UserID:                 row.OwnerId,
			Username:               username,
			AllowSendEmailToOthers: allowOthers,
			ChannelName:            child.Name,
			OverrideTo:             overrideTo,
		})
		if result.Success {
			okCount++
			lines = append(lines, prefix+"成功")
			continue
		}
		message := result.Message
		if message == "" {
			message = "未知错误"
		}
		lines = append(lines, prefix+"失败 - "+message)
	}

	missing := missingChildIDs(childIDs, children)
	if len(missing) > 0 {
		parts := make([]string, 0, len(missing))
		for _, id := range missing {
			parts = append(parts, formatInt(id))
		}
		lines = append(lines, "已失效的子通道 id："+strings.Join(parts, ","))
	}

	return TestResult{
		Success:   okCount > 0 && okCount == enabledCount,
		Message:   strings.Join(lines, "\n"),
		LatencyMS: int64Pointer(time.Since(started).Milliseconds()),
	}, nil
}

// ownerContext loads the username and cross-user email permission the adapters
// receive through AdapterCtx (`owner?.username ?? ”`, `owner?.allowSendEmailToOthers ?? false`).
func (s *Service) ownerContext(ctx context.Context, ownerID int64) (string, bool, error) {
	owner, err := s.q.GetUserByID(ctx, ownerID)
	if err != nil {
		if isNoRows(err) {
			return "", false, nil
		}
		return "", false, err
	}
	return owner.Username, owner.AllowSendEmailToOthers, nil
}

// missingChildIDs returns the requested ids that no longer resolve, preserving
// config order (`childIds.filter(id => !children.some(...))`).
func missingChildIDs(requested []int64, children []db.Channel) []int64 {
	found := make(map[int64]bool, len(children))
	for _, child := range children {
		found[child.ID] = true
	}
	var missing []int64
	for _, id := range requested {
		if !found[id] {
			missing = append(missing, id)
		}
	}
	return missing
}

func int64Pointer(value int64) *int64 {
	return &value
}
