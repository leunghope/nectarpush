package channels

// Static channel-adapter registry (T3.0).
//
// This file is the Go counterpart of apps/api/src/channels/registry.ts plus the
// per-adapter metadata literals under apps/api/src/channels/*. It is the single
// source of truth for:
//
//   - which channel types exist (16),
//   - the order in which they are listed (registry.ts:23-39),
//   - the frontend-facing metadata every type exposes: display name, status
//     (core|draft), hidden flag, capabilities and configSchema, plus the
//     Chinese setup guide from apps/api/src/channels/guides.ts.
//
// Everything here is a compile-time constant: no database read, no I/O. That is
// deliberate — the frontend renders the channel form from this metadata, so a
// missing field or a mistyped label breaks the form regardless of DB state. Do
// not move any of it behind a query (the stage-3 plan's "channel.sql" is NOT
// needed for ListChannelTypes).
//
// JSON shapes mirror ChannelsService.types()
// (apps/api/src/modules/channels/channels.service.ts:91):
//
//	{ "type": ..., "display_name": ..., "status": ..., "hidden": ...,
//	  "capabilities": {title,description,content,url,to,markdown,to_mode},
//	  "guide": {...}?, "config_schema": {"fields": [...]},
//	  "items": [...], "total": 16 }
//
// Two serialization details matter for byte-level parity with Node:
//
//   - Node omits config-field keys whose value is null (the service spreads
//     `...(f.placeholder !== null ? {placeholder: f.placeholder} : {})`), so
//     ConfigField's optional members are pointers with `omitempty`. Encoding a
//     nil pointer as JSON null would add keys Node never sends.
//   - `hidden` is always emitted (`a.hidden === true`), and `config_schema.fields`
//     is always an array — `none` has an empty one, serialized as [] and not null.
//
// Stage 4 attaches send behaviour: define a Sender-style interface plus a
// map keyed by the Type* constants below in adapter.go, and resolve metadata
// through Get/List. Keep this file's ordering and metadata literals intact.

// Status values for Descriptor.Status (adapter.interface.ts:71).
const (
	// StatusCore marks a fully implemented adapter (Node: status 'core').
	StatusCore = "core"
	// StatusDraft marks a skeleton adapter that cannot really send yet
	// (Node: DraftAdapterBase, status 'draft').
	StatusDraft = "draft"
)

// Channel type identifiers. They are part of the API contract: the frontend,
// tokens and stored channels all key on these exact strings. Note that the
// WeChat test-account type is `test` while the display name is 微信测试号, and
// QQ/OneBot is `one_bot` (never `one_api`).
const (
	TypeEmail        = "email"
	TypeTelegram     = "telegram"
	TypeDiscord      = "discord"
	TypeDing         = "ding"
	TypeLark         = "lark"
	TypeBark         = "bark"
	TypeWebhook      = "webhook"
	TypeClient       = "client"
	TypeGroup        = "group"
	TypeNone         = "none"
	TypeTest         = "test"
	TypeCorpApp      = "corp_app"
	TypeCorp         = "corp"
	TypeLarkApp      = "lark_app"
	TypeOneBot       = "one_bot"
	TypeTencentAlarm = "tencent_alarm"
)

// ToMode values for Capabilities.ToMode (adapter.interface.ts:33). The
// frontend uses this to pick the wording/validation of the `to` field.
const (
	// ToModeRecipient addresses one recipient (email address, OpenID).
	ToModeRecipient = "recipient"
	// ToModeMention accepts an @-mention list (钉钉 / 企业微信).
	ToModeMention = "@mention"
	// ToModeChat addresses a chat/conversation id (Telegram chat, QQ number).
	ToModeChat = "chat"
	// ToModeNone ignores `to` entirely.
	ToModeNone = "none"
)

// ConfigField.Type values (adapter.interface.ts:48).
const (
	FieldTypeString      = "string"
	FieldTypePassword    = "password"
	FieldTypeNumber      = "number"
	FieldTypeBoolean     = "boolean"
	FieldTypeSelect      = "select"
	FieldTypeMultiselect = "multiselect"
	FieldTypeTextarea    = "textarea"
)

// OptionsSourceChannels tells the frontend to fill a field's options from the
// requesting user's own channels (value = channel id as a string). Used by the
// group adapter for its child-channel picker.
const OptionsSourceChannels = "channels"

// Capabilities mirrors the TS `Capabilities` interface: six booleans plus the
// `to` addressing mode. All seven keys are always emitted, `false` included.
type Capabilities struct {
	Title       bool   `json:"title"`
	Description bool   `json:"description"`
	Content     bool   `json:"content"`
	URL         bool   `json:"url"`
	To          bool   `json:"to"`
	Markdown    bool   `json:"markdown"`
	ToMode      string `json:"to_mode"`
}

// ConfigField is one row of the frontend-generated channel form.
//
// Optional members are pointers so that "absent" (nil, omitted by `omitempty`)
// stays distinguishable from the empty string, exactly like Node's null-check
// spreads. Do not drop `omitempty`: it is what keeps the payload byte-identical.
type ConfigField struct {
	Key         string   `json:"key"`
	Label       string   `json:"label"`
	Type        string   `json:"type"`
	Required    bool     `json:"required"`
	Secret      bool     `json:"secret"`
	Placeholder *string  `json:"placeholder,omitempty"`
	Help        *string  `json:"help,omitempty"`
	Default     *string  `json:"default,omitempty"`
	Options     []string `json:"options,omitempty"`
	// OptionsSource is either empty (omitted) or OptionsSourceChannels.
	OptionsSource string `json:"options_source,omitempty"`
}

// ConfigSchema is the form description of one adapter: {"fields":[...]}.
// Fields is never nil so it encodes as [] for adapters without configuration.
type ConfigSchema struct {
	Fields []ConfigField `json:"fields"`
}

// GuideLink is one documentation link rendered under the protocol type.
type GuideLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// Guide is the Chinese setup guide merged into a descriptor from
// apps/api/src/channels/guides.ts. Steps/Links are non-nil so they encode as
// arrays; Note is optional and omitted when absent.
type Guide struct {
	Summary string      `json:"summary"`
	Steps   []string    `json:"steps"`
	Links   []GuideLink `json:"links"`
	Note    *string     `json:"note,omitempty"`
}

// Descriptor is one entry of GET /api/channels/types, matching the
// ChannelTypeDescriptor schema (minus the generated client's null-pointer
// quirks — see the file comment).
type Descriptor struct {
	Type         string       `json:"type"`
	DisplayName  string       `json:"display_name"`
	Status       string       `json:"status"`
	Hidden       bool         `json:"hidden"`
	Capabilities Capabilities `json:"capabilities"`
	// Guide is optional in the contract; all 16 current types have one, so it
	// is always non-nil today. Keep omitempty for future types without a guide.
	Guide        *Guide       `json:"guide,omitempty"`
	ConfigSchema ConfigSchema `json:"config_schema"`
}

// TypeList is the payload of GET /api/channels/types:
// {"items":[...],"total":16} (channels.service.ts:91-113).
type TypeList struct {
	Items []Descriptor `json:"items"`
	Total int          `json:"total"`
}

// str returns a pointer to s for the optional ConfigField/Guide members.
func str(s string) *string { return &s }

// registry is ordered exactly like apps/api/src/channels/registry.ts:23-39:
// email, telegram, discord, ding, lark, bark, webhook, client, group, none,
// test, corp_app, corp, lark_app, one_bot, tencent_alarm.
//
// Tests pin this order with a hard-coded list; never reorder without updating
// the Node registry, the golden file and the test together.
var registry = []Descriptor{
	{
		Type:        TypeEmail,
		DisplayName: "邮件",
		Status:      StatusCore,
		Hidden:      false,
		Capabilities: Capabilities{
			Title:       true,
			Description: true,
			Content:     true,
			To:          true,
			Markdown:    true,
			ToMode:      ToModeRecipient,
		},
		Guide: &Guide{
			Summary: "把消息发送到邮箱；绑定邮箱后系统会自动创建同名通道。",
			Steps: []string{
				"在「个人设置」中绑定并验证邮箱。",
				"发送时目标填自己的邮箱；向他人邮箱发送需要管理员授权。",
				"通道名称固定为 email，删除后重新绑定会再次创建。",
			},
			Links: []GuideLink{
				{Label: "邮件通道说明", URL: "https://github.com/leunghope/nectarpush#readme"},
			},
		},
		ConfigSchema: ConfigSchema{
			Fields: []ConfigField{
				{
					Key:         "account_id",
					Label:       "收件邮箱",
					Type:        FieldTypeString,
					Required:    true,
					Secret:      false,
					Placeholder: str("you@example.com"),
				},
			},
		},
	},
	{
		Type:        TypeTelegram,
		DisplayName: "Telegram",
		Status:      StatusCore,
		Hidden:      false,
		Capabilities: Capabilities{
			Description: true,
			Content:     true,
			To:          true,
			ToMode:      ToModeChat,
		},
		Guide: &Guide{
			Summary: "通过 Telegram 机器人把消息发到指定会话。",
			Steps: []string{
				"在 @BotFather 创建机器人并复制 Bot Token。",
				"给机器人发送一条消息，再通过 @userinfobot 或 getUpdates 获取 Chat ID。",
				"把 Token 与 Chat ID 填入下方字段并保存。",
			},
			Links: []GuideLink{
				{Label: "创建机器人", URL: "https://core.telegram.org/bots#how-do-i-create-a-bot"},
				{Label: "获取 Chat ID", URL: "https://api.telegram.org/bots/api#getupdates"},
			},
			Note: str("Token 泄露等同于机器人被接管，请勿分享。"),
		},
		ConfigSchema: ConfigSchema{
			Fields: []ConfigField{
				{
					Key:         "secret",
					Label:       "Bot Token",
					Type:        FieldTypePassword,
					Required:    true,
					Secret:      true,
					Placeholder: str("123456:AAH…"),
				},
				{
					Key:      "account_id",
					Label:    "Chat ID",
					Type:     FieldTypeString,
					Required: true,
					Secret:   false,
				},
			},
		},
	},
	{
		Type:        TypeDiscord,
		DisplayName: "Discord",
		Status:      StatusCore,
		Hidden:      false,
		Capabilities: Capabilities{
			Description: true,
			Content:     true,
			To:          true,
			ToMode:      ToModeNone,
		},
		Guide: &Guide{
			Summary: "向 Discord 频道发送消息，使用频道 Webhook 地址。",
			Steps: []string{
				"打开频道设置 → 整合 → Webhook。",
				"新建 Webhook 并复制 Webhook URL。",
				"把 URL 填入下方字段并保存。",
			},
			Links: []GuideLink{
				{Label: "Discord Webhook 文档", URL: "https://support.discord.com/hc/articles/228383668"},
			},
		},
		ConfigSchema: ConfigSchema{
			Fields: []ConfigField{
				{
					Key:         "url",
					Label:       "Webhook URL",
					Type:        FieldTypePassword,
					Required:    true,
					Secret:      true,
					Placeholder: str("https://discord.com/api/webhooks/…"),
				},
			},
		},
	},
	{
		Type:        TypeDing,
		DisplayName: "钉钉群机器人",
		Status:      StatusCore,
		Hidden:      false,
		Capabilities: Capabilities{
			Title:       true,
			Description: true,
			Content:     true,
			URL:         true,
			To:          true,
			Markdown:    true,
			ToMode:      ToModeMention,
		},
		Guide: &Guide{
			Summary: "向钉钉群发送消息，支持加签校验。",
			Steps: []string{
				"在钉钉群设置 → 机器人 → 添加自定义机器人。",
				"安全设置选择「加签」，复制 Webhook 地址与加签密钥。",
				"分别填入 url 与 secret 字段。",
			},
			Links: []GuideLink{
				{Label: "钉钉自定义机器人", URL: "https://open.dingtalk.com/document/robots/custom-robot-access"},
			},
		},
		ConfigSchema: ConfigSchema{
			Fields: []ConfigField{
				{
					Key:         "url",
					Label:       "Webhook 地址",
					Type:        FieldTypeString,
					Required:    true,
					Secret:      false,
					Placeholder: str("https://oapi.dingtalk.com/robot/send?access_token=…"),
				},
				{
					Key:      "secret",
					Label:    "加签密钥",
					Type:     FieldTypePassword,
					Required: false,
					Secret:   true,
					Help:     str("安全设置选择“加签”时填 SEC 开头的密钥"),
				},
			},
		},
	},
	{
		Type:        TypeLark,
		DisplayName: "飞书群机器人",
		Status:      StatusCore,
		Hidden:      false,
		Capabilities: Capabilities{
			Description: true,
			Content:     true,
			To:          true,
			Markdown:    true,
			ToMode:      ToModeNone,
		},
		Guide: &Guide{
			Summary: "向飞书群发送消息，使用自定义机器人 Webhook。",
			Steps: []string{
				"在飞书群设置 → 群机器人 → 添加自定义机器人。",
				"复制 Webhook 地址；如开启签名校验，同时复制密钥。",
				"分别填入 url 与 secret 字段。",
			},
			Links: []GuideLink{
				{Label: "飞书自定义机器人", URL: "https://open.feishu.cn/document/client-docs/bot-v3/add-custom-bot"},
			},
		},
		ConfigSchema: ConfigSchema{
			Fields: []ConfigField{
				{
					Key:         "url",
					Label:       "Webhook 地址",
					Type:        FieldTypeString,
					Required:    true,
					Secret:      false,
					Placeholder: str("https://open.feishu.cn/open-apis/bot/v2/…"),
				},
				{
					Key:      "secret",
					Label:    "签名密钥",
					Type:     FieldTypePassword,
					Required: false,
					Secret:   true,
				},
			},
		},
	},
	{
		Type:        TypeBark,
		DisplayName: "Bark",
		Status:      StatusCore,
		Hidden:      false,
		Capabilities: Capabilities{
			Title:       true,
			Description: true,
			Content:     true,
			URL:         true,
			Markdown:    true,
			ToMode:      ToModeNone,
		},
		Guide: &Guide{
			Summary: "推送到 Bark iOS 客户端（APNs 通知）。",
			Steps: []string{
				"在 Bark App 中复制带 Push Key 的推送地址。",
				"地址可直接作为 url；也可只填 Push Key 到 secret。",
				"保存后点击「测试发送」确认手机收到通知。",
			},
			Links: []GuideLink{
				{Label: "Bark 项目主页", URL: "https://github.com/Finb/Bark"},
			},
		},
		ConfigSchema: ConfigSchema{
			Fields: []ConfigField{
				{
					Key:      "url",
					Label:    "Bark 服务地址",
					Type:     FieldTypeString,
					Required: false,
					Secret:   false,
					Default:  str("https://api.day.app"),
					Help:     str("自建 Bark 服务填自己的地址，默认官方"),
				},
				{
					Key:      "secret",
					Label:    "Push Key",
					Type:     FieldTypePassword,
					Required: true,
					Secret:   true,
				},
			},
		},
	},
	{
		Type:        TypeWebhook,
		DisplayName: "Webhook",
		Status:      StatusCore,
		Hidden:      false,
		Capabilities: Capabilities{
			Title:       true,
			Description: true,
			Content:     true,
			URL:         true,
			To:          true,
			Markdown:    true,
			ToMode:      ToModeNone,
		},
		Guide: &Guide{
			Summary: "把消息 POST 到任意 HTTPS 地址，可自定义 JSON 模板。",
			Steps: []string{
				"准备一个可接收 POST 的 HTTPS 接口。",
				"按需在 other 字段填写 JSON 模板，可用 $title / $description / $content / $url / $to 占位。",
				"保存后测试发送，确认对端返回 2xx。",
			},
			Links: []GuideLink{
				{Label: "Webhook 模板说明", URL: "https://github.com/leunghope/nectarpush#readme"},
			},
			Note: str("出于安全考虑，目标地址不能指向本服务自身。"),
		},
		ConfigSchema: ConfigSchema{
			Fields: []ConfigField{
				{
					Key:         "url",
					Label:       "请求地址",
					Type:        FieldTypeString,
					Required:    true,
					Secret:      false,
					Placeholder: str("https://example.com/webhook"),
					Help:        str("必须为 HTTPS，且不能指向本服务"),
				},
				{
					Key:      "other",
					Label:    "请求模板",
					Type:     FieldTypeTextarea,
					Required: false,
					Secret:   false,
					Help:     str(`JSON 模板，支持变量 $title/$description/$content/$url/$to，默认 {"text":"$title $description"}`),
				},
			},
		},
	},
	{
		Type:        TypeClient,
		DisplayName: "WebSocket 客户端",
		Status:      StatusCore,
		Hidden:      false,
		Capabilities: Capabilities{
			Title:       true,
			Description: true,
			ToMode:      ToModeNone,
		},
		Guide: &Guide{
			Summary: "浏览器或脚本通过 WebSocket 实时接收消息。",
			Steps: []string{
				"保存后复制通道连接密钥。",
				"连接 /ws/client 并在握手时携带该密钥。",
				"保持连接即可实时收到推送。",
			},
			Links: []GuideLink{
				{Label: "WebSocket 协议", URL: "https://github.com/leunghope/nectarpush#readme"},
			},
		},
		ConfigSchema: ConfigSchema{
			Fields: []ConfigField{
				{
					Key:      "secret",
					Label:    "连接密钥",
					Type:     FieldTypePassword,
					Required: true,
					Secret:   true,
					Help:     str("客户端连接 /ws/client 时使用该密钥鉴权"),
				},
			},
		},
	},
	{
		Type:        TypeGroup,
		DisplayName: "群组",
		Status:      StatusCore,
		Hidden:      false,
		Capabilities: Capabilities{
			ToMode: ToModeNone,
		},
		Guide: &Guide{
			Summary: "把消息转发到同账号下的多个子通道。",
			Steps: []string{
				"先在下方选择要纳入的子通道。",
				"保存后用「测试发送」检查各子通道的投递结果。",
				"不支持选择自身或嵌套群组，避免循环转发。",
			},
			Links: []GuideLink{
				{Label: "群组通道说明", URL: "https://github.com/leunghope/nectarpush#readme"},
			},
		},
		ConfigSchema: ConfigSchema{
			Fields: []ConfigField{
				{
					Key:           "other",
					Label:         "子通道",
					Type:          FieldTypeMultiselect,
					Required:      true,
					Secret:        false,
					Help:          str("从你已有的通道中勾选；一次发送会同时扇出到全部子通道"),
					OptionsSource: OptionsSourceChannels,
				},
			},
		},
	},
	{
		Type:        TypeNone,
		DisplayName: "不推送",
		Status:      StatusCore,
		// Hidden: kept for existing channels and API compatibility, but no
		// longer offered in the "new channel" type list.
		Hidden: true,
		Capabilities: Capabilities{
			Description: true,
			Content:     true,
			URL:         true,
			ToMode:      ToModeNone,
		},
		Guide: &Guide{
			Summary: "不实际推送，仅在工作台记录消息（存量兼容，新建列表已隐藏）。",
			Steps: []string{
				"选择该类型后消息只会写入历史，不会发往任何外部服务。",
			},
			Links: []GuideLink{},
		},
		ConfigSchema: ConfigSchema{
			Fields: []ConfigField{},
		},
	},
	{
		Type:        TypeTest,
		DisplayName: "微信测试号",
		Status:      StatusCore,
		Hidden:      false,
		Capabilities: Capabilities{
			Title:       true,
			Description: true,
			Content:     true,
			URL:         true,
			To:          true,
			Markdown:    true,
			ToMode:      ToModeRecipient,
		},
		Guide: &Guide{
			Summary: "通过微信测试号的模板消息接口推送，需要测试号 AppID / AppSecret、接收者 OpenID 与模板 ID。",
			Steps: []string{
				"在微信公众平台申请测试号，在「开发 → 开发参数」获取 AppID 与 AppSecret。",
				"在「模板消息」中创建模板并复制模板 ID。",
				"获取接收者（关注测试号的用户）的 OpenID，填入下方字段后保存。",
			},
			Links: []GuideLink{
				{Label: "微信测试号", URL: "https://mp.weixin.qq.com/debug/cgi-bin/sandbox?t=sandbox/login"},
			},
			Note: str("模板字段由测试号后台的模板决定，多余键微信可能返回 47003（参数与模板不匹配），失败时会透传上游原文；模板消息一般仅认证服务号可申请，测试号是否仍保留该权限以实测为准。"),
		},
		ConfigSchema: ConfigSchema{
			Fields: []ConfigField{
				{
					Key:      "app_id",
					Label:    "AppID",
					Type:     FieldTypeString,
					Required: true,
					Secret:   false,
				},
				{
					Key:      "secret",
					Label:    "AppSecret",
					Type:     FieldTypePassword,
					Required: true,
					Secret:   true,
				},
				{
					Key:      "account_id",
					Label:    "接收者 OpenID",
					Type:     FieldTypeString,
					Required: true,
					Secret:   false,
				},
				{
					Key:      "template_id",
					Label:    "模板 ID",
					Type:     FieldTypeString,
					Required: true,
					Secret:   false,
					Help:     str("微信后台「模板消息」里复制的模板 ID"),
				},
			},
		},
	},
	{
		Type:        TypeCorpApp,
		DisplayName: "企业微信应用号",
		Status:      StatusCore,
		Hidden:      false,
		Capabilities: Capabilities{
			Title:       true,
			Description: true,
			Content:     true,
			URL:         true,
			To:          true,
			Markdown:    true,
			ToMode:      ToModeMention,
		},
		Guide: &Guide{
			Summary: "通过企业微信应用号发送应用消息，支持 markdown / text / 图文卡片三种类型。",
			Steps: []string{
				"在企业微信管理后台「应用管理」创建自建应用，获取 CorpID 与应用 Secret。",
				"记录应用对应的 AgentID，并确认「接收消息」已配置。",
				"填写接收成员（多人用 | 分隔，@all 表示全员）并保存，测试发送确认收到。",
			},
			Links: []GuideLink{
				{Label: "企业微信应用", URL: "https://developer.work.weixin.qq.com/document/path/90664"},
			},
			Note: str("需要应用已配置可信 IP 与消息接收；textcard 模式下正文为单段文本，链接以 url 为准。"),
		},
		ConfigSchema: ConfigSchema{
			Fields: []ConfigField{
				{
					Key:      "app_id",
					Label:    "CorpID",
					Type:     FieldTypeString,
					Required: true,
					Secret:   false,
				},
				{
					Key:      "secret",
					Label:    "CorpSecret",
					Type:     FieldTypePassword,
					Required: true,
					Secret:   true,
				},
				{
					Key:      "account_id",
					Label:    "AgentID",
					Type:     FieldTypeString,
					Required: true,
					Secret:   false,
				},
				{
					Key:      "to_user",
					Label:    "接收成员",
					Type:     FieldTypeString,
					Required: false,
					Secret:   false,
					Default:  str("@all"),
					Help:     str("成员账号，多人用 | 分隔，@all 表示全员"),
				},
				{
					Key:      "msg_type",
					Label:    "消息类型",
					Type:     FieldTypeSelect,
					Required: false,
					Secret:   false,
					Default:  str("markdown"),
					Options:  []string{"markdown", "text", "textcard"},
				},
			},
		},
	},
	{
		Type:        TypeCorp,
		DisplayName: "企业微信群机器人",
		Status:      StatusCore,
		Hidden:      false,
		Capabilities: Capabilities{
			Description: true,
			Content:     true,
			URL:         true,
			To:          true,
			Markdown:    true,
			ToMode:      ToModeMention,
		},
		Guide: &Guide{
			Summary: "向企业微信群发送消息，支持 markdown；填写 @ 成员时自动降级为 text 以支持 @。",
			Steps: []string{
				"在企业微信群「群机器人」中添加机器人，复制 Webhook 地址。",
				"按需填写要 @ 的成员 userid，多个用 | 分隔，@all 表示全员。",
				"保存后用「测试发送」确认群里收到消息。",
			},
			Links: []GuideLink{
				{Label: "企业微信群机器人", URL: "https://developer.work.weixin.qq.com/document/path/91770"},
			},
			Note: str("企微 markdown 不支持 @，填写 @ 成员时将改用 text + mentioned_list，标题会并入正文。"),
		},
		ConfigSchema: ConfigSchema{
			Fields: []ConfigField{
				{
					Key:         "url",
					Label:       "Webhook 地址",
					Type:        FieldTypeString,
					Required:    true,
					Secret:      false,
					Placeholder: str("https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=…"),
				},
				{
					Key:      "mentioned",
					Label:    "@ 成员",
					Type:     FieldTypeString,
					Required: false,
					Secret:   false,
					Help:     str("要 @ 的成员 userid，多个用 | 分隔，@all 表示全员；企微 markdown 不支持 @，填写后将自动改用 text 消息"),
				},
			},
		},
	},
	{
		Type:        TypeLarkApp,
		DisplayName: "飞书自建应用",
		Status:      StatusCore,
		Hidden:      false,
		Capabilities: Capabilities{
			Description: true,
			Content:     true,
			To:          true,
			Markdown:    true,
			ToMode:      ToModeMention,
		},
		Guide: &Guide{
			Summary: "通过飞书自建应用机器人发送消息，支持 text 与交互卡片，目标可为会话、用户或邮箱。",
			Steps: []string{
				"在飞书开放平台创建企业自建应用，获取 App ID 与 App Secret。",
				"开启「机器人」能力并申请 im:message:send_as_bot 权限，发布应用使其生效。",
				"在下方选择接收 ID 类型并填写对应接收 ID，保存后测试发送。",
			},
			Links: []GuideLink{
				{Label: "飞书开放平台", URL: "https://open.feishu.cn/document/home/index"},
			},
			Note: str("应用需开启机器人能力并授予 im:message:send_as_bot 权限；接收 ID 类型需与接收 ID 的实际形态一致。"),
		},
		ConfigSchema: ConfigSchema{
			Fields: []ConfigField{
				{
					Key:      "app_id",
					Label:    "App ID",
					Type:     FieldTypeString,
					Required: true,
					Secret:   false,
				},
				{
					Key:      "secret",
					Label:    "App Secret",
					Type:     FieldTypePassword,
					Required: true,
					Secret:   true,
				},
				{
					Key:      "receive_id_type",
					Label:    "接收 ID 类型",
					Type:     FieldTypeSelect,
					Required: false,
					Secret:   false,
					Default:  str("chat_id"),
					Options:  []string{"chat_id", "open_id", "user_id", "union_id", "email"},
				},
				{
					Key:      "receive_id",
					Label:    "接收 ID",
					Type:     FieldTypeString,
					Required: true,
					Secret:   false,
				},
				{
					Key:      "msg_type",
					Label:    "消息类型",
					Type:     FieldTypeSelect,
					Required: false,
					Secret:   false,
					Default:  str("text"),
					Options:  []string{"text", "interactive"},
				},
			},
		},
	},
	{
		Type:        TypeOneBot,
		DisplayName: "QQ（OneBot）",
		Status:      StatusCore,
		Hidden:      false,
		Capabilities: Capabilities{
			Content: true,
			To:      true,
			ToMode:  ToModeChat,
		},
		Guide: &Guide{
			Summary: "通过 OneBot 11 协议的 HTTP 接口，向 QQ 私聊或群聊发送消息。",
			Steps: []string{
				"准备 OneBot 实现（如 NapCat / go-cqhttp）并暴露 HTTP 服务。",
				"按服务安全设置填写 Access Token（未开启鉴权可留空）。",
				"选择目标类型：私聊填 QQ 号，群聊填群号，保存后测试发送。",
			},
			Links: []GuideLink{
				{Label: "OneBot 标准", URL: "https://github.com/botuniverse/onebot-11"},
			},
			Note: str("不使用 one_api 命名，类型固定为 one_bot。"),
		},
		ConfigSchema: ConfigSchema{
			Fields: []ConfigField{
				{
					Key:         "url",
					Label:       "OneBot 服务地址",
					Type:        FieldTypeString,
					Required:    true,
					Secret:      false,
					Placeholder: str("http://127.0.0.1:8080"),
					Help:        str("OneBot 实现（如 NapCat / go-cqhttp）的 HTTP 服务地址，无需带 /send_msg 后缀"),
				},
				{
					Key:      "secret",
					Label:    "Access Token",
					Type:     FieldTypePassword,
					Required: false,
					Secret:   true,
				},
				{
					Key:      "account_id",
					Label:    "QQ 号 / 群号",
					Type:     FieldTypeString,
					Required: true,
					Secret:   false,
				},
				{
					Key:      "target_type",
					Label:    "目标类型",
					Type:     FieldTypeSelect,
					Required: false,
					Secret:   false,
					Default:  str("private"),
					Options:  []string{"private", "group"},
					Help:     str("私聊填 QQ 号，群聊填群号；message_type 会随此自动切换"),
				},
			},
		},
	},
	{
		Type:        TypeTencentAlarm,
		DisplayName: "腾讯云告警",
		// The only draft adapter: config form works, send is a skeleton
		// (DraftAdapterBase reports "骨架实现（draft），尚未真实联调").
		Status: StatusDraft,
		Hidden: false,
		Capabilities: Capabilities{
			Description: true,
			ToMode:      ToModeNone,
		},
		Guide: &Guide{
			Summary: "腾讯云告警（骨架占位，尚未联调）。",
			Steps: []string{
				"在腾讯云告警管理中创建通知渠道并获取 Webhook 地址。",
			},
			Links: []GuideLink{
				{Label: "腾讯云告警通知", URL: "https://cloud.tencent.com/document/product/248/61707"},
			},
			Note: str("可先保存配置，等联调完成后直接使用。"),
		},
		ConfigSchema: ConfigSchema{
			Fields: []ConfigField{
				{
					Key:      "secret_id",
					Label:    "SecretId",
					Type:     FieldTypePassword,
					Required: true,
					Secret:   true,
				},
				{
					Key:      "secret",
					Label:    "SecretKey",
					Type:     FieldTypePassword,
					Required: true,
					Secret:   true,
				},
				{
					Key:      "other",
					Label:    "策略 ID",
					Type:     FieldTypeString,
					Required: false,
					Secret:   false,
					Help:     str("告警策略 ID（可选）"),
				},
			},
		},
	},
}

// byType indexes the registry for lookup. Built from the ordered slice so the
// two can never drift; duplicate types are a bug the tests catch.
var byType = func() map[string]Descriptor {
	index := make(map[string]Descriptor, len(registry))
	for _, d := range registry {
		index[d.Type] = d
	}
	return index
}()

// List returns the channel type descriptors in registry order (the same order
// as apps/api/src/channels/registry.ts). The slice is a copy so callers cannot
// reorder or truncate the registry; the descriptors themselves are treated as
// immutable and must not be mutated by callers.
func List() []Descriptor {
	return append([]Descriptor(nil), registry...)
}

// ListTypes returns the ordered descriptors wrapped in the GET
// /api/channels/types payload: {"items":[...],"total":n}.
func ListTypes() TypeList {
	items := List()
	return TypeList{Items: items, Total: len(items)}
}

// Get returns the descriptor for a channel type, and false for an unknown type.
func Get(channelType string) (Descriptor, bool) {
	d, ok := byType[channelType]
	return d, ok
}
