package push

import (
	"context"

	"github.com/leunghope/nectarpush/apps/api-go/internal/channels"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/bark"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/client"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/corp"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/corp_app"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/ding"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/discord"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/group"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/lark"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/lark_app"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/one_bot"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/telegram"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/tencent_alarm"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/test"
	"github.com/leunghope/nectarpush/apps/api-go/internal/channels/webhook"
	"github.com/leunghope/nectarpush/apps/api-go/internal/db"
)

// NoneAdapter is the Go port of apps/api/src/channels/none/none.adapter.ts
// (type `none`, hidden from the "new channel" list but still delivered to for
// channels that already use it). It accepts every message and does nothing,
// which models "message stored, not pushed anywhere".
//
// The push module registers it because it is the only channel type whose send
// is both meaningful and side-effect free in stage 3; without it every push to
// a `none` channel would report `不支持的通道类型：none`, which is not what Node
// does. Stage 4 may move it next to the other senders unchanged.
type NoneAdapter struct{}

// Type implements channels.Adapter.
func (NoneAdapter) Type() string { return channels.TypeNone }

// noneResultMessage mirrors `已入库（不推送）`.
const noneResultMessage = "已入库（不推送）"

// Send implements channels.Adapter: always succeeds.
func (NoneAdapter) Send(_ context.Context, _ map[string]string, _ channels.Message, _ channels.SendContext) channels.Result {
	return channels.Result{Success: true, Message: noneResultMessage}
}

// DefaultRegistry returns the full built-in adapter set — all 16 channel types
// of apps/api/src/channels/registry.ts:23-39, registered in that order.
//
// email (a full port) and none (store-only) are implemented in this package;
// the other 14 are stage-4 subpackages under internal/channels/<type>, each
// exposing New() channels.Adapter. Registration goes through those constructors
// on purpose: a wave implementing one adapter only touches its own directory,
// never this file, which is what lets the remaining 14 run in parallel.
//
// The delivery core depends on channels.Registry only, so adding a sender here
// is invisible to it; a type missing from this map would regress to the
// `不支持的通道类型：<type>` failure. internal/channels/default_registry_test.go
// pins this set against the descriptors in both directions.
func DefaultRegistry(queries *db.Queries) channels.MapRegistry {
	return channels.MapRegistry{
		channels.TypeEmail:        NewEmailAdapter(queries),
		channels.TypeTelegram:     telegram.New(),
		channels.TypeDiscord:      discord.New(),
		channels.TypeDing:         ding.New(),
		channels.TypeLark:         lark.New(),
		channels.TypeBark:         bark.New(),
		channels.TypeWebhook:      webhook.New(),
		channels.TypeClient:       client.New(),
		channels.TypeGroup:        group.New(),
		channels.TypeNone:         NoneAdapter{},
		channels.TypeTest:         test.New(),
		channels.TypeCorpApp:      corp_app.New(),
		channels.TypeCorp:         corp.New(),
		channels.TypeLarkApp:      lark_app.New(),
		channels.TypeOneBot:       one_bot.New(),
		channels.TypeTencentAlarm: tencent_alarm.New(),
	}
}
