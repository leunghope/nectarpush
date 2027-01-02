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

GitHub [日常 CI](.github/workflows/ci.yml) 在 PR 以及 `main`、`ci/go-candidate-*` 的推送上运行一个 `Basic validation` 任务。同一分支或 PR 有新运行时取消旧运行。任务按锁文件安装依赖，检查共享类型，执行 Web 类型检查、单测和构建，再构建嵌入本轮 Web 资源的 Go 二进制，最后执行默认 SQLite 环境的 Go 测试和 `go vet`。各步骤只执行一次。Go 测试设置 `NP_FULL_VERIFY=1`，缺少内嵌资源时直接失败。

基础 CI 通过只证明上述检查成功。三轮重建、Playwright、真实数据库与 TLS、镜像演练和静态审计由维护者按下表手动执行。镜像发行工作流仍单独构建并验证双架构镜像。

先按最高影响选择验证，合并各类改动所需的独立检查。日常开发只声明本轮已验证的范围。正式阶段验收和高风险改动保留完整门禁及相关专项。发行前按改动风险补做专项验证。输入、环境和覆盖相同且项目允许时，直接采用同轮门禁已提供的证据，无需重复运行其子检查。

| 场景 | 验证范围 |
|---|---|
| L0 文案、注释或局部文档 | 查受影响内容、链接和差异。可见界面改动仍查浏览器。 |
| L1 局部逻辑、组件或样式 | Go 在 `apps/api-go` 下针对受影响包执行测试，按需加集成测试和静态检查。Web 按需执行 `pnpm --filter web typecheck`、相关单测和交互回归。界面改动实测主要操作、错误反馈及不同屏幕。 |
| L2 跨模块或接口变化 | 验证受影响模块的构建、单测、集成及相关 Playwright 场景。跨前后端逻辑可用 `pnpm test`。接口还须检查共享类型、Go 生成物、HTTP 契约与独立回放。 |
| L3 权限、安全、数据完整性、关键兼容性，或正式验收 | 运行 `bash scripts/verify.sh`，保留默认三轮重建和三轮浏览器验证。再按影响补齐独立回放、真实库、TLS、备份恢复或容器实测。默认数据库为 SQLite。 |

涉及多项时，先按上表确定范围，再从下表选入口。全量门禁的 Go 与 Web 常规测试已覆盖根测试对应部分，额外环境和独立集成场景仍需单独验证。`--no-e2e` 或调试单轮不计完整通过。

在 Git 工作区根目录执行。全量检查需要 Git、Bash、Node.js 22、pnpm、Go、Make、sqlc（仅生成检查）、golangci-lint、Python 3、curl、jq、sqlite3、lsof、`sha256sum` 或 `shasum` 和 Chromium。

| 目的 | 命令 | 内容 |
| --- | --- | --- |
| CI 与公开快照审计 | `python3 -B deploy/test_ci_workflow.py --audit`、`python3 -B deploy/test_ci_workflow.py`、`python3 -B deploy/test_public_snapshot.py` | 工作流结构与语义、负例、过滤后的公开副本及其文档和契约检查 |
| 发行回归 | `python3 -B -m unittest discover -s deploy -p 'test_release_*.py'` | 离线核对资格、采集、工作流与恢复逻辑 |
| 全量门禁 | `bash scripts/verify.sh` | 共享类型检查、Web 类型/构建/单测、Go 生成检查、构建并嵌入 Web、build/vet/test/lint、Playwright；任一步失败非零；可加 `--no-e2e`、`--install` |
| 兼容入口 | `bash scripts/verify.sh --go` / `--go-only` | 均执行同一 Go 单后端流程，不会启动 Node API |
| 根测试 | `pnpm test` | Go 原生测试与 Web 单测；真实库测试需显式设置数据库 URL |
| Web 浏览器测试 | `pnpm --filter web e2e` | 重建 Web 与 Go 后，默认 SQLite 临时库启动唯一 Go 后端 |
| 三库浏览器 | 见 [数据库支持](docs/DATABASE.md#7-三库真实库验证与-tls权限夹具) | 使用 `NP_E2E_DATABASE_URL`、`NP_E2E_CONFIRM_TEST_DATABASE=1`、`NP_E2E_EXPECT_ENGINE` 指向独立新建测试库（库名含 `e2e` 或 `test`），核对引擎与实际写入；三项全未定义时默认 SQLite |
| 独立 HTTP 回放 | `bash scripts/go-parity-all.sh --replay` | 固定 20 组 406 条已审核基准，只启动 Go，不使用 Node 后端生成或比对结果 |
| 目录/卷恢复 | `python3 -B deploy/test_restore.py`、`python3 -B deploy/test_compose.py` | 合成 SQLite 恢复与 Compose 配置安全检查；Docker 真实演练见部署指南 |

### 公开发行准备

公开发行使用经过过滤的候选内容，完整开发历史留在私有仓库。候选生成与审核、Git 提交和推送、Git 标签、GHCR 镜像推送、GitHub Release 是分别授权的步骤。不得将私有历史直接推送到公开仓库，也不得移动已有版本标签。

发行前核对公开提交、标签、同一提交的基础 CI、两个架构镜像摘要及运行契约。标签推送只运行镜像验证，手动触发工作流并选择发布镜像才会写 GHCR。提升 `latest` 需要另行显式选择，必须先确认当前版本是稳定版且 GHCR 写入权限由同一发行流程独占。工作流的并发锁无法约束其他写入者，检查与写入之间仍存在竞争窗口。

Release 文案可通过 `python3 -B scripts/release_notes.py 0.5.0` 预览。正式创建 GitHub Release 前须单独获得授权，核对远端标签已存在且指向已验证提交、固定版本镜像及双架构清单已确认、Release 不存在且文案已审阅。GitHub CLI 的 `gh release create --verify-tag` 可防止缺失标签时隐式创建标签。GHCR 与 Release 并非原子操作，任一步失败须保留证据并先核对远端实际状态，不重打标签或盲目重试。

发行必须通过 PR 合并到受保护的默认分支。合并前要求分支跟上最新基线、解决所有讨论、全部必需检查通过。管理员同样受保护，禁止强推、删除和绕过 PR。发行采集器核对目标提交对应的已合并 PR、默认分支最新提交及其 `push` 事件的 CI，按运行轮次、检查套件和 GitHub Actions 应用身份逐项核对[必需检查](deploy/release_gate.py)。分支保护须将 `Basic validation` 绑定到 GitHub Actions。PR 检查和候选分支检查不能代替合并后的 CI。

- 单人维护仅适用于 `leunghope/nectarpush` 的 `main`。保留强制 PR，必需审批人数为 0。采集器核对仓库与个人所有者的固定 ID，并在采集前后遍历协作者，确认只有所有者具备写权限。转移、复刻、新增写权限主体或权限证据不全都会阻止单人发行。
- 多人维护要求至少一人审批，且新提交须使旧审批失效。增加写权限成员前先恢复这两项保护。当前规则和合并记录无法证明合入时的历史保护设置。仍须单独核查规则集、旧标签工作流、包的写入者及外部操作。

本仓库合并后，先等待 `main` 推送触发的 `Basic validation` 通过，再在 `main` 手动选择 `Publish image` 的 `validate`。此时只读核对分支、PR、检查来源以及标签、Release 和 GHCR 库存，要求目标版本标签尚未创建，同时执行双架构镜像验证。通过后为同一提交创建版本标签，等待标签镜像验证通过。最后在该标签上手动选择 `publish-image`，此时必须已有指向该提交的标签。推送前和发布双架构清单前分别复核发行资格。

GitHub 的[分支保护详情接口](https://docs.github.com/en/rest/branches/branch-protection#get-branch-protection)要求 `Administration: read`。由仓库管理员将仅限本仓库的短期细粒度只读令牌配置为 Actions 密钥 `NP_BRANCH_PROTECTION_TOKEN`。仅手动验证主分支、发布预检和清单发布前的核对步骤使用它查询保护详情及单人模式的协作者。个人仓库的 REST 响应可能省略整个审批绕过名单，此时用同一只读凭据通过 GraphQL 复核仓库、默认分支、提交和保护规则，要求绕过人数为零、记录为空且无下一页。其余请求使用工作流令牌，查询 PR 和检查记录只需相应的读权限。任一检查缺少证据、查询失败或出现绕过主体均拒绝发布。

GitHub Actions 具有 `Contents: read` 时，仓库接口仍可能返回用户角色 `permissions.pull=false`。仅本项目原始公开仓库的手动发行流程可在此情况下继续核验。采集器核对仓库 ID、工作流路径、引用及工作流提交，并在采集前后用工作流令牌读取指定提交，要求提交 SHA 和 Git 树 SHA 都与检出版本一致。其他调用仍拒绝 `pull=false`。字段类型异常会阻止发布。若整个 `permissions` 缺失，仅原始公开仓库可用相同的双次读取证明访问权限。双架构镜像验证也独立检查实际提交和树，该检查不判定发行资格。

发行部分成功时，先停止所有写入并保留原始运行记录，确认独占写入协调持续有效。逐项核对目标 Git 标签解引用后的提交、固定版本及次版本镜像标签、可选 latest、多架构清单及各架构 digest、Release 是否存在和内容摘要。只有已存在内容与事先审核的目标完全一致，且快照完整时才可商议继续缺失步骤。冲突、缺项或权限不明时停止，禁止移动或删除已有标签、覆盖固定版本镜像及盲目重试。跨系统写入并非原子操作，恢复步骤和剩余外部竞争须分别评估及授权。

`deploy/release_recovery.py` 是对可信完整快照的离线比较组件，输出不能证明数据来源或独占状态，也不会自行采集远端数据、执行恢复或授予操作权限。该模块的合成测试覆盖状态一致、部分成功、冲突和不完整输入，不能替代真实 GitHub/GHCR 对账。

### 临时资源生命周期

`bash scripts/verify.sh`、Web E2E、HTTP 回放、TLS 夹具、镜像入口和卷演练自动登记。这些入口已执行审计和登记，核对本轮记录、证据及清理状态，异常时展开排查。只读定位、普通文件编辑和不分配临时资源的轻量检查无需专门申请 Run ID。单独执行的构建仍是开发者的交付产物。临时任务需要多步共用服务时，在仓库根目录启动一个受管命令，所有步骤只使用该命令分配的目录、数据库和端口。

```bash
python3 -B scripts/lifecycle.py audit
python3 -B scripts/lifecycle.py run --timeout 600 -- pnpm test
python3 -B deploy/test_lifecycle.py
```

- Linux 或 macOS 需要 Python 3.9+、`ps` 和 `lsof`。显式设置 `NP_ENVIRONMENT=local|test|ci|staging`，默认 local。只在隔离主机使用，生产和未知环境拒绝变更。环境变量不能替代主机权限隔离。
- 每次分配 24 位随机十六进制 Run ID。`NP_RUN_WORK` 是当前 UID 在系统临时目录下的独占目录，包含 TMPDIR、测试库、套接字、私钥和登录态。`NP_RUN_EVIDENCE` 与其分离。默认登记目录为 `~/.local/state/nectarpush/<Run ID>/`，可用 `NP_LIFECYCLE_HOME` 指定本机私有持久目录，同一主机和账号的恢复命令须使用相同配置。保持 0700，禁止跨主机共享，构建托管目录须与仓库同卷。
- `run.json` 保存用途、环境、时间、退出结果和资源状态。证据先写入独立目录，再请求正常退出并检查端口和打开文件。成功后的回收失败返回 73，任务本已失败时保留原码。超时为 124，INT 为 130，TERM 为 143。任何 `blocked`、`pending`、缺失报告或未核实状态都阻止交付。
- `verify` 与 fresh E2E 对同一工作区加锁，暂存并恢复原有三处构建产物。中途不得手动改动这些路径。仅显式请求的调试副本、独立输出文件和证据按留存策略管理。环境文件指定到任务目录之外时，由调用方负责核销，禁止把它们上传为证据。
- `audit` 只读，运行前自动执行。活跃任务不得接管。丢失会话、强制终止或重启后，使用同一用户和状态目录先审计，在原工作区核对 ID、进程、挂载、监听和容器归属，再单独恢复。第一次调用只预览，第二次调用会实际释放该任务的白名单资源。

```bash
python3 -B scripts/lifecycle.py recover --id "$RUN_ID" --dry-run
python3 -B scripts/lifecycle.py recover --id "$RUN_ID" --apply
python3 -B scripts/lifecycle.py audit
```

CI 跨步骤租约为 3 小时，正常结束由原作业立即收尾。持久 Runner 在主机计划任务中以相同账号每 15 分钟及开机后执行 `audit`，将非零退出交给值班告警。排查清单见[部署隔离与留存](docs/DEPLOYMENT.md#临时资源与留存)。定时任务和告警接入需在目标主机另行配置。只接受人工核对后的单个 ID，不按前缀、进程名、年龄或目录通配符执行回收。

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

先按 [README](README.md) 列出的入口找到权威页。现行文档描述 Go 单后端与三库实际状态；历史审计和旧验收证据保留历史语境，不整段重写。区分已实现、已测试、已安装验证、用户验收与发布。私有部署地址、生产路径和密钥不写入公开文档。局部改动只检查涉及的内容、链接和职责。涉及文档结构、公共入口、发布契约、检查工具或正式阶段验收时运行 `python3 -B deploy/check_docs_gate.py` 检查公开文档契约（完整仓库同时运行内部文档核对；公开快照只运行公开契约）和链接；该脚本退出码非零即检查失败。
