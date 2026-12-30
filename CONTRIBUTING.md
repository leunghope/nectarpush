# 贡献指南

NectarPush 以 Go 为唯一后端。`apps/api-go` 负责 API、SSE/WebSocket、SQLite/MySQL/PostgreSQL 与迁移；`apps/web` 使用 React、Vite、TypeScript 和 Playwright；`packages/shared` 保存由 [OpenAPI](docs/openapi.yaml) 生成的共享类型。Node.js 只用于前端和契约工具链，不再有 NestJS/Prisma 后端。

## 本地运行 Go

使用 Node.js 22 和 `package.json` 指定的 pnpm 10.30.3，准备 Go 1.27（版本以 [go.mod](apps/api-go/go.mod) 为准）、Make 和 golangci-lint。保留 `pnpm-lock.yaml`，不要混用 npm/yarn。开发数据库使用 SQLite 或独立测试 MySQL/PostgreSQL；密钥由本机凭据管理或当前终端临时注入，不要复用生产值或提交 `.env`。

```bash
pnpm install --frozen-lockfile
export DATABASE_URL="file:./dev.db"          # 其他引擎与 TLS 示例见 docs/DATABASE.md
export SESSION_SECRET="development-session-secret-change-me"
export ENCRYPTION_KEY="development-encryption-key-change-me"
pnpm api
```

`pnpm api` 先构建 Web，再用 [Go Dockerfile](deploy/Dockerfile.go) 同源构建流程编译 `apps/api-go/bin/np` 并启动；默认监听 3000。`pnpm --filter web dev` 启动 Vite 5173。接口契约只维护 [docs/openapi.yaml](docs/openapi.yaml)，前端类型通过 `pnpm --filter @nectarpush/shared gen:check` 核对；契约变更同时更新实现、Go 测试和 [API 指南](docs/API.md)。

### 数据库与迁移

- 默认 SQLite；MySQL/PostgreSQL 通过 `DATABASE_URL` 选择，格式与 TLS 规则见 [数据库支持](docs/DATABASE.md)。
- 修改 SQLite 结构时只新增 Go 内嵌迁移，不修改已发布的 [SQLite 迁移](apps/api-go/internal/db/migrations/)；必须保留 `_prisma_migrations` 历史账本兼容。MySQL/PostgreSQL 使用独立目录和 `_nectarpush_migrations`，同步维护对应 `queries_*` 与 sqlc 生成物。
- 迁移前后核对 schema drift：`make -C apps/api-go gen-check`。生成器为项目固定版本，不手改生成 SQL 包。
- 远端运行账号只授予 DML；迁移使用独立管理账号。生产 TLS 默认 `verify-full`/证书校验，禁止关闭证书检查修复连接。

## 选择修改入口

| 任务 | 实现或权威来源 | 主要验证 |
| --- | --- | --- |
| 修改接口、参数或错误 | [OpenAPI](docs/openapi.yaml)、[Go HTTP 层](apps/api-go/internal/http/)、[共享类型](packages/shared/) | `make -C apps/api-go gen-check`、Go handler 测试、独立 HTTP 回放 |
| 修改消息与投递 | [Go 消息](apps/api-go/internal/modules/messages/)、[投递](apps/api-go/internal/modules/push/) | Go 单元/集成测试、Playwright 消息/群组/异步场景 |
| 修改通道 | [类型元数据](apps/api-go/internal/channels/)、[Web 表单](apps/web/src/pages/channels/) | Go 通道测试、[表单 E2E](apps/web/e2e/08-j8-channel-forms.spec.ts) |
| 修改认证、会话、OAuth | [HTTP/auth](apps/api-go/internal/http/)、[模块](apps/api-go/internal/modules/) | Go 安全/会话/代理/限流测试与 E2E |
| 修改数据结构 | [DB 层](apps/api-go/internal/db/)、三种迁移目录与 [sqlc 配置](apps/api-go/sqlc.yaml) | 三库真实集成、漂移/损坏/恢复测试、SQLite 历史兼容测试 |
| 修改 Web 或实时 | [apps/web](apps/web/)、[Go 实时](apps/api-go/internal/realtime/) | `pnpm --filter web typecheck`、Playwright、WebSocket/SSE 测试 |

## 构建和验证

在 Git 工作区根目录执行。全量检查需要 Git、Bash、Node.js 22、pnpm、Go、Make、sqlc（仅生成检查）、golangci-lint、Python 3、curl、jq、sqlite3、lsof、`sha256sum` 或 `shasum` 和 Chromium。

| 目的 | 命令 | 内容 |
| --- | --- | --- |
| 全量门禁 | `bash scripts/verify.sh` | 共享类型检查、Web 类型/构建/单测、Go 生成检查、构建并嵌入 Web、build/vet/test/lint、Playwright；任一步失败非零；可加 `--no-e2e`、`--install` |
| 兼容入口 | `bash scripts/verify.sh --go` / `--go-only` | 均执行同一 Go 单后端流程，不会启动 Node API |
| 根测试 | `pnpm test` | Go 原生测试与 Web 单测；真实库测试需显式设置数据库 URL |
| Web 浏览器测试 | `pnpm --filter web e2e` | 重建 Web 与 Go 后，默认 SQLite 临时库启动唯一 Go 后端 |
| 三库浏览器 | 见 [数据库支持](docs/DATABASE.md#7-三库真实库验证与-tls权限夹具) | 使用 `NP_E2E_DATABASE_URL`、`NP_E2E_CONFIRM_TEST_DATABASE=1`、`NP_E2E_EXPECT_ENGINE` 指向独立新建测试库（库名含 `e2e` 或 `test`），核对引擎与实际写入；三项全未定义时默认 SQLite |
| 独立 HTTP 回放 | `bash scripts/go-parity-all.sh --replay` | 固定 20 组 406 条已审核基准，只启动 Go，不使用 Node 后端生成或比对结果 |
| 目录/卷恢复 | `python3 -B deploy/test_restore.py`、`python3 -B deploy/test_compose.py` | 合成 SQLite 恢复与 Compose 配置安全检查；Docker 真实演练见部署指南 |

### Go 独立验证

不检出 `apps/api` 也能构建：Go 内嵌 Web 资源、SQLite/MySQL/PostgreSQL 查询与迁移。`make -C apps/api-go gen-check` 检查 sqlc/oapi-codegen 生成物；`make -C apps/api-go lint` 为硬失败。`go test -count=1 ./...` 默认只跑 SQLite 原生测试；真实库与运行账号测试必须设置八个独立测试库地址并请求不跳过：

```bash
export NP_REQUIRE_DB_INTEGRATION=1
export NP_INTEGRATION_MYSQL_URL='mysql://migrator@127.0.0.1:3306/np_int?tls=false'
export NP_INTEGRATION_POSTGRES_URL='postgres://migrator@127.0.0.1:5432/np_int?sslmode=disable'
export NP_TEST_MYSQL_URL='mysql://migrator@127.0.0.1:3306/np_backup?tls=false'
export NP_TEST_POSTGRES_URL='postgres://migrator@127.0.0.1:5432/np_backup?sslmode=disable'
export NP_RUNTIME_MYSQL_URL='mysql://app@127.0.0.1:3306/np_runtime?tls=false'
export NP_RUNTIME_MYSQL_EMPTY_URL='mysql://migrator@127.0.0.1:3306/np_runtime_empty?tls=false'
export NP_RUNTIME_POSTGRES_URL='postgres://app@127.0.0.1:5432/np_runtime?sslmode=disable'
export NP_RUNTIME_POSTGRES_EMPTY_URL='postgres://migrator@127.0.0.1:5432/np_runtime_empty?sslmode=disable'
(cd apps/api-go && go test -count=1 -v ./...)
```

八个变量必须指向独立的一次性测试库，不能共用或指向生产库。方言语义测试与备份恢复测试会重置数据，`NP_INTEGRATION_*` 与 `NP_TEST_*` 不得混用；`NP_RUNTIME_*` 供运行账号最小权限（仅 DML）测试，带 `EMPTY` 的空库地址用于建库/迁移对照。统一门禁 `NP_VERIFY_REAL_DB=1 bash scripts/verify.sh` 使用同一组八个真实库变量；TLS 夹具另用八个 TLS 变量，按[数据库支持](docs/DATABASE.md#7-三库真实库验证与-tls权限夹具)和 `scripts/test-db-tls.sh` 准备客户端 CA 与对照失败地址。跳过不会被计为通过。

### HTTP 兼容基准

`scripts/go-http-parity.sh` 只执行 replay，从 `scripts/go-parity/node.sha256` 读取历史固定摘要；`scripts/go-parity/cases/` 含 20 组用例。基准是已审核的固定行为样本，不能用待测 Go 结果重新生成自证，也不启动 Node 后端。缺少用例、摘要不符或响应差异必须失败；Node.js 仅用于独立通道模拟夹具。更新基准需要单独的维护审查，不得作为修复测试失败的捷径。

## 文档修改

先按 [README](README.md) 列出的入口找到权威页。现行文档描述 Go 单后端与三库实际状态；历史审计和旧验收证据保留历史语境，不整段重写。区分已实现、已测试、已安装验证、用户验收与发布。私有部署地址、生产路径和密钥不写入公开文档。修改后运行 `python3 -B deploy/check_docs_gate.py` 检查公开文档契约（完整仓库同时运行内部文档核对；公开快照只运行公开契约）和链接；该脚本退出码非零即检查失败。
