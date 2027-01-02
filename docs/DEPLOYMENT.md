# NectarPush 部署指南

先按安装场景选择入口。本文默认从仓库根目录执行，Compose 命令在 `deploy/` 下执行。不要在命令输出、截图或问题报告中公开渲染后的配置。

| 场景 | 执行顺序 | 何时停止 |
| --- | --- | --- |
| 空实例 | [首次准备](#首次准备) → [启动](#启动与检查) → [初次登录](#初次登录) | 数据目录已有内容、端口已占用或密钥未妥善保存 |
| 已有实例 | [备份与恢复](#备份与恢复) → 在独立副本验证 → [升级与数据恢复](#升级与数据恢复) → [运行监控](#运行监控) | 备份无法验证、原密钥丢失或迁移报错 |

## 运行方式

| 目标 | 镜像和构建来源 | 如何启动 |
| --- | --- | --- |
| 使用 Go 发布版 | [默认 Compose](../deploy/docker-compose.yml) | 默认镜像标签为 `0.5.0`，可用 `NECTARPUSH_VERSION` 指定 Go 标签 |
| 从源码构建 Go | [Go Dockerfile](../deploy/Dockerfile.go) | 使用独立本地标签，见[Go 版](#go-版) |

项目只维护 Go 后端。[v0.5.0 正式版](https://github.com/leunghope/nectarpush/releases/tag/v0.5.0) 的镜像 `ghcr.io/leunghope/nectarpush:0.5.0` 支持 Linux amd64 和 arm64。`latest` 已更新至 `0.5.0`，后续可能随新版本变化。源码构建使用独立标签。历史 Node 0.2.1 不再作为部署或回滚选项，不提供 Node 回滚编排和验证。

Go 正式镜像以固定非 root 用户 `10001:10001` 运行，运行阶段只授予 `/data` 写权限。升级镜像不会自动修改宿主机目录权限；对已有目录的属主调整必须由维护者在独立副本验证后获授权执行。

### 数据与配置

Go 支持 SQLite、MySQL 和 PostgreSQL，默认仍为 SQLite。容器内默认数据库为 `/data/nectarpush.db`。Compose **不再自动挂载 `deploy/data/`**：`deploy/docker-compose.yml` 以 `source: ${NP_DATA_DIR:?…}` + `create_host_path: false` 绑定宿主机数据目录；`NP_DATA_DIR` 未设置或为空时 Compose 配置阶段直接失败，且不会自动创建目录。目录必须是**绝对路径**并预先创建好：`bash deploy/compose.sh`（见[Compose 部署](#compose-部署)）会在调用 `docker compose` 前拒绝缺失、为空、相对路径（即使目录存在）或不是目录的 `NP_DATA_DIR`；直接调用 `docker compose` 不执行该绝对路径预检。下文单容器示例使用 `$PWD/data`，与 Compose 路径不要混用。不要让两个实例同时迁移或写入同一份库。远端引擎的连接格式、TLS、权限、迁移和恢复见[数据库支持](DATABASE.md)；不是原有 SQLite 部署的强制迁移项。

`deploy/backup.sh`/`restore.sh` 使用同一命名：显式 `-d/--data-dir` 或环境变量 `NP_DATA_DIR`（兼容旧 `NP_DATA`，二者冲突即报错）；`NP_DATA_DIR` 只影响脚本/Compose 的目录定位，API 进程仍只读 `DATABASE_URL`。

| 变量 | 用法 |
| --- | --- |
| `SESSION_SECRET` | Compose 必填，连 `down` 也会校验。轮换会使原会话失效。 |
| `ENCRYPTION_KEY` | 用于加密通道凭据。未设置时回退到会话密钥。保留原有效值，随意更改会导致旧凭据无法解密。 |
| `DATABASE_URL` | 默认 `file:/data/nectarpush.db`。可用 MySQL 或 PostgreSQL URL（见[数据库支持](DATABASE.md#3-连接tls-与权限边界)）；SQLite 使用 `file:` 或本地路径。自定义时确认挂载点、网络、账号权限及备份范围。 |
| `NP_PORT` | Compose 仅绑定 `127.0.0.1`。宿主机端口优先使用非空的 `NP_PORT`，其次使用旧版 `PORT`，两者均未设置或为空时使用 `3000`。这两个变量都不传入容器，容器内仍监听 `3000`。直接运行 Go 二进制或 `pnpm api` 时，`PORT` 控制进程监听端口。 |
| `NP_DATA_DIR` | Compose 必填：宿主机数据目录的**绝对路径**（`create_host_path:false`，需预先创建并由 10001:10001 可读写）；`deploy/backup.sh`/`restore.sh` 也读它（兼容 `NP_DATA`，两者不一致报错）。 |
| `COMPOSE_PROJECT_NAME` | Compose 项目名，默认 `nectarpush`；生产与测试必须使用不同项目名以隔离网络/容器命名空间。 |
| `PUBLIC_BASE_URL` | 外部访问基址。OAuth 回调还受系统设置 `ServerAddress` 影响。 |
| `COOKIE_SECURE` | 未显式指定时按公开基址的 HTTPS 配置推导。HTTP 本地调试与 HTTPS 部署分开设置。 |
| `CORS_ORIGINS` | 允许携带凭据的请求来源，多个值用逗号分开。生产环境显式列出实际来源，留空会反射请求源。 |
| `TRUST_PROXY` | 默认关闭。仅在可信代理覆盖客户端转发头后开启。 |
| `TZ` | Compose 默认 `Asia/Shanghai`。 |

### 生产与测试隔离

生产与测试必须使用**独立**的配置目录（`.env`）、`COMPOSE_PROJECT_NAME`、`NP_DATA_DIR` 挂载、`NP_PORT`、网络与卷，以及独立的数据库实例/库与凭据；不得共用数据目录或同一 SQLite 文件。测试实例使用一次性隔离库/空库与测试凭据（如 `scripts/test-db-tls.sh` 生成的 127.0.0.1 回环实例），不得连接生产库。公开文档与仓库不写入测试机私有地址、生产路径或密钥。真实库门禁要求显式 `NP_VERIFY_REAL_DB=1` 并提供 8 个数据库连接变量（集成 2、测试 2、运行 4）；`NP_VERIFY_REAL_DB_SCOPE=all`（默认）另需 8 个 TLS 连接变量，共 16 个 URL，缺失直接失败，E2E 要求专用 `NP_E2E_*` 变量指向独立新建的 e2e 库（与真实库/TLS 验证互相隔离，详见内部验证清单，不在公开快照）；未设置相应变量时不得把跳过当作通过。

### 临时资源与留存

执行[受管任务](../CONTRIBUTING.md#临时资源生命周期)前，记录版本、工作树、健康状态、容器 ID、镜像摘要、端口、网络、卷和已存在的数据目录。测试、预发布使用不同的账号和独立主机或专用 Docker daemon。每轮单独分配 `COMPOSE_PROJECT_NAME`、回环端口、配置文件和数据目录。不得复用默认项目、生产挂载或长期测试库。Compose 预检本身不具备资源归属证明。

| 资源 | 处置和时限 |
| --- | --- |
| 临时库、进程、登录态、测试数据、源码副本、专用构建产物和凭据 | 证据写入后，在本次任务内正常关停，确认 PID、端口及占用再清理。未关停、重启后状态不明或资源归属变化时保留现场、立即告警。 |
| 专属容器、网络、演练卷和临时镜像标签 | 仅登记过的角色，按 Run ID、名称、标签、daemon 和引用关系复查。容器先正常退出，再释放专用卷、网络和无引用的临时标签。外部 Compose 项目与外接库单独对账。 |
| 工具链、共享依赖、镜像层、浏览器及编译缓存 | 不做全局清理。CI 优先一次性 Runner，任务结束销毁工作区。持久宿主按配额每周复核，超过 30 天未使用的缓存交责任人核销。 |
| 脱敏测试证据和资源登记 | GitHub 工具包及镜像摘要文件保留 1 天，验收工件 7 天。正式验收报告落库长期保存。私有运行记录建议保留 30 天后复核，待查失败记录不自动过期。 |
| 业务日志、审计日志、数据库、持久卷、备份、恢复前目录、回滚镜像及用户数据 | 不在清理白名单内。依既有合规、备份和回滚策略保留，未定期限前禁止删除。 |

远程测试和预发布的收尾按下列顺序执行。

1. 先将脱敏健康检查、版本、校验值和回归结果归档。密钥、数据库 URL、原始认证状态和完整容器配置均不得上传。
2. 按清单验证独占性。专用数据库由测试实例或一次性容器承载，脚本不删除外接服务器上的库、角色或共享数据。外接库必须另有已批准的回收方案。
3. 核对受管记录及所有临时服务的退出结果。额外创建的 Compose 服务由执行人核对项目与资源 ID 后逐个正常停止，确认无写入和其他引用才可移除。未登记的卷和目录保留待审，禁止全局 prune、强停或批量删卷。
4. 对照基线复核长期服务健康、镜像摘要、端口与挂载。核实回滚仍可用，登记每个差异及责任人。失败、超时、取消和无法运行退出钩子均按相同标准验收。

**生产只读边界**　先核对发布单、当前和回滚版本引用、挂载与保留策略。仅过期的部署临时物可列入候选。逐项列明归属、使用状态、影响面、备份恢复验证、审批人、执行窗口、回滚步骤和复核人。未获授权不得执行生产清理、停止服务、切换数据、注入故障或运行测试夹具。测试工具不提供生产写入开关。备份和恢复脚本只在有授权的运维窗口显式调用。

### Go 数据目录权限

Go 镜像启动前会检查本地 SQLite 文件及其父目录是否可写；权限不足时以非零状态退出，不会递归改权、重建空库或覆盖原文件。新装时先准备目录；下列命令只用于**新建的空目录**，已运行实例或旧卷必须先停写、备份并单独确认变更：

```bash
install -d -o 10001 -g 10001 -m 0750 /srv/nectarpush/data   # 换成你的绝对 NP_DATA_DIR
# 若沿用下文单容器/Compose 示例目录：install -d -o 10001 -g 10001 -m 0750 deploy/data
```

宿主机用户或 Docker 引擎无法映射该 UID 时，不要用 `chmod 0777` 绕过；改为在受支持的 Linux 主机上赋权，或使用 PostgreSQL/MySQL 并把连接串指向远端库。已有数据目录（无论 `NP_DATA_DIR` 指向何处）若文件属主不同，启动日志会给出数据库路径和运行 UID。旧目录改权、目录迁移或从备份恢复到新目录必须先验证副本；保留原目录和原属主信息用于回退。不要在生产实例上直接执行 `chown -R`。

数据库备份、恢复和回滚不会自动修复运行权限：`restore.sh` 写入新目录时保留目标目录的属主与权限，写入新命名卷时按目标镜像的 `Config.User` 设置属主，并在切换前以该身份验证可写。目录恢复不能在无权限的普通用户下修改目标属主；请由获授权的维护用户或 root 在独立副本上执行。

### 首次准备

以下示例适合新建的本机实例。已有数据请从凭据管理器恢复原密钥。先检查目标目录和端口，避免与现有实例共用。仅在 `deploy/.env` 不存在时生成配置，保管好这份文件，禁止提交或粘贴到日志。

```bash
cd deploy && (
  set -euC
  umask 077
  session=$(openssl rand -hex 32)
  encryption=$(openssl rand -hex 32)
  printf 'SESSION_SECRET=%s\nENCRYPTION_KEY=%s\nCORS_ORIGINS=http://127.0.0.1:3000\nNP_DATA_DIR=%s\n' \
    "$session" "$encryption" "$PWD/data" > .env
)
```

`NP_DATA_DIR` 写入绝对路径（示例为 `deploy/data`）；先按[Go 数据目录权限](#go-数据目录权限)创建并赋权。`SESSION_SECRET` 与 `ENCRYPTION_KEY` 只存运行环境，数据库归档不包含它们，需单独保管。仅在上一步成功或已备妥原配置后继续。已有数据且原密钥不可用时，先停止升级，确认能恢复凭据。

## 启动与检查

### 单容器运行发布版

在 `deploy/` 下运行。此例固定使用 `0.5.0` 镜像，仅绑定本机回环地址。

```bash
docker run -d --name nectarpush \
  -p 127.0.0.1:3000:3000 \
  -v "$PWD/data:/data" --env-file .env \
  ghcr.io/leunghope/nectarpush:0.5.0
```

直接运行时 `--env-file` 将文件内容传入容器。Go 镜像默认 `PORT=3000`，本例映射 `127.0.0.1:3000:3000`；如果在 `.env` 中自定义了 `PORT`，容器监听端口随之改变，端口映射的容器端也要使用同一值（例如 `-p 127.0.0.1:8080:8080` 配 `PORT=8080`）。应用只读 `DATABASE_URL`；镜像默认 `file:/data/nectarpush.db` 指向挂载的 `/data`。

### Compose 部署

在 `deploy/` 下选择一条路径。Compose 需要 `deploy/.env`（或环境）中已设置 `SESSION_SECRET` 与绝对路径 `NP_DATA_DIR`，且 `NP_DATA_DIR` 必须已存在、是目录并赋给 `10001:10001`。**Compose 命令统一走 `bash deploy/compose.sh <子命令>`**：包装器切到 `deploy/` 后先做预检（读取 `deploy/.env` 或透传的 `--env-file`，shell 环境优先），拒绝缺失/空白的 `SESSION_SECRET`、缺失/空/相对（即使相对目录已存在）/不存在/非目录的 `NP_DATA_DIR`（退出码 2，不调用 docker，诊断不回显密钥）；预检通过但本机无 `docker` 时返回 127。直接调用 `docker compose` 只具备 Compose 自身的 `${NP_DATA_DIR:?}` 非空校验与 `create_host_path:false`，**不会执行绝对路径预检**。旧版只设置 `PORT` 的部署可以沿用原宿主机端口。升级后仅绑定回环地址，原先直接访问宿主机 IP 的客户端需要改用反向代理。从其他主机访问时请在本机反代（如 nginx）终止 TLS 并转发到 `127.0.0.1` 上的实际宿主机端口，或在隔离测试环境自备 Compose override 显式放开绑定（本仓库未提供该 override）。首次改密完成前限制外部访问。

**启动 Go 正式版**。生产实例应固定镜像版本。旧配置中的 `NECTARPUSH_VERSION` 会覆盖默认标签。升级到 `0.5.0` 时，请确认 `config --images` 输出的是 `ghcr.io/leunghope/nectarpush:0.5.0`，再拉取和启动镜像。

```bash
bash deploy/compose.sh config --quiet &&
  bash deploy/compose.sh config --images &&
  bash deploy/compose.sh pull &&
  bash deploy/compose.sh up -d --no-build
```

**本地构建 Go**。使用独立标签，避免把本机构建结果写到发布标签上。仅在空闲的测试环境执行，隔离项目名、容器名、端口、数据挂载和外发目标。已有实例请先看[升级与数据恢复](#升级与数据恢复)。

```bash
NECTARPUSH_VERSION=local-go bash deploy/compose.sh up -d --build --pull never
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

`redirect_uri` 由系统设置里的 `ServerAddress` 优先拼装（其次 `PUBLIC_BASE_URL`，都没有才回退 `http://127.0.0.1:<PORT>`，其中 `<PORT>` 是进程环境变量 `PORT`，默认 3000；Compose 下宿主端口优先使用 `NP_PORT`，兼容旧版 `PORT`，公开访问请显式配置 `PUBLIC_BASE_URL` 或 `ServerAddress`），即 `<基址>/api/auth/oauth/<provider-id>/callback`，**不读请求头**。实际生效的基址可在「系统设置 → OAuth2」每个提供方的回调地址处看到并复制（接口 `GET /api/options/oauth2/callback` 返回 `{base_url, source}`）。换域名 / 换端口后，必须到身份提供方登记新的完整 URI，否则 IdP 会以 `redirect_uri_mismatch` 拒绝。基址必须与浏览器地址栏的 scheme/host/port 完全一致。

配置步骤：

1. 复制 `deploy/nginx.conf.example`，替换 `server_name`、证书路径、`upstream` 地址。
2. 应用侧设置 `PUBLIC_BASE_URL=https://<域名>`、`TRUST_PROXY=true`、`COOKIE_SECURE=true`，重启。
3. `nginx -t` 通过后 reload；确认 80→443 跳转生效。
4. 验证登录响应的 Cookie 属性及 OAuth 跳转的 `redirect_uri`。在已登录的浏览器网络面板查看 `/api/events` 是否保持连接并持续收到心跳。
5. 到身份提供方登记新回调 URI，并做一次真实登录验证。

> 正式上线须使用受信证书，并把 IdP 侧回调、DNS、HSTS 一并切换。

## 备份与恢复

在仓库根目录使用 [backup.sh](../deploy/backup.sh) 与 [restore.sh](../deploy/restore.sh)。先确认实际数据目录或卷名，停写并预留维护窗口。

以上脚本及下文的目录/命名卷恢复面向 SQLite 数据目录。MySQL 和 PostgreSQL 由 Go 的 `np backup`、`np restore`、`np migrate-data` 或数据库原生命令备份恢复，不能把 SQLite 文件归档流程套用到远端库；操作入口和权限要求见[数据库支持的备份与恢复](DATABASE.md#5-便携逻辑备份恢复np-backup--np-restore--np-migrate-data)。

```bash
# 必须显式给出来源（-d 目录 或 -v 卷）与输出根目录（-o）；不再猜测 deploy/data 或 backups/
bash deploy/backup.sh -d /srv/nectarpush/data -o /var/backups/nectarpush
# 容器原本在运行时加 -c：先停写，备份后自动启动并等待运行/健康检查
bash deploy/backup.sh -d /srv/nectarpush/data -o /var/backups/nectarpush -c nectarpush
# 命名卷需要 --image（或由 -c 推导；镜像需含 tar）
bash deploy/backup.sh -v nectarpush_data -o /var/backups/nectarpush --image ghcr.io/leunghope/nectarpush:0.5.0
```

必须为绝对路径，输出目录不得位于数据目录内。`-d` 指定宿主机数据目录（或 `NP_DATA_DIR`），`-o` 指定独立输出根目录（或 `NP_BACKUP_ROOT`，兼容 `NP_BACKUP_DIR`）；只归档 SQLite 数据文件、允许的 `-wal`/`-shm`/`-journal` 侧车文件，以及 Go 持久迁移锁 `<db>.migrate.lock`（必须为 0 字节普通文件；非 0 字节、错误文件名、符号链接、目录形式均拒绝）。归档成员白名单与目录规则一致；归档保留 0 字节 `.migrate.lock`，恢复时原样恢复（模式 0600），`--replace-existing` 的旧数据保留区也包含该锁文件，恢复不会把它当数据库。数据目录出现其他额外/未知文件会被拒绝。输出归档路径、`备份完成：<路径>（<字节> 字节）`与 `sha256：<hex>`（摘要不写文件，请自行记录）；归档和校验通过后才原子发布最终文件名。传入 `-c` 时只重启原本运行的容器，启动或健康检查失败返回非零退出码；省略 `-c` 时应先停止写入。退出码：`0` 成功，`1` 校验/备份失败，`2` 用法错误。

两种恢复方式均需 Python 3.9 或更高版本及标准库 SQLite 支持。备份脚本在归档前检查源身份、目录/卷中的 SQLite 文件、八张业务表、完整性和迁移账本（`20261108152739_init`、`20261113035000_oauth_bindings`、`20261114160000_rename_custom_to_webhook`）；空目录、无数据库目录、额外未知文件或校验失败的归档不能发布为成功备份。先确认备份来源和校验值，保管好原加密密钥。通过 SSH 运维时，在运行 Docker 引擎的主机上执行脚本，确保归档和临时路径在该主机可用。

**目录恢复**先在独立空目录演练。确保数据目录所在文件系统有空间容纳解压副本。以能够读写目标及其父目录的同一用户执行。

```bash
mkdir -p "$RESTORE_DIR"
bash deploy/restore.sh -d "$RESTORE_DIR" "$ARCHIVE"
# 备份路径也可只给备份根目录（仅含 .tar.gz 时按文件名取最新，最新损坏不回退）、
# 解包后的备份目录，或 -b/--backup "$ARCHIVE"；选项可放在路径前或后
```

1. 脚本在同一父目录建立 `.np-restore-*` 工作目录，先完整校验归档再碰目标：只接收普通文件及目录，拒绝额外/未知文件与路径异常；校验八张业务表、迁移账本、SQLite 完整性后才允许停机；空目录、错误目录、空归档、伪结构和无效数据库均明确失败。`--replace-existing`（`--force` 仅为别名）要求原目标本身是合法 NectarPush 目录，原目录完整保留在工作目录的 `previous/`，再将已验证副本换入；两次换名之间有短暂空窗，请在维护窗口操作。**目标非空且未带 `--replace-existing` 时明确拒绝**（`错误：恢复目标非空，拒绝覆盖已有数据；…`），不会覆盖已有数据，失败时自动回滚且原目录不被破坏。
2. 新目录先按[Go 数据目录权限](#go-数据目录权限)准备属主和权限；恢复副本会在切换前改为目标目录的属主、组和权限。若目标目录属于 root 而 Go 容器以 `10001:10001` 运行，恢复后仍会权限不足，应先恢复到独立的新目录并验证，再由应用身份接管。
3. 对运行中的实例传入 `-c nectarpush`。启动后等待容器健康检查，没有健康检查时仅核实运行状态。启动检查失败时，停止新进程、保留失败副本并回滚旧目录。若无法确认新进程已停止，不强行换回，请先停写并核对日志中的工作目录。未指定容器时需自行启动和验收。
4. 核实登录、消息、通道、投递记录。工作目录含敏感数据，成功与失败副本均不会自动清理。按备份保留要求确认后另行处理。

**旧版命名卷恢复**只接受新卷名。仓库当前的 Compose 默认挂载宿主机目录，只有实际使用命名卷的部署才需要此流程。先记录原卷名、镜像版本和挂载配置。准备本机已有、可信且含 `sh`、`ls`、`cp`、`diff`、`chown` 和 `chmod` 的辅助镜像，临时目录和新卷各需容纳一份解压数据。建议显式传入接管该卷的目标应用镜像 `--image`（或环境变量 `NP_IMAGE`；未传时脚本可能回退默认镜像），脚本读取它的 `Config.User` 决定新卷属主；用其他镜像时，其配置用户必须与目标运行身份一致且为数字非 root UID[:GID]。

```bash
bash deploy/restore.sh -v "${NEW_VOLUME:?}" --image "${TARGET_IMAGE:?}" "$ARCHIVE"
```

1. 脚本在临时目录执行与目录恢复相同的归档和数据库检查，核实新卷创建标记及空卷状态，复制后递归比对内容。已有卷即使为空也拒绝复用。命名卷模式拒绝 `--replace-existing`/`--force`、`-c` 和非空的 `NP_CONTAINER`；只接受全新的卷名。旧自动化需改用明确的新卷名。
2. 脚本的复制辅助容器会临时以 root 只读挂载解压目录并只写入新建卷，按目标镜像的 `Config.User` 设置新卷属主；随后以该运行身份验证数据库和目录可写。Go 镜像因此得到 `10001:10001`。原卷不会被读取以外的操作修改。
3. 成功仅表示新卷已写入且比对通过。脚本不切换挂载、不启停业务容器。失败时保留已创建的卷供排查，勿挂载到生产实例。重试请另选新卷名。
4. 在隔离环境验证新卷，使用原加密密钥，禁止真实外发。确认备份时间点和可能丢失的后续写入。切换前停止写入和实例，将实际部署的 `/data` 挂载改为新卷并重建容器。恢复流量前检查健康状态、登录、消息、通道和投递记录。
5. 验收失败时先确认新实例已停止，再恢复原卷挂载与原配置并重建容器，复核健康状态。若新卷已接收写入，先核对增量数据再恢复原卷。原卷保留到验收完成并单独确认清理为止。

### 部署脚本实测注意（2026-12-29 22:54 复测）

- Go 迁移/API 启动会在 SQLite 数据目录持久创建零字节锁文件 `<db>.migrate.lock`（`internal/db/migrate_lock.go`）。D 已于 22:52 更新 `deploy/check_sqlite.py` 白名单并补测试；22:54 复测：`bash deploy/backup.sh -d <含 nectarpush.db.migrate.lock 的数据目录> -o <输出目录>` 退出 0，生成 3961 字节归档（成员 `./`、`nectarpush.db`、`nectarpush.db.migrate.lock`）并打印 sha256；`bash deploy/restore.sh -d <空目录> <归档>` 退出 0，恢复出 DB（114688 字节，sha256 `1534bd9a97f6edbc8fa9a24a60b99d53bf3e162b1656fbc98d1b368b8da3b001`）与 0 字节锁（模式 `0600`），与源一致且源不变；非 0 字节锁（1 字节）被拒绝（`backup_rc=1`、无归档）。`PYTHONPATH=deploy python3 -B -m unittest deploy/test_restore.py` 现为 72 tests OK。22:51 旧版曾以“数据目录包含意外的额外条目 'nectarpush.db.migrate.lock'”退出 1；该限制已解除，无需手工剥离锁文件，也无需把 DB 复制到干净目录。日志：`/tmp/np2-deploy/p0-migrate-lock-full.log`、`p0-migrate-lock-real-cli.log`、`p0-migrate-lock-nonzero-reject.log`。
- `np backup` 对仅 `np migrate --apply`、从未启动 API（八表业务行合计 0 行，迁移账本行不计）的库退出 1（`backup: sqlite backup export: operation failed`），不创建输出/`.partial`、不修改源；三库一致，属严格备份契约（`Export` 拒绝零行业务数据 `backup contains no rows`），与锁/权限/在线备份无关。先启动一次 API 完成 root 种子（或写入至少一条业务数据）后 `np backup` 成功（`backup written` + `sha256`）；若只需复制空 schema 库，请用数据库原生复制或重新执行迁移。

## 升级与数据恢复

版本回滚验证已取消，不再支持回切到 Node 后端（Node 后端、回滚 Compose 与旧回滚检查脚本均已按授权移除，不属于支持范围；旧后端退役核对记录见内部删除确认清单与 Node 互操作证据）。数据库备份、恢复、迁移失败保护和重启持久化验证仍需保留。

| 时点 | 操作和判断依据 |
| --- | --- |
| 切换前 | 暂停上游写入，等待在途投递完成。记录当前镜像、挂载、版本、消息和通道数量，备份数据库并核实原密钥可用。 |
| 升级 Go | 停写并停止旧服务，再按[Compose 部署](#compose-部署)启动当前 Go 镜像。Go 使用内嵌 SQL 及兼容的 `_prisma_migrations` 记账，复用原密钥和数据目录。不得自动迁移生产数据库。 |
| 验证 | 检查容器健康、`/api/health`、`/api/version`、工作台登录、消息与通道数量及原有凭据可用性。迁移报错、无法登录或数据异常时停止放量。 |
| 数据恢复 | 确认当前实例已停止写入，在独立副本用迁移前备份验证恢复，核对恢复点与数据损失后再决定是否切换。SQLite 按[备份与恢复](#备份与恢复)处理，MySQL/PostgreSQL 按[数据库支持](DATABASE.md#5-便携逻辑备份恢复np-backup--np-restore--np-migrate-data)处理。 |

升级或恢复失败时保留故障现场和当前备份，不覆盖生产数据。对无法原子执行的 MySQL DDL，按已应用迁移账本识别步骤并从备份恢复，不假设整批事务可回滚；MySQL 部分 DDL 失败后账本保留 unfinished 记录，须先人工核对已生效 DDL，再执行 `np migrate --recover <name>` 并按[数据库支持](DATABASE.md#4-迁移np-migrate)重试。生产实例的升级、重启和切换不在本轮授权范围。
### 运行监控

服务停机时为异步投递预留最多 10 秒等待。启动时统计未完成的消息和含待处理明细的消息，记录数量，不自动重发。若出现告警，先核对上游是否已接收、投递明细和服务日志。写回失败不代表上游未收到消息，确认后再决定是否人工补发。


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

Go 正式镜像可从仓库根目录构建。构建需要根清单、`pnpm-workspace.yaml` 与锁文件、`apps/web`、`packages/shared`、`apps/api-go`、[Go Dockerfile](../deploy/Dockerfile.go) 及其[构建过滤规则](../deploy/Dockerfile.go.dockerignore)。前端构建阶段使用 Node.js 和 pnpm。使用 [Compose](../deploy/docker-compose.yml) 即可，不再需要 Node 后端源码或 Node 回滚 Compose。

```bash
docker build -f deploy/Dockerfile.go -t ghcr.io/leunghope/nectarpush:local-go .
```

Go 镜像与 `make -C apps/api-go build` 将根 [package.json](../package.json) 的版本编入二进制。镜像构建可显式传入 `--build-arg APP_VERSION=版本号` 和 `--build-arg GIT_COMMIT=提交号`。启动后检查 `/api/version`，版本依次取 `APP_VERSION`、`npm_package_version` 和内置值。未提供提交号时 `commit` 为 `null`。直接执行 `go build` 保留兼容回退值，不能用于核对发行版本。不要将凭据传入构建参数。

可选的[镜像冒烟测试](../deploy/test_go_image.sh)使用无外网的临时容器和空内存盘，检查前端资源、缓存验证头、初始化与正常停机。它会在退出时移除测试容器，不能挂载已有数据。

```bash
docker run --rm -i --network none --tmpfs /data --entrypoint /bin/sh \
  ghcr.io/leunghope/nectarpush:local-go -s < deploy/test_go_image.sh
```

若使用上述本地镜像，在隔离测试环境执行 `NECTARPUSH_VERSION=local-go docker compose up -d --no-build --pull never`，按上文[升级与数据恢复](#升级与数据恢复)进行数据验证；不得自动提升为生产镜像。SQLite 仍使用 `_prisma_migrations` 账本；MySQL/PostgreSQL 使用独立迁移账本，按[数据库支持的存量数据迁移](DATABASE.md#9-存量数据迁移node-时期留存的-sqlite)导入或恢复数据。

`deploy/test_go_image.sh` 还会断言容器进程不是 root、`/data` 可写而 `/app` 只读，并在同一内存盘上重启确认已有数据库不被重建。`deploy/test_go_volume.sh <go-image>` 以一次性命名卷验证停机归档、新卷恢复、非 root 读写、重启后版本/账号/消息数/状态/UUID 持久化与数据校验；不再接受 Node 回滚镜像或执行版本回切。该演练只在隔离测试环境执行，使用自带的专用卷名；不要在生产机运行。

本机仍无 Docker（`docker`/`podman`/`colima`/`lima`/`orbstack`/`nerdctl` 均不可用），`deploy/test_compose.py` 在本机为静态契约测试（42 tests，`OK (skipped=2)`：2 个依赖真实 Docker/Compose 的用例显式 skip，skip 不计为通过）。第二轮整改在远端隔离的 amd64 Linux 测试主机（Debian 13，2 vCPU/6 GiB；Docker Engine 29.9.1、Compose 5.8.1、buildx 0.39.1，仅 amd64）上，从远端构建包 `final-src.tar.gz`（506 文件，不含 `docs/`，早于 02:04 测试-only 断言修正；镜像不含测试文件）重建镜像 `ghcr.io/leunghope/nectarpush:round2-20261230-candidate`（`sha256:8f75e6302980…`，v0.3.0/`cc8ad10`）并实测：`deploy/test_compose.py` 真实 Docker 渲染与 live Compose 42/42 通过（0 skipped）；`deploy/test_go_image.sh`（非 root、只读根、tmpfs `/data`、无 SQLite 冲突、重启）、`deploy/test_go_entrypoint.sh`（默认入口 PID 1 `/app/np`、`10001:10001`、只读 `/app`、可写 `/data`、`/tmp` noexec、健康检查与优雅停机）、`deploy/test_go_volume.sh`（3 个演练容器、命名卷备份/恢复/重启持久化）均通过；live Compose（`nectarpush-test`，`127.0.0.1:13300`）覆盖新装、重启、停启、`down`+`up`、`down` 后数据持久化（SQLite，DB SHA-256 不变、2 条消息保留）；ENV-03 启动失败/恢复 7/7 通过；容器化 MySQL 8.4.13 / PostgreSQL 17.12 应用冒烟 460/460 探针断言通过（DML-only 运行账号 + 迁移账号，隔离桥接明文 + 显式 `NP_ALLOW_INSECURE_DB=1`，**未验 TLS**）。最终树完整 `verify.sh`/E2E 已在内部隔离验证中复跑通过（默认 SQLite `--install` 17/17、真实三库 23/23、`--go` 16/16、反向套件 attempt4 14/14；详见内部第二轮最终验证记录）。**未验证**：arm64 镜像、真实 GitHub Actions 工作流、容器内备份/`migrate-data`、生产部署与生产数据/生产库；生产仅有候选配置（内部路径不复述，0600，未展示内容、未启动生产项目）。以上为远端隔离测试环境结果，不构成生产上线授权；静态检查结果仍不能替代容器实测。证据保存在内部第二轮验证记录（不随公开仓库发布）。

裸机编译见[贡献指南](../CONTRIBUTING.md)。`np migrate` 只执行迁移，`np` 会在启动时迁移并初始化。Go 镜像与 `make build` 都在编译时生成内嵌资源元数据，用于返回 `ETag` 和 `Last-Modified`。直接执行 `go build` 不会自动准备页面和这些元数据。
