# 贡献指南

使用发布镜像请从 [README](README.md) 开始。本页面向源码开发。先选择实际运行的后端，再按[修改入口](#选择修改入口)定位实现和[验证范围](#构建和验证)。以下命令从仓库根目录执行。

## 本地运行

使用 Node.js 22 和 `package.json` 指定的 pnpm 10.30.3。保留 `pnpm-lock.yaml`，不混用包管理器。准备空的开发数据库，密钥通过本机凭据管理器或当前终端临时注入，勿复用生产数据。

| 目标 | 开发入口 | 主要前提 |
| --- | --- | --- |
| 调试正式后端或验证单二进制 | [本地运行 Go](#本地运行-go) | Go、Make、Web 和共享类型工具链，可不检出 `apps/api` |
| 调试 Node 回滚版本或比对两端 | [本地运行 Node](#本地运行-node) | 完整工作区、Prisma 和独立 SQLite 数据库 |
| 只做回归 | [构建和验证](#构建和验证) | 先停止占用测试端口的开发实例，测试自行创建合成库 |

### 本地运行 Go

在可信开发网络中，准备 [go.mod](apps/api-go/go.mod) 要求的工具链和空闲的 3000 端口。安装依赖后，已设置 `DATABASE_URL` 和 `SESSION_SECRET` 的环境可直接运行 `pnpm api` 构建页面并启动 Go。使用已有数据库时还需保留原 `ENCRYPTION_KEY`。首次试用可按以下步骤分开构建和启动。

```bash
pnpm install --frozen-lockfile --filter web... --filter @nectarpush/shared &&
  pnpm --filter web build &&
  make -C apps/api-go build
```

仅在构建成功后启动。以下子 Shell 使用独立数据和随机密钥，适合一次性试用。要跨启动保留会话和通道凭据，请自行保管并复用同一组密钥与数据库。

```bash
(
  set -eu
  umask 077
  data_dir=$(mktemp -d)
  session=$(openssl rand -hex 32)
  encryption=$(openssl rand -hex 32)
  DATABASE_URL="file:$data_dir/nectarpush.db" SESSION_SECRET="$session" \
    ENCRYPTION_KEY="$encryption" PORT=3000 ./apps/api-go/bin/np
)
```

进程启动时应用内嵌迁移。另开终端检查 `curl -fsS http://127.0.0.1:3000/api/health` 和 `curl -fsS http://127.0.0.1:3000/api/version`，打开[工作台](http://127.0.0.1:3000)完成[初次登录](docs/DEPLOYMENT.md#初次登录)。修改前端后重新构建二进制。需要前端热更新时可另开终端启动 `pnpm --filter web dev`。

### 本地运行 Node

**终端一，启动 API**。以下命令以首次运行的 POSIX shell 为例，使用独立的临时目录。每步成功后再继续。需要跨会话保留开发数据时，用稳定的数据库路径和相同的密钥。

```bash
pnpm install --frozen-lockfile
NP_DEV_DIR=$(mktemp -d)
export DATABASE_URL="file:${NP_DEV_DIR:?}/nectarpush.db"
export SESSION_SECRET="$(openssl rand -hex 32)"
export ENCRYPTION_KEY="$(openssl rand -hex 32)"
export CORS_ORIGINS="http://127.0.0.1:5173,http://localhost:5173"
pnpm --filter api exec prisma migrate deploy
pnpm api:node
```

`pnpm api:node` 生成 Prisma 客户端并启动 Nest 监听，建表迁移需提前执行。服务监听 3000 端口，限定在可信开发网络使用。用 `curl -fsS http://127.0.0.1:3000/api/health` 检查 API。

**终端二，启动工作台**。运行 `pnpm --filter web dev`，访问 [Vite 本地地址](http://127.0.0.1:5173)。空库按[初次登录](docs/DEPLOYMENT.md#初次登录)完成改密。[Vite 配置](apps/web/vite.config.ts)会把 API、推送、Webhook 和 WebSocket 请求代理到 3000 端口。

| 现象 | 检查 |
| --- | --- |
| 找不到表或连接串 | 确认迁移和启动命令在同一终端、使用同一个 `DATABASE_URL`。 |
| 页面能打开，接口连接失败 | 先检查 API 健康接口，再核对代理目标和端口。 |
| 全新检出运行测试缺少构建产物 | 运行下方完整验证，先构建两个应用再执行集成测试。 |

## 选择修改入口

| 场景 | 代码入口 | 首选回归 |
| --- | --- | --- |
| 修改推送字段 | [Node 推送](apps/api/src/modules/push/) · [Go 推送](apps/api-go/internal/modules/push/) | [契约测试](apps/api/test/contract.e2e.spec.ts) |
| 新增通道 | [Node 注册表](apps/api/src/channels/registry.ts) · [Go 通道](apps/api-go/internal/channels/) · [表单](apps/web/src/pages/channels/ChannelEditPage.tsx) | [适配器测试](apps/api/test/adapters.spec.ts) · [动态表单](apps/web/e2e/08-j8-channel-forms.spec.ts) |
| 修改消息或实时展示 | [Go 消息](apps/api-go/internal/modules/messages/) · [Node 消息](apps/api/src/modules/messages/) · [React 页面](apps/web/src/pages/messages/) | [实时隔离](apps/api-go/internal/modules/auth/transport_test.go) · [群组](apps/web/e2e/03-j3-group-fanout.spec.ts) · [异步](apps/web/e2e/04-j4-async.spec.ts) |
| 修改数据结构 | [Prisma 模型](apps/api/prisma/schema.prisma) · [Go 迁移](apps/api-go/internal/db/migrate.go) | 检查新库、旧库升级及两种后端的兼容性。 |

### 示例：新增一个推送参数

1. 先改 [OpenAPI](docs/openapi.yaml)。检查 GET、POST、版本化别名，以及 query 和 body 同名时的语义。
2. 更新 Node 和 Go 对应解析、默认值与校验。若影响下游，核对持久化和每个相关适配器。补充正常、缺省、冲突和错误输入测试。
3. 运行 `pnpm --filter @nectarpush/shared gen` 生成共享类型，检查 `packages/shared/src/schema.d.ts` 的差异。同步调用方及 [API 指南](docs/API.md)，再运行 `pnpm --filter @nectarpush/shared gen:check`。
4. 检查两种后端的响应状态、业务结果和投递明细。若外部服务使用替身，在 PR 中说明验证边界。

新增通道还要核对类型标识、能力、配置字段、敏感字段掩码、指引、测试发送及失败回执。已有表单由 `GET /api/channels/types` 驱动。优先复用描述信息与通用组件。

## 构建和验证

在 Git 工作区根目录运行验证。准备 Git、Bash、Node.js 22 最新补丁版、项目指定的 pnpm 和 `sqlite3` 命令。全量检查还需 Make、[Go 工具链](apps/api-go/go.mod)和 golangci-lint，版本可对照 [CI](.github/workflows/ci.yml)。首次使用时执行以下命令，Linux CI 还会安装浏览器系统依赖。

```bash
pnpm install --frozen-lockfile
pnpm --filter web exec playwright install chromium
bash scripts/verify.sh --go
```

| 范围 | 命令 | 覆盖内容 |
| --- | --- | --- |
| 前端快速检查 | `pnpm --filter web typecheck` 和 `pnpm --filter web test` | TypeScript 和组件测试 |
| 本地迭代 | `bash scripts/verify.sh --no-e2e` | 共享类型与 OpenAPI 一致性、类型检查、API 与 Web 构建、两端单测与集成测试 |
| 提交前完整检查 | `pnpm run verify` | 执行 `--go`，覆盖 Go 构建、测试、静态检查、双端互操作和 Node 浏览器回归。另用 `pnpm --filter web e2e:go` 检查正式后端 |
| Go 相关修改 | `bash scripts/verify.sh --go` | 准备嵌入资源，追加 Go 构建、vet、测试和 lint，缺少必要工具时失败。 |
| Go 独立验证 | `bash scripts/verify.sh --go-only --install` | 仅安装 Web 和共享类型所需依赖，执行契约类型检查、Web 构建与测试、Go 二进制构建、vet、原生测试、lint 和 Go 浏览器回归。 |
| Go HTTP 兼容回放 | `bash scripts/go-parity-all.sh --replay` | 使用 Go 新建合成库，逐项与已审查的 Node 响应摘要比较。独立执行，不启动 Node 后端。 |
| 双后端行为 | `bash scripts/go-parity-all.sh` | 构建最新 API 后执行，以独立测试库对比 HTTP 响应。 |
| 目录备份与恢复 | `python3 -B deploy/test_restore.py -v` | 使用合成 SQLite 库和 Docker 替身演练异常与回滚。 |
| 部署修改 | `python3 -B deploy/test_compose.py` 和[部署指南](docs/DEPLOYMENT.md#compose-部署) | 用 Docker Compose 比较两份配置。涉及运行时的改动还需隔离验证起停、健康检查及重启后数据保留。 |

修改 OpenAPI 或 Go 的 SQL 定义后，使用 sqlc v1.31.1 和 oapi-codegen v2.9.0 执行 `make -C apps/api-go gen`，审查生成差异，再运行 `make -C apps/api-go gen-check` 只读比对。常规验证无需安装这两个生成器。Go 原生测试比对内嵌迁移与 sqlc 结构。完整仓库的双后端检查还会逐字节比对 Prisma 迁移。

[验证脚本](scripts/verify.sh)默认在测试前构建 Node API 和 Web。API 部分集成测试和 Playwright 均依赖构建产物，单独运行 `pnpm test` 或 `pnpm --filter web e2e` 前先执行 `pnpm --filter api build && pnpm --filter web build`。

### Go 独立验证

`--go-only` 可在未检出 `apps/api` 的工作区运行。保留根清单、锁文件、前端工具链和 Chromium。首次需要安装浏览器时，先用 `--go-only --install --no-e2e` 准备依赖，再安装 Chromium 并运行 `--go-only`。浏览器验证从临时目录启动内嵌页面的二进制，清除版本环境变量后比对 `/api/version` 和根清单。

### HTTP 兼容基准

在仓库根目录执行上表中的回放或双端差分。准备 Node.js 22 最新补丁版、Go、Python 3、Bash、curl、jq、sqlite3、lsof 和 sha256sum 或 shasum。确保本机测试端口可用，具体端口见[差分脚本](scripts/go-parity-all.sh)。两种模式共用脚本和端口，按顺序运行。Node.js 仍运行合成数据工具和本机模拟上游。

- **排查 Go 回归**。独立回放从源码编译 Go，使用[用例](scripts/go-parity/cases/)的原始请求、分组、顺序和归一化响应核对[基准](scripts/go-parity/node.sha256)。失败时按组名和序号定位，序号从 1 开始，忽略空行和整行注释。检查请求、登录前提、状态码、响应类型、Cookie 数量、正文和用例声明的动态字段。
- **核实两端当前行为**。先在完整仓库构建最新 Node API，再执行双端差分。两端各用独立数据库副本，结果与历史回放分开报告。
- **更新基准**。在完整仓库确认用例及预期变化，构建最新 Node API 后执行以下命令。仅全组双端一致才会写出新文件，目标必须不存在。审查差异并确认变更范围后再更新仓库基准，重新执行两种模式。勿提交数据库、Cookie、原始响应或调试日志。

```bash
sample_dir=$(mktemp -d) &&
  bash scripts/go-parity-all.sh --record "$sample_dir/node.sha256" &&
  diff -u scripts/go-parity/node.sha256 "$sample_dir/node.sha256"
```

`diff` 返回 1 表示存在差异。先核对发生变化的分组、序号和契约，避免用新基准掩盖回归。

### 双后端互操作

在完整工作区使用 `--go`，与 `--go-only` 分开运行。双端 HTTP 差分需要两套后端，另按上表执行。

Go 查询和互操作测试在各自的临时目录应用内嵌迁移，自动准备测试数据，无需提供数据库或个人凭据。Go 模块默认运行原生测试，单独运行时需先准备 Web 资源才能覆盖静态服务。`--go` 设置 `NP_FULL_VERIFY=1` 并启用 `nodeinterop` 构建标签，强制验证静态资源、迁移、凭据和会话互操作。直接运行含互操作的竞态检测时，用 `go test -tags=nodeinterop -race -count=1 ./...` 并先构建两个应用与嵌入资源。

验证开始和退出时会[比较 Git 可见的改动](scripts/verify-worktree.mjs)，包括暂存区、已修改和未跟踪文件。可以带着已有改动运行。出现新差异时脚本会列出路径并返回失败，保留文件供检查。请避免在验证期间编辑同一工作区。

### 截图与验收

普通 Playwright 运行把截图放在 `apps/web/test-results/<用例>/screenshots/`。需要审查候选图时执行 `pnpm --filter web e2e:evidence`，该命令重建 API 与 Web、运行浏览器用例，将结果单独输出到 `apps/web/.playwright/evidence/<用例>/screenshots/`。再次运行同一模式会更新对应输出目录。

导出模式固定工作台日期和测试通道编号，在截图中遮盖动态创建时间和 SMTP 端口，保留实际版本号。时间和布局断言仍针对真实页面执行。仅挑选已审查、已脱敏的图片作为正式证据，单独提交。

### 可选的 Go 端到端验证

[go.mod](apps/api-go/go.mod) 指定最低工具链。以下命令自动重建 Web，再由 [Makefile](apps/api-go/Makefile) 复制静态资源、读入根清单版本并编译二进制。

```bash
pnpm --filter web e2e:go
```

`--go` 默认使用 Node 驱动浏览器。要覆盖 Go 浏览器场景，可以单独运行上述命令，或直接使用 `--go-only`。正式镜像使用 [Go Dockerfile](deploy/Dockerfile.go)，切换及回滚见[部署指南](docs/DEPLOYMENT.md#升级与回滚)。

## 约定

- 界面文案使用简体中文，代码与注释使用英文。文档用 UTF-8 无 BOM。
- 提交信息使用 `<type>(<scope>): <description>`，例如 `docs(api): 补充异步状态查询示例`。
- 实例地址使用 `example.com` 或本机地址。不要提交凭据、个人环境配置、日志中的令牌或真实触发地址。

## 文档修改

先确定读者和要完成的任务，优先更新现有章节。安装入口放在 [README](README.md)，部署和回滚写在[部署指南](docs/DEPLOYMENT.md)，开发命令由本页维护。接口先改 [OpenAPI](docs/openapi.yaml)，再同步[调用说明](docs/API.md)与[示例](docs/api-examples/README.md)。同一规则只在一处展开，其他位置链接到对应章节。

操作步骤写明适用版本、执行目录、前提和成功标志。涉及已有数据时补充失败处理和回退条件。提交前检查相对链接与标题锚点，确保公开仓库中的读者可以访问所引资料。报告验证结果时注明实际后端、执行范围、未执行项和原因，分别说明模拟投递与真实接收。

## Pull Request

1. 从 `main` 切出分支。
2. 完成改动并通过 `pnpm run verify`。
3. 按[文档修改](#文档修改)同步相关说明。
4. 填写 PR 模板，说明动机与验证方式。

## 报告问题

- 功能缺陷 / 需求：使用 Issue 模板。
- 安全漏洞：请走 [SECURITY.md](SECURITY.md) 的私密报告渠道，不要公开 Issue。
