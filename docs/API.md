# NectarPush API 调用指南

从外部系统发送一条消息，通常只需配置通道、提交推送并检查结果。管理资源时再使用登录会话。字段、约束和响应结构见 [OpenAPI](openapi.yaml)，可选请求片段见[示例集](api-examples/)。

| 任务 | 选择入口 | 确认结果 |
| --- | --- | --- |
| 从定时任务或脚本通知 | [推送快速上手](#2-推送快速上手) | 查看[最终结果](#23-判断最终结果)，必要时对照接收端 |
| 从已有平台接收事件 | [入站 Webhook](#6-webhook由外部事件触发推送) | 检查变量提取、目标和投递明细 |
| 把消息发往自己的服务 | [通道类型清单](#41-通道类型清单驱动动态表单)中的 `webhook` | 验证 HTTPS 接收端的响应及业务处理结果 |
| 跟踪、重试或分享 | [消息接口](#5-消息messages) · [公开与凭据](#11-凭据和公开数据) | 区分内部 ID、分享 UUID 和状态查询 |

## 1. 基础约定

- 开发地址为 `http://127.0.0.1:3000`。外部应用使用实例的实际 HTTPS 地址。
- 先检查 HTTP 状态，再读取 JSON 中的 `success`、`message` 和 `data`。校验或权限错误通常包含 `code`。发送请求即使返回 HTTP 200，也可能出现 `success: false`。
- 分页端点使用 `page`、`page_size`，时间字段为 ISO 8601。列表和详情字段可能不同。

### 1.1 认证与鉴权（两级）

| 场景 | 方式 |
| --- | --- |
| Web 控制台 API（`/api/**`） | 会话 Cookie `np_session`（登录后 `Set-Cookie`，HttpOnly）；或 `Authorization: Bearer <用户全局令牌>` |
| 推送 `/push/{username}` | **推送令牌有两种**：用户全局令牌或目标通道令牌，**任一设置即必须匹配**；都未设置则开放。令牌可放 query `?token=`、请求体 `token` 字段、或 `Authorization: Bearer` |
| Webhook 触发 `POST /webhook/{name}` | 免令牌（link 即 32 位不可预测短链） |
| `GET /api/messages/{uuid}/status`、`/api/public/*`、`/api/health`、`/api/version` | 公开 |

- 令牌错误时：缺令牌 → 401 `TOKEN_REQUIRED`「通道维度或用户维度设置了鉴权令牌，需要提供鉴权令牌」；令牌错 → 401 `INVALID_TOKEN`「无效的 token」。
- 登录返回 `must_change_password=true` 时，使用 `PATCH /api/me` 提交 `old_password` 与 `password`，或退出登录。
- **Turnstile**：启用后注册/验证码/重置等敏感请求需带 `turnstile_token`。

---

## 2. 推送快速上手

### 2.1 字段速查（`GET|POST /push/{username}`）

| 参数 | 必填 | 说明 / 别名 |
| --- | --- | --- |
| `title` | 否 | 标题。未提供时各通道可能使用自己的缺省值。 |
| `description` | 否 | 纯文本正文；别名 `short` |
| `content` | 否 | 长文 / Markdown 源；别名 `desp` |
| `url` | 否 | 点击跳转链接 |
| `channel` | 否 | 目标通道名；缺省用户默认通道 → 再缺省 `email` |
| `token` | 条件 | 推送令牌（见 §1.1） |
| `to` | 否 | 通道名、`a\|b` 多目标或 `@all` 全部启用通道。别名 `openid`。邮件特例见下文。 |
| `async` | 否 | `"true"` 异步（立即返回 uuid；需消息持久化权限，否则 422 `ASYNC_NOT_ALLOWED`） |
| `render_mode` | 否 | `markdown`（默认）/ `code`（content 包成代码块）/ `raw` |

POST 支持 query 和 JSON 请求体，同名字段以请求体为准。显式 `token` 优先于 Bearer。`POST /api/v1/push/{username}` 是兼容入口。自动化脚本建议只传一种凭据，避免把令牌写入 URL。

通常 `to` 选择通道。当 `channel` 或默认通道解析为邮件，且 `to` 为邮箱地址时，该地址成为收件人。发送到绑定邮箱之外的地址需要管理员授权，并受按发送用户计算的额外限流。群组与子通道可能被同时选中，请避免目标重叠。

### 2.2 提交一次推送

准备一个已启用的通道，确认目标允许接收测试消息。设置环境变量 `NP_BASE_URL`（不含末尾斜杠）、`NP_USER` 和 `NP_TOKEN`，把示例中的 `my-ding` 换成实际通道名。

```bash
curl -sS "$NP_BASE_URL/push/$NP_USER" \
  -H "Authorization: Bearer $NP_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"channel":"my-ding","title":"构建完成","content":"请查看报告","async":"true"}'
```

异步请求被接受后，从 `data.uuid` 取值，设置为 `NP_UUID`。按需查询，设置等待上限，不要无限重试。同步发送可省略 `async`。未保存的同步消息返回 `uuid: "unsaved"`，无法查询历史。

```bash
curl -sS "$NP_BASE_URL/api/messages/$NP_UUID/status"
```

### 2.3 判断最终结果

| 观察到的结果 | 含义 | 调用方下一步 |
| --- | --- | --- |
| HTTP 4xx 或 5xx | 校验、授权、限流或服务异常 | 查看 `code` 和 `message`，先确认原因与已产生的副作用。 |
| HTTP 200 且 `success=false` | 发送逻辑已返回失败 | 保存原因，有 UUID 时核对明细。 |
| `pending` 或 `async_pending` | 正在处理或已接受异步请求 | 稍后重查。超时后核实实际接收情况，避免盲目重复提交。 |
| `success` | 所有投递项报告成功 | 对关键通知另核对目标端回执。 |
| `partial` | 仅部分目标成功 | 登录后查看 `deliveries`，按需仅重试失败项。 |
| `failed` | 没有成功的投递项 | 检查目标配置、通道状态和错误。 |

外部推送的成功响应仅凭 `success` 无法区分部分成功与全部成功。持久化时使用 UUID 查状态。工作台发送接口 `POST /api/messages` 还返回 `data.status`，请求中的 `async` 为布尔值。

## 3. 认证（auth）

| 端点 | 方法 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| `/api/auth/register` | POST | 公开 | 用户名 ≤12 唯一、密码 8–20；受注册/密码注册开关与 Turnstile 约束 |
| `/api/auth/login` | POST | 公开 | 成功 Set-Cookie；返回 `user` + `must_change_password`（root 首次登录为 true） |
| `/api/auth/logout` | POST | 用户 | 清除会话 |
| `/api/auth/verification` | POST | 公开 | 发邮箱验证码（注册/绑定用，临界限流） |
| `/api/auth/reset-request` | POST | 公开 | 发找回密码邮件（不泄露邮箱存在性） |
| `/api/auth/reset-confirm` | POST | 公开 | 提交 `email`、`token`、`new_password` 和 `new_password_confirm`，两次输入一致。成功后使用自设密码登录，不返回明文密码。 |
| `/api/auth/oauth/providers` | GET | 公开 | 已配置的登录方式 `{items:[{id,display_name}]}`（供登录页渲染按钮，不含任何凭据） |
| `/api/auth/oauth/{provider}/start` | GET | 公开 | 302 跳转 Provider 授权页（`github` 预设 + 自定义 Provider；**无微信 OAuth**） |
| `/api/auth/oauth/{provider}/callback` | GET | 公开 | 授权码回调：换 token → userinfo → 字段映射建号/绑定 → 建会话；失败 302 到前端错误页（`/login?oauth_error=` 或 `/me?oauth_error=`） |

提供方配置见第 7 节。OAuth 登录、个人绑定和管理员解绑是不同操作。回调地址需与身份提供方登记值一致，配置步骤见[部署指南](DEPLOYMENT.md#oauth-回调与配置步骤)。

## 4. 通道（channels）

| 端点 | 方法 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| `/api/channels` | GET | 用户 | 自己的通道列表（`?keyword=` 搜索、`?brief=true` 精简） |
| `/api/channels` | POST | 用户 | 名称 1–20 字符、本人唯一。新建或改名时不能使用 `@all` 或包含 `\|`，原名不变仍可编辑。`email` 仅限邮件通道。一次性返回的访问令牌请立即保存。 |
| `/api/channels/{id}` | GET | 用户 | 详情（**config 敏感字段返回 `******`；通道级令牌永不回显**） |
| `/api/channels/{id}` | PATCH | 用户 | 改名同步本人默认通道与 Webhook 目标；`status_only=true` 仅切换 `enabled`；敏感字段留空 = 不修改 |
| `/api/channels/{id}` | DELETE | 用户 | 仍被本人默认通道、Webhook 或群组引用时返回 422，解除引用后可删除 |
| `/api/channels/{id}/test` | POST | 用户 | 测试发送（默认用通道默认目标；email 可临时指定 `to`） |
| `/api/channels/{id}/token` | POST | 用户 | **重新生成/设置通道级推送令牌**；明文仅本次返回，旧值立即失效 |
| `/api/channels/types` | GET | 用户 | **16 类通道清单**（见 §4.1） |

- 敏感配置 AES-GCM 加密后写入数据库（密钥独立可配），接口不返回明文。

### 4.1 通道类型清单（驱动动态表单）

`GET /api/channels/types` 每项含：

- `type` / `display_name` / `status`（`core`=已接入真实发送｜`draft`=占位，还没接入真实服务）；
- `capabilities`：`title/description/content/url/to/markdown` 布尔位 + **`to_mode`**（`recipient` 收件人 / `@mention` @成员 / `chat` 会话目标 / `none` 无 to）→ 前端据此显隐字段、切换 to 文案与校验；
- `config_schema.fields[]`：`{ key, label, type(string|password|number|boolean|select|multiselect|textarea), required, secret, placeholder?, help?, default?, options?, options_source? }` → 前端据此渲染动态表单；`secret=true` 渲染密码框、响应不返回明文、写入数据库前加密。
- `options_source`：字段的可选值来源。目前只有 `channels`（候选 = 当前用户名下的通道，值取通道 id 字符串，标签由前端渲染成「名称 · 类型」），群组通道的「子通道」用它；设置后 `options` 被忽略。
- `hidden`：类型级布尔值，`true` 表示不再出现在新建通道的类型列表，但注册表、已有通道与 `POST /api/channels` 仍照常支持（当前仅 `none`）。
- `guide`（可选）：`{ summary, steps[], links[{label,url}], note? }`，协议级配置指引，由 Go 后端 `apps/api-go/internal/channels/registry.go` 的静态通道注册表提供；前端在编辑页「协议类型」下方渲染，draft 类型的指引会标注骨架未联调。

下表列出类型和关键配置。具体表单以运行实例的类型描述为准。

| type | 中文名 | status | 备注 |
| --- | --- | --- | --- |
| email | 邮件 | core | 绑定邮箱自动创建，通道名保留 |
| telegram | Telegram | core | secret=Bot Token，account_id=Chat ID |
| discord | Discord | core | url=Webhook |
| ding | 钉钉群机器人 | core | url+secret（加签） |
| lark | 飞书群机器人 | core | url+secret（签名） |
| bark | Bark | core | url（可空默认）+secret（Push Key） |
| webhook | Webhook（原 custom） | core | url 必须 HTTPS 且禁指向本服务；other=JSON 模板（`$title/$description/$content/$url/$to`） |
| client | WebSocket 客户端 | core | secret=连接密钥；协议见 §8.2 |
| group | 群组 | core | 分发给子通道（`other` 为逗号分隔的子通道 id，表单里从已有通道勾选；校归属、禁自引用与群组嵌套），投递明细按子通道逐条记录，父状态按各子通道结果汇总（success/partial/failed） |
| none | 不推送 | core（已隐藏） | 不外发。是否保存取决于持久化设置，新建列表隐藏此类型。 |
| test | 微信测试号 | core | app_id=AppID、secret=AppSecret、account_id=接收者 OpenID、template_id=模板 ID；已接入模板消息发送 |
| corp_app | 企微应用号 | core | app_id=CorpID、secret=CorpSecret、account_id=AgentID、to_user=成员账号（`\|` 分隔、`@all` 全员）、msg_type=markdown/text/textcard |
| corp | 企微群机器人 | core | url=Webhook（`qyapi.weixin.qq.com`）、mentioned=要 @ 的成员 userid（可选，填写后改用 text 消息） |
| lark_app | 飞书自建应用 | core | app_id=App ID、secret=App Secret、receive_id_type=chat_id/open_id/user_id/union_id/email、receive_id=接收 ID、msg_type=text/interactive |
| one_bot | QQ（OneBot v11） | core | url=OneBot HTTP 服务地址、secret=Access Token（可空）、account_id=QQ 号/群号、target_type=private/group |
| tencent_alarm | 腾讯云告警 | draft | 占位；title 不保证进入告警 |

接入状态与实发验证分别记录。上线前核对[通道验证范围](DEPLOYMENT.md#通道验证)，并用已授权的目标确认送达。

## 5. 消息（messages）

**选择标识。** 管理、重试和重新发送使用登录用户可见的数字 ID。异步轮询和公开正文使用 UUID。关闭公开正文后，分享链接返回 404，仍可用状态接口查询投递进度。未保存的同步消息没有可供查询的记录。

**选择恢复操作。** 部分成功时优先查看失败明细。原位重试保留 UUID，重新发送可能再次通知已经成功的目标。请求超时时先核实已有记录和接收情况，再决定是否提交新请求。

| 端点 | 方法 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| `/api/messages` | GET | 用户 | 分页 + `keyword/status/channel/since/until` 筛选；列表精简，不含正文 |
| `/api/messages` | POST | 用户 | 控制台发送（免推送令牌；`async` 布尔） |
| `/api/messages` | DELETE | 用户 | 默认 `scope=own` 仅清空本人。`scope=all` 仅 root 可用，会移除所有用户的消息及关联明细。 |
| `/api/messages/{id}` | GET | 用户 | 详情（正文 + `deliveries[]` 投递明细：子通道/状态/耗时/错误；群组按每个子通道一条，通道删除后 `channel_id` 为 null） |
| `/api/messages/{id}` | PATCH | 用户 | 仅允许编辑 `pending` 或 `failed` 的消息。 |
| `/api/messages/{uuid}` | GET | 公开 | `MessageRenderEnabled` 默认开启，关闭时为 `NOT_FOUND`。所有者详情仍按数值 ID 访问。 |
| `/api/messages/{id}` | DELETE | 用户 | 删除单条 |
| `/api/messages/{id}/resend` | POST | 用户 | 单通道按原 ID 定位，删除后即使名称被复用也拒绝发送。多目标按选择器重新解析。控制台发送和重发指定邮箱均复核当前权限、限流并记录审计。原记录保留，开启持久化时生成新 UUID。 |
| `/api/messages/{id}/retry` | POST | 用户 | 只重试成功从失败状态切换到待投递的明细，并发请求不能重复领取（原位更新明细与状态，不新建消息；无失败项或指定收件邮箱的消息返回 422） |
| `/api/messages/{uuid}/status` | GET | **公开** | 异步状态轮询：`pending/async_pending/success/partial/failed` |

---

## 6. Webhook（由外部事件触发推送）

| 端点 | 方法 | 鉴权 | 说明 |
| --- | --- | --- | --- |
| `/api/webhooks` | GET/POST | 用户 | 列表（含 `trigger_url`）/ 新建（服务端生成 32 位不可预测 `link`） |
| `/api/webhooks/{id}` | GET/PATCH/DELETE | 用户 | 详情 / 编辑（`status_only` 仅启停）/ 删除 |
| `/webhook/{name}` | POST | **免令牌** | 外部触发；`name` 即 32 位 `link` |

**映射规则**：`extract_rule`（键 → 请求体 JSON 路径，如 `repo: repository.full_name`）取值 → 替换 `construct_rule`（消息字段模板，`$键` 引用）→ 组装 PushMessage → 交给推送流程。不存在→404；未启用→403。

例如，触发载荷为 `{"repository":{"full_name":"org/repo"}}`，提取规则为 `{"repo":"repository.full_name"}`，构造规则为 `{"title":"更新 $repo"}`，则消息标题为 `更新 org/repo`。把创建时得到的 `trigger_url` 当作凭据管理。出站 Webhook 的模板规则见第 4 节。

## 7. 用户 / 设置 / 公开

### 7.1 用户管理（admin，管理员不能操作同级或更高权限的用户）

- `GET /api/users` 支持分页搜索。`POST /api/users` 只能创建低于当前操作者角色的用户。
- `GET /api/users/{id}` 查看目标用户。`PATCH` 更新允许的资料字段，`DELETE` 执行软删除与匿名化。
- `POST /api/users/{id}/restore` 恢复已软删除的用户。**删除前先确认关联资源的处理方式。** 删除用户会保留历史消息，清除关联通道、Webhook 和 OAuth 绑定。恢复账号不会恢复这些资源，管理员需重置密码。
- `POST /api/users/{id}/manage` 执行启用、禁用、升降级、发信和持久化授权操作。动作枚举见[契约](openapi.yaml)。
- `GET /api/users/{id}/oauth`：该用户已绑定的第三方登录（`items[{provider,display_name,oauth_id,created_at}]`）；同样受「只能操作更低权限用户」约束。
- `DELETE /api/users/{id}/oauth/{provider}`：管理员解绑；该用户没有登录密码时返回 422（解绑后将无法登录）。绑定动作仍由用户在「我的 → 安全」完成。

### 7.2 当前用户

- `GET /api/me` 查看资料。`PATCH /api/me` 更新允许的字段，已有密码时改密需提供 `old_password`。`DELETE /api/me` 注销账号，清理关联的第三方绑定、通道及触发器。恢复账号不能代替数据备份。
- `PATCH /api/me` 修改 `email`：已配置 SMTP 时必须同时提交 6 位 `email_code`（与 `EmailVerificationEnabled` 无关）；未配置 SMTP 可直接保存，但该邮箱暂时无法用于找回密码；修改成功自动同步（或创建/停用）`email` 通道；提交空串或 `null` 清空邮箱。
- `GET /api/me/security`：返回 `has_password`、`email_verification_enabled`、`email_change_requires_code`、`oauth.bindings[]`（provider/display_name/oauth_id）与 `oauth.providers[]`（仅启用且已配置的 id/display_name/icon）。
- `POST /api/me/email/verification`：`{email}` 发送邮箱变更验证码；未配置 SMTP 时返回 `{sent:false,required:false}` 并提示邮箱仍可保存。
- `GET /api/me/oauth/{provider}/start`：302 发起绑定；`DELETE /api/me/oauth/{provider}`：解绑（无密码账号需先设置密码，否则 422）。
- `POST /api/me/token`：生成/重置全局推送令牌（**仅本次完整返回**，旧令牌立即失效）。
- `GET/PATCH /api/me/push`：推送设置（默认通道、令牌掩码、push_endpoint、可复制示例）。

### 7.3 系统设置（root）

- `GET /api/options`：全部 Option（键名含 Token/Secret/Password 的敏感项**不回显明文**，仅 `configured` 标记）；
- `PATCH /api/options`：`{ key, value }` 单项更新；启用 OAuth2/Turnstile/邮箱验证前校验依赖已填，缺失 → 422 `DEPENDENCY_MISSING`。
- `POST /api/options/oauth2/discover`：`{ url }` 拉取 OIDC 发现文档并自动填入 `authorize_url / token_url / userinfo_url / scope / map_username / map_email`，返回 `warnings`（如缺 userinfo_endpoint）；URL 非法 422，上游不可用 502 `OAUTH_DISCOVERY_FAILED`。
- `GET /api/options/oauth2/callback`：返回 `{ base_url, source }`——OAuth `redirect_uri` 的基址及其来源（`server_address` = 系统设置里的服务器地址，`public_base_url` = 环境变量，`fallback` = 本地回退 127.0.0.1）。设置页据此逐条展示应登记到第三方的回调地址 `<base_url>/api/auth/oauth/<provider-id>/callback`；`source` 为 `fallback` 时界面给出警告。
- 常用键：`SystemName / SiteEnglishName / SiteIcon / ServerAddress / RegisterEnabled / PasswordLoginEnabled / EmailVerificationEnabled / MessagePersistenceEnabled / MessageRenderEnabled / SMTPServer / SMTPAccount / SMTPPort / SMTPToken / OAuth2Providers / TurnstileCheckEnabled / TurnstileSiteKey / TurnstileSecretKey / Notice / About / Footer / HomePageLink`。
- `OAuth2Providers` 仍是 JSON 字符串：每个提供方含 `id / display_name / enabled / icon? / client_id / client_secret? / discovery_url?`，自定义提供方只需发现端点（保存时自动补全授权/令牌/用户信息端点与 scope/映射）；GitHub 预设只能一条；`icon` 为 ≤300KB 的 data:image URL。

### 7.4 公开

`GET /api/public/about`、`GET /api/public/announcement`、`GET /api/public/footer`、`GET /api/public/turnstile-sitekey`、`GET /api/public/branding`（`{site_name, site_name_en, icon}`，驱动站点品牌/标题/图标）、`GET /api/health`、`GET /api/version`（均免鉴权，全局限流保护）。

`GET /api/health` 的响应头 `X-NectarPush-Database-Engine` 标识当前数据库引擎，取值为 `sqlite`、`mysql`、`postgres` 或 `none`（无数据库模式）。该响应头不包含连接地址或凭据。

### 7.5 检查更新（root）

- `GET /api/update/check`：服务端代理查询 GitHub `leunghope/nectarpush` 的最新 Release（无 Release 回退 Tags），返回 `current_version / latest_version / update_available / release_url / release_name / published_at / checked_at`；结果缓存 10 分钟，`?force=true` 跳过缓存。
- 环境变量：`UPDATE_CHECK_URL` 覆盖上游地址（自定义地址不再猜测 tags 端点）、`GITHUB_TOKEN` 可选（提高速率上限）、`APP_VERSION` 指定实例版本（Docker 构建时注入）。上游不可用返回 502 `UPDATE_CHECK_FAILED`。

---

## 8. 实时

### 8.1 SSE 事件流

已登录用户通过 `GET /api/events` 订阅自己的事件。`connected` 表示连接建立，`message.created` 是新消息摘要，`delivery.updated` 是投递明细变化。服务端约每 25 秒发送一次注释心跳。代理配置见[部署指南](DEPLOYMENT.md#为-sse-关闭代理缓冲)。

```js
const events = new EventSource('/api/events')
events.addEventListener('message.created', event => {
  const message = JSON.parse(event.data)
  console.log(message.id, message.status)
})
// 离开页面或不再订阅时调用 events.close()
```

重连后主动查询列表或详情。明细更新可能早于父消息最终状态写入，不能把第一条事件当作最终结果。

### 8.2 WebSocket 客户端通道

使用 `/ws/client?username={用户名}&channel={通道名}&secret={连接密钥}` 升级连接。各参数分别做 URL 编码，生产使用 WSS。`secret` 来自 `client` 通道配置，避免在日志中记录完整地址。

| 时点 | 客户端观察到的行为 |
| --- | --- |
| 连接成功 | 例如 `{"type":"welcome","message":"已连接，等待推送","channel":"desktop"}`。 |
| 校验失败 | 服务端在升级后关闭连接。参数或用户异常为 `4401`，通道或密钥异常为 `4403`。 |
| 同一用户、同一通道重新连接 | 旧连接收到 `offline` 后以 `4000` 关闭。 |
| 保活 | 由协议层处理 Ping/Pong 控制帧。服务端默认每 56 秒发 Ping，Pong 超时为 60 秒。 |
| 推送 | 读取 `message` 帧。`html_content` 可能为空，保留纯文本显示方式。离线时检查发送结果中的失败原因。 |

```json
{
  "type": "message",
  "title": "构建完成",
  "description": "测试环境",
  "content": "请查看报告",
  "html_content": "",
  "url": "https://example.com/report",
  "render_mode": "markdown"
}
```

## 9. 限流

| 范围 | 默认额度 | 计数依据 |
| --- | --- | --- |
| `/push` 和 `/webhook` 及其子路径 | 60 次 / 3 分钟 | IP |
| `/api/auth/` 下的请求 | 20 次 / 20 分钟 | IP |
| 其他 `/api` 请求，含 `/api/v1/push/` | 300 次 / 1 分钟 | IP |
| 发往其他邮箱的推送 | 额外 10 次 / 3 分钟 | 发送用户 |

静态资源和 SPA 文档不计数。收到 HTTP 429 时检查 `RATE_LIMITED`，响应带 `Retry-After` 时按提示等待。

## 10. 错误码表

通道、消息、用户和 Webhook 的数字 ID 超出安全整数范围时，按资源不存在返回 404。消息和用户列表的非法分页参数、消息列表的无效时间参数返回 422。JSON 语法错误仍返回 400。

| code | HTTP | message 示例 |
| --- | --- | --- |
| `UNAUTHORIZED` | 401 | 未登录或会话已过期 |
| `TOKEN_REQUIRED` | 401 | 通道维度或用户维度设置了鉴权令牌，需要提供鉴权令牌 |
| `INVALID_TOKEN` | 401 | 无效的 token |
| `FORBIDDEN` | 403 | 无权执行该操作 / 管理员关闭了新用户注册 / Webhook 未启用 |
| `PASSWORD_CHANGE_REQUIRED` | 403 | 需要先修改密码 |
| `NOT_FOUND` | 404 | 消息不存在 / 渠道不存在 |
| `USER_NOT_FOUND` | 404 | 用户不存在 |
| `USER_DISABLED` | 403 | 用户已被封禁 |
| `CHANNEL_NOT_FOUND` | 404 | 无效的渠道名称 |
| `CHANNEL_DISABLED` | 403 | 该渠道已被禁用 |
| `CHANNEL_NAME_RESERVED` | 422 | 通道名与推送选择器冲突或非邮件通道使用 email |
| `DUPLICATE_NAME` | 422 | 名称已存在 |
| `WEBHOOK_NOT_FOUND` | 404 | Webhook 不存在 |
| `WEBHOOK_DISABLED` | 403 | Webhook 未启用 |
| `VALIDATION_FAILED` | 422 | 参数校验失败（details 附字段错误） |
| `ASYNC_NOT_ALLOWED` | 422 | 异步发送消息需要用户具备消息持久化的权限 |
| `SMTP_NOT_CONFIGURED` | 422 | 邮件服务未配置或验证码邮件发送失败。认证接口不回显 SMTP 服务商的错误详情。 |
| `CLIENT_NOT_CONNECTED` | 422 | 客户端未连接 |
| `OAUTH_PROVIDER_NOT_CONFIGURED` | 403 | OAuth2 Provider 未配置或未启用 |
| `OAUTH_ALREADY_BOUND` | 409 | 该第三方账号已绑定其他用户 |
| `OAUTH_DISCOVERY_FAILED` | 502 | OIDC 发现端点不可用或返回文档不合法 |
| `OAUTH_BINDING_NOT_FOUND` | 404 | 该用户未绑定此第三方账号 |
| `UPDATE_CHECK_FAILED` | 502 | 无法获取最新版本信息，请稍后重试 |
| `DEPENDENCY_MISSING` | 422 | 启用前需先填写依赖配置 |
| `RATE_LIMITED` | 429 | 操作过于频繁，请稍后再试 |
| `INTERNAL_ERROR` | 500 | 服务器内部错误 |

---

## 11. 凭据和公开数据

公开正文开启期间，持有分享链接的人可以读取正文。关闭开关不会撤回已下载的内容，重新开启后原有分享链接恢复可用。

生成或重置令牌时及时保存明文。通道详情中的掩码不能用于恢复密钥。请将邮件地址、推送令牌、触发地址、可公开读取正文的 UUID 和会话信息从示例、工单和日志中移除。

接口变更流程见[贡献指南](../CONTRIBUTING.md)，已发布变化见[更新日志](../CHANGELOG.md)。
