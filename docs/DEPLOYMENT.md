# NectarPush 部署指南

先按安装场景选择入口。本文默认从仓库根目录执行，Compose 命令在 `deploy/` 下执行。不要在命令输出、截图或问题报告中公开渲染后的配置。

| 场景 | 执行顺序 | 何时停止 |
| --- | --- | --- |
| 空实例 | [首次准备](#首次准备) → [启动](#启动与检查) → [初次登录](#初次登录) | 数据目录已有内容、端口已占用或密钥未妥善保存 |
| 已有实例 | [备份与恢复](#备份与恢复) → [升级与回滚](#升级与回滚) → [运行监控](#运行监控) | 备份无法验证、原密钥丢失或迁移报错 |
| 从 Node 切换至 Go | [备份与恢复](#备份与恢复) → 在独立副本验证 → [升级与回滚](#升级与回滚) | 原实例仍在写入、密钥或迁移记录不匹配 |

## 运行方式

| 目标 | 镜像和构建来源 | 如何启动 |
| --- | --- | --- |
| 使用 Go 发布版 | [默认 Compose](../deploy/docker-compose.yml) | 默认拉取 GHCR 的 `0.3.0`，可用 `NECTARPUSH_VERSION` 指定 Go 标签 |
| 从源码构建 Go | [Go Dockerfile](../deploy/Dockerfile.go) | 使用独立本地标签，见[Go 版](#go-版) |
| 回滚至 Node | [Node Compose](../deploy/docker-compose.node.yml) | 默认固定 `0.2.1`，按需设置 `NECTARPUSH_NODE_VERSION`。本地重建旧后端可使用 [Node Dockerfile](../deploy/Dockerfile) |

从 v0.3.0 起，`latest` 跟随 Go。两个入口使用相同容器名、端口和挂载。旧部署若继续使用历史 Compose 文件，请检查其镜像标签。保留 Node 时必须固定旧版本，避免自动拉取 `latest` 触发意外切换。

### 数据与配置

两种后端均使用 SQLite。容器内默认数据库为 `/data/nectarpush.db`。Compose 把 `deploy/data/` 挂载到 `/data`。下文单容器示例使用相同的宿主机目录，二者只能选一个运行。不要让两个实例同时迁移或写入同一份库。

| 变量 | 用法 |
| --- | --- |
| `SESSION_SECRET` | Compose 必填，连 `down` 也会校验。轮换会使原会话失效。 |
| `ENCRYPTION_KEY` | 用于加密通道凭据。未设置时回退到会话密钥。保留原有效值，随意更改会导致旧凭据无法解密。 |
| `DATABASE_URL` | 默认 `file:/data/nectarpush.db`。自定义时确认挂载点、写权限及备份范围。 |
| `PORT` | Compose 用它选择宿主机端口，默认映射到容器 3000。直接启动服务时它控制监听端口。 |
| `PUBLIC_BASE_URL` | 外部访问基址。OAuth 回调还受系统设置 `ServerAddress` 影响。 |
| `COOKIE_SECURE` | 未显式指定时按公开基址的 HTTPS 配置推导。HTTP 本地调试与 HTTPS 部署分开设置。 |
| `CORS_ORIGINS` | 允许携带凭据的请求来源，多个值用逗号分开。生产环境显式列出实际来源，留空会反射请求源。 |
| `TRUST_PROXY` | 默认关闭。仅在可信代理覆盖客户端转发头后开启。 |
| `TZ` | Compose 默认 `Asia/Shanghai`。 |

### 首次准备

以下示例适合新建的本机实例。已有数据请从凭据管理器恢复原密钥。先检查目标目录和端口，避免与现有实例共用。仅在 `deploy/.env` 不存在时生成配置，保管好这份文件，禁止提交或粘贴到日志。

```bash
cd deploy && (
  set -euC
  umask 077
  session=$(openssl rand -hex 32)
  encryption=$(openssl rand -hex 32)
  printf 'SESSION_SECRET=%s\nENCRYPTION_KEY=%s\nCORS_ORIGINS=http://127.0.0.1:3000\n' \
    "$session" "$encryption" > .env
)
```

仅在上一步成功或已备妥原配置后继续。数据库归档不包含这些环境变量，需单独保管。已有数据且原密钥不可用时，先停止升级，确认能恢复凭据。

## 启动与检查

### 单容器运行发布版

在 `deploy/` 下运行。此例仅绑定本机回环地址。示例标签为 `0.3.0`，升级时替换为已确认可用的版本。

```bash
docker run -d --name nectarpush \
  -p 127.0.0.1:3000:3000 \
  -v "$PWD/data:/data" --env-file .env \
  ghcr.io/leunghope/nectarpush:0.3.0
```

直接运行时 `--env-file` 将文件内容传入容器。如果在文件中自定义了 `PORT`，端口映射的容器端也要使用该值。

### Compose 部署

在 `deploy/` 下选择一条路径。当前 Compose 映射默认对宿主机所有接口开放。只供本机或同机反代访问时，将本地配置的端口映射限制到 `127.0.0.1:3000:3000`。首次改密完成前限制外部访问。

**启动 Go 正式版**。生产实例固定已发布的 Go 版本。旧配置中的 `NECTARPUSH_VERSION` 会覆盖默认标签，切换前先核对实际镜像名。以下命令只拉取和使用发布镜像。

```bash
docker compose config --quiet &&
  docker compose config --images &&
  docker compose pull &&
  docker compose up -d --no-build
```

**本地构建 Go**。使用独立标签，避免把本机构建结果写到发布标签上。仅在空闲的测试环境执行，隔离容器名、端口、数据挂载和外发目标。已有实例请先看[升级与回滚](#升级与回滚)。

```bash
NECTARPUSH_VERSION=local-go docker compose up -d --build --pull never
```

从源码单独构建镜像的方式见 [Go 版](#go-版)。使用本地标签时，后续 Compose 命令也要使用相同的版本变量。

### 初次登录

1. 用 `docker ps` 查看容器状态。待健康检查通过后执行 `curl -fsS http://127.0.0.1:3000/api/health`。自定义宿主机端口时替换示例值。
2. 全新空库会初始化管理员。使用用户名 `root` 和初始密码 `123456` 登录，立即按提示修改密码。改密前服务端限制受保护接口。
3. 确认工作台、静态资源及登录正常。按需配置 SMTP、注册策略和站点地址。测试通道可能真实外发，选用已授权的测试目标。各通道的验证范围见[通道验证](#通道验证)。
4. 通过 `/api/version` 记录运行版本。构建可传入 `APP_VERSION` 和 `GIT_COMMIT`。检查更新使用 GitHub Releases，覆盖上游时需显式给容器注入 `UPDATE_CHECK_URL`，Compose 默认未透传该变量。

### 在工作台配置服务

由 root 在「系统设置」中配置 SMTP、登录与注册策略、站点地址、OAuth2 提供方及 Turnstile。敏感值不要写入仓库或操作记录。

- **邮件**。设置 `SMTPServer`、`SMTPAccount`、`SMTPPort`（默认 465）与 `SMTPToken`。用已授权的邮箱核实收件后再启用依赖邮件的验证流程。
- **OAuth2**。选择 GitHub 预设或配置自定义提供方，检查发现结果和实际回调地址。已有提供方保留原 ID 且密钥留空时可保留旧值。
- **Turnstile**。先填写 `TurnstileSiteKey` 与 `TurnstileSecretKey`，再开启 `TurnstileCheckEnabled`。

## 反向代理与登录回调

使用 [nginx 示例](../deploy/nginx.conf.example) 配置 TLS。设 `PUBLIC_BASE_URL=https://push.example.com`、`CORS_ORIGINS=https://push.example.com`，确认 `COOKIE_SECURE=true`。明文 HTTP 下启用 Secure 会使浏览器无法正常回传会话。示例未单独配置 WebSocket 升级。若使用客户端通道，还需为 `/ws/client` 单独配置升级转发，并确认客户端能收到欢迎帧。

### 覆盖 `X-Forwarded-For`

```nginx
proxy_set_header X-Forwarded-For $remote_addr;              # 正确：整体替换
# proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;  # 错误：把客户端自带值追加在最左
```

应用开启 `TRUST_PROXY=true` 后取 `X-Forwarded-For` 的**最左值**作为限流键。`$proxy_add_x_forwarded_for` 会保留客户端伪造值并置于最左，导致限流被绕过；`$remote_addr` 用代理实际看到的对端地址替换整个头。多层代理（CDN + nginx）时应在**边缘**做覆盖。

### 为 SSE 关闭代理缓冲

`GET /api/events` 是长连接事件流（25 秒心跳）。反向代理需单独一个 `location = /api/events`：

```nginx
proxy_buffering off;
proxy_cache off;
proxy_http_version 1.1;
proxy_set_header Connection "";
proxy_read_timeout 3600s;
```

若出现「打开页面后消息不刷新、刷新才出现」，优先检查 `proxy_buffering` 与 `proxy_read_timeout`。

### 请求体上限

应用侧请求体上限是 1MB，nginx 侧应保持一致：`client_max_body_size 1m;`。若业务需要调大，**同时**改两处。

### OAuth 回调与配置步骤

`redirect_uri` 由系统设置里的 `ServerAddress` 优先拼装（其次 `PUBLIC_BASE_URL`，都没有才回退 `http://127.0.0.1:<PORT>`），即 `<基址>/api/auth/oauth/<provider-id>/callback`，**不读请求头**。实际生效的基址可在「系统设置 → OAuth2」每个提供方的回调地址处看到并复制（接口 `GET /api/options/oauth2/callback` 返回 `{base_url, source}`）。换域名 / 换端口后，必须到身份提供方登记新的完整 URI，否则 IdP 会以 `redirect_uri_mismatch` 拒绝。基址必须与浏览器地址栏的 scheme/host/port 完全一致。

配置步骤：

1. 复制 `deploy/nginx.conf.example`，替换 `server_name`、证书路径、`upstream` 地址。
2. 应用侧设置 `PUBLIC_BASE_URL=https://<域名>`、`TRUST_PROXY=true`、`COOKIE_SECURE=true`，重启。
3. `nginx -t` 通过后 reload；确认 80→443 跳转生效。
4. 验证登录响应的 Cookie 属性及 OAuth 跳转的 `redirect_uri`。在已登录的浏览器网络面板查看 `/api/events` 是否保持连接并持续收到心跳。
5. 到身份提供方登记新回调 URI，并做一次真实登录验证。

> 正式上线须使用受信证书，并把 IdP 侧回调、DNS、HSTS 一并切换。

## 备份与恢复

在仓库根目录使用 [backup.sh](../deploy/backup.sh) 与 [restore.sh](../deploy/restore.sh)。先确认实际数据目录或卷名，停写并预留维护窗口。

```bash
./deploy/backup.sh -c nectarpush
```

默认将 `deploy/data/` 归档到 `backups/`，输出归档路径和 SHA-256 校验值。归档和校验通过后才发布最终文件名。用 `-d` 指定源目录，`-o` 指定独立输出目录。传入 `-c` 时只重启原本运行的容器，启动或健康检查失败会返回非零退出码。省略 `-c` 时应先停止写入。

两种恢复方式均需 Python 3.9 或更高版本及标准库 SQLite 支持。先确认备份来源和校验值，保管好原加密密钥。通过 SSH 运维时，在运行 Docker 引擎的主机上执行脚本，确保归档和临时路径在该主机可用。

**目录恢复**先在独立空目录演练。确保数据目录所在文件系统有空间容纳解压副本。以能够读写目标及其父目录的同一用户执行。

```bash
mkdir -p "$RESTORE_DIR"
./deploy/restore.sh "$ARCHIVE" -d "$RESTORE_DIR"
```

1. 脚本在同一父目录建立 `.np-restore-*` 工作目录。校验 gzip、归档路径、可用空间和文件类型，只接收普通文件及目录。归档根目录需有一个 `.db`、`.sqlite` 或 `.sqlite3` 文件。校验业务表、SQLite 完整性及外键后才允许停机。
2. 非空目标需要 `--force` 且必须含有可识别的数据库文件。原目录换名保存在工作目录的 `previous/`，再将已验证副本换入。两次换名之间有短暂空窗，请在维护窗口操作。
3. 对运行中的实例传入 `-c nectarpush`。启动后等待容器健康检查，没有健康检查时仅核实运行状态。启动检查失败时，停止新进程、保留失败副本并回滚旧目录。若无法确认新进程已停止，不强行换回，请先停写并核对日志中的工作目录。未指定容器时需自行启动和验收。
4. 核实登录、消息、通道、投递记录。工作目录含敏感数据，成功与失败副本均不会自动清理。按备份保留要求确认后另行处理。

**旧版命名卷恢复**只接受新卷名。仓库当前的 Compose 默认挂载宿主机目录，只有实际使用命名卷的部署才需要此流程。先记录原卷名、镜像版本和挂载配置。准备本机已有、可信且含 `sh`、`ls`、`cp` 和 `diff` 的辅助镜像，临时目录和新卷各需容纳一份解压数据。

```bash
NP_CONTAINER='' NP_IMAGE="${HELPER_IMAGE:?}" ./deploy/restore.sh "$ARCHIVE" -v "${NEW_VOLUME:?}"
```

1. 脚本在临时目录执行与目录恢复相同的归档和数据库检查，核实新卷创建标记及空卷状态，复制后递归比对内容。已有卷即使为空也拒绝复用。卷模式拒绝 `--force`、`-c` 和非空的 `NP_CONTAINER`。旧自动化需改用明确的新卷名。
2. 成功仅表示新卷已写入且比对通过。脚本不切换挂载、不启停业务容器。失败时保留已创建的卷供排查，勿挂载到生产实例。重试请另选新卷名。
3. 在隔离环境验证新卷，使用原加密密钥，禁止真实外发。确认备份时间点和可能丢失的后续写入。切换前停止写入和旧实例，将实际部署的 `/data` 挂载改为新卷并重建容器。恢复流量前检查健康状态、登录、消息、通道和投递记录。
4. 验收失败时先确认新实例已停止，再恢复原卷挂载与原镜像版本并重建容器，复核健康状态。若新卷已接收写入，先核对增量数据再回切。原卷保留到验收完成并单独确认清理为止。

## 升级与回滚

| 时点 | 操作和判断依据 |
| --- | --- |
| 切换前 | 暂停上游写入，等待在途投递完成。记录原镜像、挂载、版本、消息和通道数量，备份数据库并核实原密钥可用。 |
| 升级 | 停止旧实例，再按[Compose 部署](#compose-部署)启动 Go。Go 使用内嵌 SQL 及兼容的 `_prisma_migrations` 记账，复用原密钥和数据目录。 |
| 验证 | 检查容器健康、`/api/health`、`/api/version`、工作台登录、消息与通道数量及原有凭据可用性。迁移报错、无法登录或数据异常时停止放量。 |
| 仅回退镜像 | 确认旧版兼容当前库后，在 `deploy/` 按当前配置停止服务，再用上一版本对应的 Compose 文件与 `up -d --no-build` 启动。按上行重新验证，再恢复流量。 |
| 数据不兼容或兼容性不明 | 暂停写入并保留故障现场及当前备份。先用升级前备份在独立目录验证旧版。核对升级后新增数据和恢复损失，确认后再切换目录。 |

**从 Node 升级**。在原配置目录先停写、停机并执行离线备份。保留原 Compose 项目名、数据挂载、密钥及镜像版本。若原实例使用 `docker-compose.node.yml`，可先执行 `docker compose -f docker-compose.node.yml stop`。更新后的默认文件使用 Go，按上文启动。不要用空目录替代原数据卷。

**回退至 Node**。已验证的 0.1.1、0.2.0、0.2.1 在相同库结构及密钥下可停机后同卷回切。0.1.0 必须从升级前快照恢复。快照不包含升级后新增消息或投递状态，先保存当前库，再核对 UUID 和接收记录，避免误重发。下例仅用于旧版为 0.2.1 且已确认库结构兼容的场景。

```bash
docker compose stop &&
  NECTARPUSH_NODE_VERSION=0.2.1 docker compose -f docker-compose.node.yml pull &&
  NECTARPUSH_NODE_VERSION=0.2.1 docker compose -f docker-compose.node.yml up -d --no-build
```

回退后按[初次登录](#初次登录)核对健康状态、原账户登录、历史消息及通道。旧实例仍应使用原密码。后续运维命令继续指定 `-f docker-compose.node.yml`。

单容器部署需用原启动参数、密钥和挂载重建目标版本容器。裸机部署应停进程，切换匹配的程序及静态资源，按同样的数据库兼容性与验收步骤处理。不要对已有数据重复执行首次密钥生成步骤。

### 运行监控

两端停机时为异步投递预留最多 10 秒等待。启动时统计未完成的消息和含待处理明细的消息，记录数量，不自动重发。若出现告警，先核对上游是否已接收、投递明细和服务日志。写回失败不代表上游未收到消息，确认后再决定是否人工补发。


建议每 30 秒从用户访问的入口请求 `/api/health`。请求超时、HTTP 状态码非 200，或响应中 `data.status`、`data.database` 任一字段不为 `ok` 时告警。数据库不可用时服务仍可能返回 HTTP 200。

同时监控容器重启次数、数据目录所在磁盘的使用率和 `/api/events` 断连情况。可从磁盘使用率 80% 开始预警，根据消息增长和备份空间调整阈值。

### 故障定位

| 现象 | 优先检查 |
| --- | --- |
| Compose 提示缺少变量或镜像 | 从 `deploy/` 执行，检查配置来源、`image` 和本地镜像标签。不要在工单粘贴展开后的配置。 |
| 健康检查失败或页面空白 | 核对端口、挂载权限、迁移日志。Go 单文件还要检查构建时是否嵌入前端。 |
| 登录后回到登录页 | 检查访问协议、Cookie、允许来源及反向代理，确认密钥未被重新生成。 |
| 推送接口返回成功但目标没收到 | 核实 UUID、消息状态、逐通道明细和外部平台回执，见 [API 指南](API.md)。 |
| 工作台长时间未更新 | 检查事件流和反代缓冲，再查询消息详情确认最终状态。 |

## 通道验证

`core` 表示有实现。历史记录的验证方式如下，部署到新环境时应按实际目标复验。

| 范围 | 已知验证边界 |
| --- | --- |
| `email` | Go 后端通过 465 隐式 TLS 向外部 SMTP 服务投递，用户确认收件箱收到同步推送。其他传输模式需另验。 |
| `telegram` | 历史实收已确认。最近一次 Go 复验中机器人已离开目标会话，尚未确认实收。部署前先核对成员身份与发言权限。 |
| `discord`、`ding`、`lark`、`bark` | Go 后端的通道测试和同步推送均获平台接受。用户确认四个目标均收到带标记的同步推送。 |
| `webhook` | 用户曾确认实发成功，Go 后端仍需用受控 HTTPS 接收端实测。 |
| `none`、`group`、`client` | 分别验证本地处理、子通道分发和 WebSocket 自动化收帧。桌面客户端界面仍待实测。 |
| `test`、`corp_app`、`corp`、`lark_app`、`one_bot` | 有模拟请求或自动化验证，真实凭据到达待核实。 |
| `tencent_alarm` | 仅占位，不能用于生产发送。 |

## Go 版

Go 正式镜像可从仓库根目录构建。构建需要根清单、pnpm 工作区配置与锁文件、`apps/web`、`packages/shared`、`apps/api-go`、[Go Dockerfile](../deploy/Dockerfile.go) 及其[构建过滤规则](../deploy/Dockerfile.go.dockerignore)。前端构建阶段使用 Node.js 和 pnpm。只验证 Go 时使用 [Go Compose](../deploy/docker-compose.yml) 即可，无需检出 `apps/api` 或 Node Compose。已有部署请保留原配置和镜像用于回滚。

```bash
docker build -f deploy/Dockerfile.go -t ghcr.io/leunghope/nectarpush:local-go .
```

Go 镜像与 `make -C apps/api-go build` 将根 [package.json](../package.json) 的版本编入二进制。镜像构建可显式传入 `--build-arg APP_VERSION=版本号` 和 `--build-arg GIT_COMMIT=提交号`。启动后检查 `/api/version`，版本依次取 `APP_VERSION`、`npm_package_version` 和内置值。未提供提交号时 `commit` 为 `null`。直接执行 `go build` 保留兼容回退值，不能用于核对发行版本。不要将凭据传入构建参数。

可选的[镜像冒烟测试](../deploy/test_go_image.sh)使用无外网的临时容器和空内存盘，检查前端资源、缓存验证头、初始化与正常停机。它会在退出时移除测试容器，不能挂载已有数据。

```bash
docker run --rm -i --network none --tmpfs /data --entrypoint /bin/sh \
  ghcr.io/leunghope/nectarpush:local-go -s < deploy/test_go_image.sh
```

若使用上述本地镜像，在 `deploy/` 执行 `NECTARPUSH_VERSION=local-go docker compose up -d --no-build --pull never`，按上文[升级与回滚](#升级与回滚)切换。两端使用同一 SQLite 结构及 `_prisma_migrations` 记账。切回 Node 时恢复发布镜像名和已验证的版本，保留数据挂载与密钥。历史切换成功不保证将来所有迁移都可逆。

裸机编译见[贡献指南](../CONTRIBUTING.md)。`np migrate` 只执行迁移，`np` 会在启动时迁移并初始化。Go 镜像与 `make build` 都在编译时生成内嵌资源元数据，用于返回 `ETag` 和 `Last-Modified`。直接执行 `go build` 不会自动准备页面和这些元数据。
