package push

// Delivery core. This is the Go counterpart of
// apps/api/src/modules/push/delivery.service.ts, the piece messages (T3.3) and
// webhooks (T3.8) reuse:
//
//	ResolveTargets  — channel selector -> concrete channel rows
//	Send            — persist a Message, fan out, aggregate, emit events
//	DeliverAll      — fan out over already-resolved targets
//	RetryDeliveries — re-run existing MessageDelivery rows in place (T3.3)
//	TestChannel     — one-shot send used by POST /api/channels/{id}/test (T3.4)
//
// Semantics worth calling out, all measured against Node:
//
//   - Fan-out is SERIAL. deliverAll loops `for (const ch of targets) await
//     deliverOne(...)`; a Promise.all here would reorder delivery rows and
//     change the SSE event sequence.
//   - A failed delivery does not fail the request: Send returns status "failed"
//     and the HTTP layer still answers 200 with success:false.
//   - Aggregation: 0 outcomes -> failed, all success -> success, some success ->
//     partial, none success -> failed.
//   - One MessageDelivery row per target. Row lifecycle matches Node: create as
//     `pending`, then update to success/failed with the measured latency and the
//     adapter's error text, so a crash mid-send leaves a pending row instead of
//     losing it.
//   - group channels fan out to their configured children at this layer, not in
//     an adapter (there is no group sender in Node either).
//   - Every persisted message and every delivery status change is broadcast on
//     the realtime hub as message.created / delivery.updated with the payload
//     shapes internal/realtime already publishes.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
	"github.com/leunghope/nectarpush/apps/api-go/internal/realtime"
)

// Delivery statuses, as stored in Message.status and MessageDelivery.status.
const (
	// StatusPending: persisted, delivery not finished yet (synchronous path).
	StatusPending = "pending"
	// StatusAsyncPending: persisted, delivery running in the background.
	StatusAsyncPending = "async_pending"
	// StatusSuccess: every target succeeded.
	StatusSuccess = "success"
	// StatusPartial: at least one target succeeded and at least one failed.
	StatusPartial = "partial"
	// StatusFailed: no target succeeded (or there were no targets).
	StatusFailed = "failed"
)

// unsavedUUID mirrors `persist ? randomToken(16) : 'unsaved'`. A push from a
// user who may not save messages is still delivered but never gets a UUID.
const unsavedUUID = "unsaved"

// Option keys this package reads.
const (
	optionMessagePersistenceEnabled = "MessagePersistenceEnabled"
)

// SendParams is one delivery request, mirroring the object
// DeliveryService.send() receives in Node.
//
// Message/To/OverrideTo/Async/Persist come from the push service; OwnerID and
// the two permission flags are the caller's identity. Messages (T3.3) and
// webhooks (T3.8) construct the same struct directly, which is why it is
// exported and free of HTTP types.
type SendParams struct {
	pinned *db.Channel
	// OwnerID is the message owner and the SSE broadcast target.
	OwnerID int64
	// Username is passed to adapters (WebSocket addressing).
	Username string
	// AllowSendEmailToOthers enables cross-user email for this send.
	AllowSendEmailToOthers bool
	// AllowSaveMessage is the user's persistence permission. Node recomputes
	// `persist` from it plus the option flag; keep passing it so the module has
	// one source of truth.
	AllowSaveMessage bool
	// Message is the normalized payload.
	Message channels.Message
	// To is the channel selector: a channel name, "@all", or "a|b".
	To string
	// OverrideTo is the D-08 recipient override (nil when not in recipient mode).
	OverrideTo *string
	// Async requests background delivery (requires persistence).
	Async bool
}

// SendOutcome mirrors SendOutcome in Node: the UUID plus the aggregate status
// and the user-facing message ("邮件服务未配置"-style text when the send failed).
type SendOutcome struct {
	UUID    string
	Status  string
	Message string
}

// DeliveryOutcome mirrors DeliveryOutcome in Node: one row's worth of result.
type DeliveryOutcome struct {
	storageFailed bool
	ChannelID     *int64
	ChannelName   string
	Status        string
	LatencyMS     int64
	Error         *string
}

// Broadcaster is the realtime event sink. *realtime.Hub satisfies it; tests
// substitute a recorder. Keeping it an interface is the only way to assert on
// message.created / delivery.updated without opening an SSE connection.
type Broadcaster interface {
	BroadcastTo(userID int64, event string, data any)
}

// DeliveryService performs message fan-out.
//
// Construct it once per process (NewDelivery) and keep it: it owns the async
// WaitGroup, so tests can wait for background deliveries instead of sleeping.
type DeliveryService struct {
	queries  *db.Queries
	registry channels.Registry
	hub      Broadcaster
	decrypt  Decrypter

	// now returns Unix milliseconds. Injectable so tests can pin timestamps.
	now func() int64

	// async tracks fire-and-forget deliveries so tests (and shutdown) can wait
	// for them. The server shares this group across request-scoped services.
	async *sync.WaitGroup
}

// NewDelivery builds the delivery core.
//
// registry may be nil: every send then fails with Node's
// `不支持的通道类型：<type>` text, which is the documented stage-3 fallback
// until stage 4 registers the adapters. decrypt is the T2.3 function injected by
// the HTTP layer (nil when no channel stores encrypted secrets).
func NewDelivery(database *sql.DB, registry channels.Registry, decrypt Decrypter) *DeliveryService {
	return &DeliveryService{
		async:    &sync.WaitGroup{},
		queries:  db.New(database),
		registry: registry,
		hub:      realtime.Default(),
		decrypt:  decrypt,
		now:      func() int64 { return time.Now().UnixMilli() },
	}
}

// WithHub overrides the realtime hub (tests use a private hub).
func (s *DeliveryService) WithHub(hub *realtime.Hub) *DeliveryService {
	if hub != nil {
		s.hub = hub
	}
	return s
}

// WithBroadcaster overrides the event sink; tests pass a recorder.
func (s *DeliveryService) WithBroadcaster(broadcaster Broadcaster) *DeliveryService {
	if broadcaster != nil {
		s.hub = broadcaster
	}
	return s
}

// Queries exposes the generated query set for sibling modules that build their
// own transactions around a delivery (currently unused; kept minimal on purpose).
func (s *DeliveryService) Queries() *db.Queries { return s.queries }

// WaitAsync blocks until every background delivery started so far has finished.
// Node never waits; this exists so tests can assert on the converged state.
func (s *DeliveryService) WaitAsync() { s.async.Wait() }

// ResolveTargets turns a channel selector into channel rows, mirroring
// resolveTargets in Node:
//
//	"@all"      -> every enabled channel of the owner (id ascending)
//	"a|b|c"     -> those channel names, in the given order
//
// Unknown names are CHANNEL_NOT_FOUND (404) and disabled names are
// CHANNEL_DISABLED (403) — both surface before any send happens.
func (s *DeliveryService) ResolveTargets(ctx context.Context, ownerID int64, to string) ([]db.Channel, error) {
	all, err := s.queries.ListChannelsByOwner(ctx, db.ListChannelsByOwnerParams{OwnerID: ownerID})
	if err != nil {
		return nil, newInternal()
	}
	if to == "@all" {
		enabled := make([]db.Channel, 0, len(all))
		for _, channel := range all {
			if channel.Enabled {
				enabled = append(enabled, channel)
			}
		}
		if len(enabled) == 0 {
			return nil, newNoEnabledChannels()
		}
		return enabled, nil
	}

	// Node does not de-duplicate the selector: "a|a" fans out twice. Preserved
	// on purpose so the delivery rows match Node's row count.
	names := strings.Split(to, "|")
	targets := make([]db.Channel, 0, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		var match *db.Channel
		for i := range all {
			if all[i].Name == name {
				match = &all[i]
				break
			}
		}
		if match == nil {
			return nil, newChannelNotFound(name)
		}
		if !match.Enabled {
			return nil, newChannelDisabled(name)
		}
		targets = append(targets, *match)
	}
	return targets, nil
}

// Send persists (when allowed) one message, fans it out and returns the
// aggregate outcome. It mirrors DeliveryService.send step by step:
//
//  1. resolve targets
//  2. persist = allowSaveMessage && MessagePersistenceEnabled
//  3. async without persistence is a 422 before anything else happens
//  4. UUID is random hex, or "unsaved" when not persisted
//  5. persist a Message row with status pending/async_pending and broadcast
//     message.created
//  6. async returns immediately, background delivery converges the status
//  7. sync delivers serially, writes the aggregate status back and returns the
//     first failure text
func (s *DeliveryService) Send(ctx context.Context, params SendParams) (SendOutcome, error) {
	var targets []db.Channel
	if c := params.pinned; c != nil {
		if c.OwnerId != params.OwnerID {
			return SendOutcome{}, newChannelNotFound(params.To)
		}
		if !c.Enabled {
			return SendOutcome{}, newChannelDisabled(c.Name)
		}
		targets = []db.Channel{*c}
	} else {
		var err error
		targets, err = s.ResolveTargets(ctx, params.OwnerID, params.To)
		if err != nil {
			return SendOutcome{}, err
		}
	}

	persist, err := s.CanPersist(ctx, params.AllowSaveMessage)
	if err != nil {
		return SendOutcome{}, err
	}
	if params.Async && !persist {
		return SendOutcome{}, newAsyncNotAllowed()
	}

	uuid := unsavedUUID
	if persist {
		token, err := randomToken(16)
		if err != nil {
			return SendOutcome{}, newInternal()
		}
		uuid = token
	}

	var messageRow *db.Message
	if persist {
		row, err := s.createMessage(ctx, params, targets, uuid)
		if err != nil {
			return SendOutcome{}, err
		}
		messageRow = &row
		s.broadcastMessageCreated(params.OwnerID, row)
	}

	deliverParams := deliverParams{
		ownerID:       params.OwnerID,
		username:      params.Username,
		allowEmail:    params.AllowSendEmailToOthers,
		message:       params.Message,
		overrideTo:    params.OverrideTo,
		messageRowPtr: messageRow,
	}

	if params.Async {
		// Background delivery must not inherit the request context: it is
		// cancelled as soon as the handler returns (Node has the same effect
		// because the promise keeps running detached).
		bgCtx := context.WithoutCancel(ctx)
		s.async.Add(1)
		go func() {
			defer s.async.Done()
			defer func() {
				// Node's `.catch(() => convergeAsync(id, null))`: an unexpected
				// failure converges to failed instead of leaving async_pending.
				if recovered := recover(); recovered != nil {
					s.convergeAsync(bgCtx, messageRow, nil, true)
				}
			}()
			outcomes, failed := s.deliverAll(bgCtx, targets, deliverParams)
			s.convergeAsync(bgCtx, messageRow, outcomes, failed)
		}()
		return SendOutcome{UUID: uuid, Status: StatusAsyncPending, Message: ""}, nil
	}

	outcomes, failed := s.deliverAll(ctx, targets, deliverParams)
	if failed {
		return SendOutcome{}, newInternal()
	}
	status := aggregate(outcomes)
	if messageRow != nil {
		if err := s.queries.SetMessageStatus(ctx, db.SetMessageStatusParams{Status: status, ID: messageRow.ID}); err != nil {
			return SendOutcome{}, newInternal()
		}
	}
	outcome := SendOutcome{UUID: uuid, Status: status}
	if status == StatusFailed {
		outcome.Message = firstFailure(outcomes)
	}
	return outcome, nil
}

// deliverParams is the data fan-out needs for one message; messageRowPtr is nil
// when the message is not persisted (delivery rows are then skipped).
type deliverParams struct {
	ownerID       int64
	username      string
	allowEmail    bool
	message       channels.Message
	overrideTo    *string
	messageRowPtr *db.Message
}

// messageID returns the persisted message id, or nil when not persisted.
func (p deliverParams) messageID() *int64 {
	if p.messageRowPtr == nil {
		return nil
	}
	id := p.messageRowPtr.ID
	return &id
}

// createMessage inserts the Message row. Field defaults mirror Node's create
// call: channelName/channelType come from the primary target (falling back to
// the selector and "none"), `to` is the override when present, and the status is
// pending or async_pending. createdAt is written explicitly because Prisma
// stores milliseconds and the DDL default is a residue.
func (s *DeliveryService) createMessage(ctx context.Context, params SendParams, targets []db.Channel, uuid string) (db.Message, error) {
	channelName := params.To
	channelType := channels.TypeNone
	var channelID sql.NullInt64
	if len(targets) > 0 {
		channelName = targets[0].Name
		channelType = targets[0].Type
		channelID = sql.NullInt64{Int64: targets[0].ID, Valid: true}
	}

	to := params.To
	if params.OverrideTo != nil {
		to = *params.OverrideTo
	}
	status := StatusPending
	if params.Async {
		status = StatusAsyncPending
	}
	renderMode := params.Message.RenderMode
	if renderMode == "" {
		renderMode = channels.RenderMarkdown
	}

	row, err := s.queries.CreateMessage(ctx, db.CreateMessageParams{
		OwnerID:     params.OwnerID,
		Uuid:        uuid,
		Title:       nullString(params.Message.Title),
		Description: nullString(params.Message.Description),
		Content:     nullString(params.Message.Content),
		Url:         nullString(params.Message.URL),
		ChannelName: channelName,
		ChannelType: channelType,
		To:          sql.NullString{String: to, Valid: to != ""},
		RenderMode:  renderMode,
		Status:      status,
		ChannelID:   channelID,
		CreatedAt:   s.now(),
	})
	if err != nil {
		return db.Message{}, newInternal()
	}
	return row, nil
}

// CanPersist mirrors `canPersist(params) = allowSaveMessage && options.getBool('MessagePersistenceEnabled')`.
// Exported because the push service needs the same answer for its async guard
// before it resolves any target.
func (s *DeliveryService) CanPersist(ctx context.Context, allowSaveMessage bool) (bool, error) {
	if !allowSaveMessage {
		return false, nil
	}
	options, err := LoadOptions(ctx, s.queries)
	if err != nil {
		return false, newInternal()
	}
	return options.Bool(optionMessagePersistenceEnabled), nil
}

// convergeAsync writes the final status of a background delivery. outcomes is
// nil when the fan-out itself failed, which Node maps to "failed".
func (s *DeliveryService) convergeAsync(ctx context.Context, messageRow *db.Message, outcomes []DeliveryOutcome, failed bool) {
	if messageRow == nil {
		return
	}
	status := StatusFailed
	if !failed {
		status = aggregate(outcomes)
	}
	if err := s.queries.SetMessageStatus(ctx, db.SetMessageStatusParams{Status: status, ID: messageRow.ID}); err != nil {
		slog.Error("async status write failed", "message_id", messageRow.ID)
	}
}

// DeliverAll runs the fan-out over already-resolved targets and returns the
// per-channel outcomes plus whether the fan-out itself failed. Exported for
// retry flows in T3.3 that already know their target rows.
func (s *DeliveryService) DeliverAll(ctx context.Context, targets []db.Channel, params SendParams) ([]DeliveryOutcome, bool) {
	return s.deliverAll(ctx, targets, deliverParams{
		ownerID:    params.OwnerID,
		username:   params.Username,
		allowEmail: params.AllowSendEmailToOthers,
		message:    params.Message,
		overrideTo: params.OverrideTo,
	})
}

// deliverAll mirrors Node's serial loop. `failed` reports an internal error
// (the only case Node's catch() treats as a fan-out failure).
func (s *DeliveryService) deliverAll(ctx context.Context, targets []db.Channel, params deliverParams) ([]DeliveryOutcome, bool) {
	outcomes := make([]DeliveryOutcome, 0, len(targets))
	for _, channel := range targets {
		if channel.Type == channels.TypeGroup {
			outcomes = append(outcomes, s.deliverGroup(ctx, channel, params)...)
			continue
		}
		outcomes = append(outcomes, s.deliverChannel(ctx, channel, params))
	}
	for _, outcome := range outcomes {
		if outcome.storageFailed {
			return outcomes, true
		}
	}
	return outcomes, false
}

// deliverGroup fans a group channel out to its configured children, mirroring
// deliverGroup in Node:
//
//   - no children configured -> one failed row on the group itself
//   - a deleted child id     -> one failed row named `已删除通道 #<id>`
//   - otherwise              -> the children's own rows, in configured order
func (s *DeliveryService) deliverGroup(ctx context.Context, group db.Channel, params deliverParams) []DeliveryOutcome {
	childIDs := groupChildIDs(group)
	if len(childIDs) == 0 {
		return []DeliveryOutcome{s.failDelivery(ctx, params, &group.ID, group.Name, "群组未配置子通道")}
	}

	children, err := s.queries.ListChannelsByIDsAndOwner(ctx, db.ListChannelsByIDsAndOwnerParams{
		OwnerID: params.ownerID,
		Ids:     childIDs,
	})
	if err != nil {
		return []DeliveryOutcome{s.failDelivery(ctx, params, &group.ID, group.Name, "子通道查询失败，无法投递")}
	}
	byID := make(map[int64]db.Channel, len(children))
	for _, child := range children {
		byID[child.ID] = child
	}

	outcomes := make([]DeliveryOutcome, 0, len(childIDs))
	for _, id := range childIDs {
		child, ok := byID[id]
		if !ok {
			name := "已删除通道 #" + strconv.FormatInt(id, 10)
			outcomes = append(outcomes, s.failDelivery(ctx, params, nil, name, "子通道已删除，无法投递"))
			continue
		}
		outcomes = append(outcomes, s.deliverChannel(ctx, child, params))
	}
	return outcomes
}

// deliverChannel sends to one channel and records the MessageDelivery row.
// The latency is measured around the whole adapter call, exactly like Node's
// `Date.now() - started`.
func (s *DeliveryService) deliverChannel(ctx context.Context, channel db.Channel, params deliverParams) DeliveryOutcome {
	started := s.now()

	var rowID *int64
	if messageID := params.messageID(); messageID != nil {
		row, err := s.queries.CreateDelivery(ctx, db.CreateDeliveryParams{
			MessageID:   *messageID,
			ChannelID:   sql.NullInt64{Int64: channel.ID, Valid: true},
			ChannelName: channel.Name,
			Status:      StatusPending,
			LatencyMs:   sql.NullInt64{},
			Error:       sql.NullString{},
			CreatedAt:   s.now(),
		})
		if err != nil {
			return storageFailure(*messageID, "create")
		}
		rowID = &row.ID
	}

	send := s.sendViaAdapter(ctx, channel, params)
	latency := s.now() - started
	status := StatusSuccess
	var errText *string
	if !send.ok {
		status = StatusFailed
		text := send.err
		if text == "" {
			text = "发送失败"
		}
		errText = &text
	}

	if rowID != nil {
		row, err := s.queries.FinishDelivery(ctx, db.FinishDeliveryParams{
			ID: *rowID, Status: status, LatencyMs: sql.NullInt64{Int64: latency, Valid: true}, Error: nullString(errText),
		})
		if err != nil {
			return storageFailure(*params.messageID(), "finish")
		}
		s.broadcastDeliveryUpdated(params.ownerID, row)
	}
	return DeliveryOutcome{
		ChannelID:   &channel.ID,
		ChannelName: channel.Name,
		Status:      status,
		LatencyMS:   latency,
		Error:       errText,
	}
}

// failDelivery records a delivery that never reached an adapter (missing child,
// unconfigured group) with latency 0, mirroring Node's failDelivery.
func (s *DeliveryService) failDelivery(ctx context.Context, params deliverParams, channelID *int64, channelName, reason string) DeliveryOutcome {
	text := reason
	if messageID := params.messageID(); messageID != nil {
		row, err := s.queries.CreateDelivery(ctx, db.CreateDeliveryParams{
			MessageID:   *messageID,
			ChannelID:   nullInt64(channelID),
			ChannelName: channelName,
			Status:      StatusFailed,
			LatencyMs:   sql.NullInt64{Int64: 0, Valid: true},
			Error:       sql.NullString{String: text, Valid: true},
			CreatedAt:   s.now(),
		})
		if err != nil {
			return storageFailure(*messageID, "record failure")
		}
		s.broadcastDeliveryUpdated(params.ownerID, row)
	}
	return DeliveryOutcome{
		ChannelID:   channelID,
		ChannelName: channelName,
		Status:      StatusFailed,
		LatencyMS:   0,
		Error:       &text,
	}
}

func storageFailure(messageID int64, operation string) DeliveryOutcome {
	slog.Error("delivery persistence failed", "message_id", messageID, "operation", operation)
	return DeliveryOutcome{Status: StatusFailed, storageFailed: true}
}

type adapterOutcome struct {
	ok  bool
	err string
}

// sendViaAdapter resolves the adapter and performs one send, translating every
// failure mode into the same text Node uses:
//
//	no adapter       -> `不支持的通道类型：<type>`
//	channel disabled -> `渠道 <name> 已被禁用`
//	adapter returned failure -> its message (default `发送失败`)
//	adapter panicked -> the panic text (Node catches the throw)
func (s *DeliveryService) sendViaAdapter(ctx context.Context, channel db.Channel, params deliverParams) (outcome adapterOutcome) {
	adapter, ok := channels.GetFrom(s.registry, channel.Type)
	if !ok {
		return adapterOutcome{ok: false, err: "不支持的通道类型：" + channel.Type}
	}
	if !channel.Enabled {
		return adapterOutcome{ok: false, err: "渠道 " + channel.Name + " 已被禁用"}
	}

	cfg := DecryptConfig(s.decrypt, channel.Config)
	sc := channels.SendContext{
		UserID:                 params.ownerID,
		Username:               params.username,
		AllowSendEmailToOthers: params.allowEmail,
		ChannelName:            channel.Name,
		OverrideTo:             params.overrideTo,
	}

	defer func() {
		if recovered := recover(); recovered != nil {
			outcome = adapterOutcome{ok: false, err: fmt.Sprint(recovered)}
		}
	}()

	result := adapter.Send(ctx, cfg, params.message, sc)
	if !result.Success {
		if result.Message != "" {
			return adapterOutcome{ok: false, err: result.Message}
		}
		return adapterOutcome{ok: false, err: "发送失败"}
	}
	return adapterOutcome{ok: true}
}

// aggregate mirrors Node's aggregate(): no outcomes is a failure, all-success
// is success, a mix is partial, all-failure is failed.
func aggregate(outcomes []DeliveryOutcome) string {
	if len(outcomes) == 0 {
		return StatusFailed
	}
	succeeded := 0
	for _, outcome := range outcomes {
		if outcome.Status == StatusSuccess {
			succeeded++
		}
	}
	switch {
	case succeeded == len(outcomes):
		return StatusSuccess
	case succeeded > 0:
		return StatusPartial
	default:
		return StatusFailed
	}
}

// firstFailure returns the first failed outcome's error text (Node surfaces it
// as the push response message), or "" when nothing failed.
func firstFailure(outcomes []DeliveryOutcome) string {
	for _, outcome := range outcomes {
		if outcome.Status == StatusFailed && outcome.Error != nil {
			return *outcome.Error
		}
	}
	return ""
}

// groupChildIDs mirrors groupChildIds: `config.other` is a comma-separated list
// of numeric channel ids; blanks, non-numbers and duplicates are dropped.
func groupChildIDs(group db.Channel) []int64 {
	if group.Type != channels.TypeGroup {
		return nil
	}
	cfg := DecryptConfig(nil, group.Config)
	raw := cfg["other"]
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	seen := make(map[int64]bool)
	ids := make([]int64, 0, 4)
	for _, part := range strings.Split(raw, ",") {
		text := strings.TrimSpace(part)
		if text == "" {
			continue
		}
		id, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

// broadcastMessageCreated emits message.created on the owner's SSE stream.
func (s *DeliveryService) broadcastMessageCreated(ownerID int64, row db.Message) {
	if s.hub == nil {
		return
	}
	s.hub.BroadcastTo(ownerID, realtime.EventMessageCreated, realtime.MessageSummary{
		ID:          row.ID,
		UUID:        row.Uuid,
		Title:       stringPointer(row.Title),
		ChannelName: row.ChannelName,
		ChannelType: row.ChannelType,
		To:          stringPointer(row.To),
		Status:      row.Status,
		CreatedAt:   isoTimestamp(row.CreatedAt),
	})
}

// broadcastDeliveryUpdated emits delivery.updated with the delivery view Node
// publishes (deliveryView in delivery.service.ts).
func (s *DeliveryService) broadcastDeliveryUpdated(ownerID int64, row db.MessageDelivery) {
	if s.hub == nil {
		return
	}
	if ownerID == 0 {
		return
	}
	s.hub.BroadcastTo(ownerID, realtime.EventDeliveryUpdated, realtime.DeliveryView{
		ID:          row.ID,
		MessageID:   &row.MessageId,
		ChannelID:   int64Pointer(row.ChannelId),
		ChannelName: row.ChannelName,
		Status:      row.Status,
		LatencyMS:   int64Pointer(row.LatencyMs),
		Error:       stringPointer(row.Error),
		CreatedAt:   isoTimestamp(row.CreatedAt),
	})
}

// isoTimestamp renders Prisma's millisecond timestamp the way Node's
// `toISOString()` does: UTC with exactly three fractional digits and a Z.
func isoTimestamp(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

// randomToken mirrors randomToken(bytes): hex of n random bytes, used for
// Message.uuid (32 lowercase hex characters for the default 16 bytes).
func randomToken(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// nullString converts an optional string to sql.NullString.
func nullString(value *string) sql.NullString {
	if value == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *value, Valid: true}
}

// stringPointer converts sql.NullString to *string (nil when NULL).
func stringPointer(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	text := value.String
	return &text
}

// int64Pointer converts sql.NullInt64 to *int64 (nil when NULL).
func int64Pointer(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	number := value.Int64
	return &number
}

// nullInt64 converts an optional int64 to sql.NullInt64.
func nullInt64(value *int64) sql.NullInt64 {
	if value == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *value, Valid: true}
}

// IsNoRows reports whether err is sql.ErrNoRows; the push service uses it to
// distinguish "no such user/channel" from a real database failure.
func IsNoRows(err error) bool { return errors.Is(err, sql.ErrNoRows) }
