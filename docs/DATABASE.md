# 数据库支持与运维指南

适用范围：NectarPush Go 单后端（v0.3.0 及后续整改代码）。SQLite 仍是默认数据库；可显式选择 MySQL 或 PostgreSQL。Node/NestJS 后端及其 Prisma 依赖已于 2026-12-29 按授权移除，不再作为数据库兼容或部署选项。

> 状态说明（2026-12-30 最终树定稿，第二轮整改）：Go 单后端与三库代码已实现。本机隔离环境已实测 SQLite、MySQL 8.4.2、PostgreSQL 17.12 的连接、TLS 证书矩阵、运行账号最小权限、迁移中断/恢复、备份恢复与真实库门禁；TLS 与权限测试由 `scripts/test-db-tls.sh` 在本机自建实例完成。另在远端隔离 Linux 测试主机（amd64、Debian 13、2 vCPU/6 GiB）上完成最终交付树 Go 镜像 `8f75e6302980…`（非 root `10001:10001`、只读根）的默认入口、镜像冒烟、SQLite 命名卷备份/恢复演练、真实 Compose 启动/重启/停启/`down`+`up` 持久化（live Compose 42/42、0 skipped）、ENV-03 启动失败/恢复 7/7，以及**容器化 MySQL 8.4.13 / PostgreSQL 17.12 应用冒烟**（460/460 探针断言，DML-only 运行账号、迁移账号分离；隔离桥接明文 + 显式 `NP_ALLOW_INSECURE_DB=1`，**未验 TLS**）。最终树完整 `verify.sh`（默认 SQLite 17/17、真实三库 23/23、`--go` 16/16）已在内部隔离验证中复跑通过，证据保留在内部第二轮最终验证记录（不随公开仓库发布）。**尚未验证**：arm64 镜像、真实 GitHub Actions 工作流运行、容器内 TLS 与备份/`migrate-data`、远端生产库与生产部署。本文区分「已实现 / 已本机实测 / 远端隔离环境实测 / 待环境验证」，未执行项目不视为通过；第二轮远端实测证据保存在内部验证记录（不随公开仓库发布）。

## 1. 配置来源：DATABASE_URL 是运行时唯一来源

- 进程运行配置只读 `DATABASE_URL`；CLI 运维命令（`np migrate/backup/restore/migrate-data`）另可用显式 `--db/--from/--to` 覆盖，优先级为显式参数（非空）> `DATABASE_URL`；**不存在** 默认 SQLite 路径或按文件存在性自动猜测的回退。
- API 进程（`apps/api-go/cmd/np/main.go`）行为：
  - `DATABASE_URL` 未设置或显式为**空字符串**：保留文档化的「无数据库模式」，跳过迁移与 root 种子；`/api/health` 的 `database=degraded`。这只适合无数据库调试，**不是数据库验证通过**，生产必须显式配置。
  - `DATABASE_URL` 已设置但**仅为空白**、协议未知、PostgreSQL 键值风格（如 `host=... dbname=...`）或畸形远端 URL：在打开/创建任何本地 SQLite 文件之前按配置错误拒绝并退出（`exit 2`），不回落默认 SQLite，不打印 URL/凭据；本地 SQLite 写权限预检失败退出 `exit 1`。
- CLI 行为（`cmd/np/safe.go` 统一解析）：未设置、显式空、空白、未知协议、PG 键值风格、畸形远端均在连接/预检前拒绝（退出码 2），不回落到默认 SQLite 或别的库；`--db ""` 不会被当作未提供。位置参数或 flag 值不进入错误输出（防凭据泄露）。
- 支持形式：SQLite 路径或 `file:` URL（`file:/data/nectarpush.db`、`file:/srv/np/nectarpush.db?mode=rwc` 等），`mysql://user:pass@host:3306/db?...`，`postgres://` / `postgresql://`。远端连接拒绝 query 覆盖 `host/hostaddr/port/dbname/database/user/password/passfile/service/options`，也不继承 `PGHOST` 等 `PG*` 环境变量。

## 2. 引擎、驱动与账本

| 引擎 | Go 驱动 | 迁移账本 | 内嵌迁移目录 |
| --- | --- | --- | --- |
| SQLite（默认） | `modernc.org/sqlite v1.63.0` | `_prisma_migrations`（与历史 Node/Prisma 账本兼容，`TestResumePrismaLedger` 覆盖） | `apps/api-go/internal/db/migrations/`（三份历史 SQL 原件逐字节保留） |
| MySQL | `github.com/go-sql-driver/mysql v1.9.3` | `_nectarpush_migrations` | `apps/api-go/internal/db/migrations_mysql/` |
| PostgreSQL | `github.com/jackc/pgx/v5 v5.7.6` | `_nectarpush_migrations` | `apps/api-go/internal/db/migrations_postgres/` |

- 应用默认表为 8 张：`User`、`Channel`、`Option`、`Webhook`、`EmailCode`、`OAuthBinding`、`Message`、`MessageDelivery`。便携备份只含这 8 张表；目标 schema 始终由内嵌迁移建立，**不在引擎之间复制迁移账本**。
- Node 时期的三份 Prisma SQL 原件已删除，仅保留 Git 基线（`cc8ad10`）对象与 SHA-256 校验；现行以 Go 内嵌副本 + 固定哈希测试（`TestRound2NodeInteropEmbeddedMigrationsMatchBaseline`、`TestMigrateEmbeddedFileChecksums`）保证未被篡改。业务 8 表结构/旧账本可恢复性由固定样本与 `TestResumePrismaLedger` 覆盖。

## 3. 连接、TLS 与权限边界

- **MySQL**：规范 DSN 始终设 `allowFallbackToPlaintext=false`（go-sql-driver v1.9.3 字段 `AllowFallbackToPlaintext`；不存在 `fallbackToPlaintext` 键）。`tls=true`（系统根证书或已注册 CA）时重解析并断言 host/port/db/user/password 一致、`MultiStatements=false`、`ParseTime=false`、`AllowCleartextPasswords=false`、`AllowAllFiles=false`、`TLS.InsecureSkipVerify=false`、`TLS.ServerName=host`、`RootCAs` 存在。`tls=false` 只允许回环地址或显式 `NP_ALLOW_INSECURE_DB=1`；`tls=preferred`、`tls=skip-verify` 及用户提供的 fallback/DDL/cleartext 参数一律拒绝。
- **PostgreSQL**：由解析后的身份重建 URL 并用 `pgx.ParseConfig` 复核 host/port/db/user/password/timeout；TLS 只允许 `sslmode=verify-full`（不跳过校验、`ServerName=host`、无 Fallbacks）。`sslmode=disable` 只允许回环地址或 `NP_ALLOW_INSECURE_DB=1`；`require`/`prefer`/`verify-ca`、重复或混合 `sslmode`、query 覆盖参数全部拒绝。
- 远端连接默认要求证书与主机名校验，明文只允许显式测试隔离。CA 按内容寻址注册：同内容重复注册幂等，同 key 不同内容报冲突而非覆盖。
- 运行账号**不得授予 DDL**：迁移使用管理员/迁移账号，应用运行使用仅 DML 的账号。B1 本轮在本机真实实例上验证：MySQL 运行账号 `GRANT USAGE ON *.*`、ready 库 `SELECT/INSERT/UPDATE/DELETE`、空库 `SELECT`；PostgreSQL 账号 `dbCreate=false schemaCreate=false owner=false`、schema `USAGE` + ready 表 DML。两库对 `CREATE/ALTER/DROP TABLE`、MySQL `CREATE DATABASE`、PG `CREATE SCHEMA` 均返回安全错误 `mysql ddl: permission denied` / `postgres ddl: permission denied`；空库上以运行账号执行迁移分别报 `mysql migrations: permission denied` / `postgres migrations: permission denied`，未遗留表。
- 诊断输出只给「引擎 + 阶段 + 类别」的安全错误；不包含 URL、用户名、口令、证书路径。原始驱动错误可含登录角色/库名（如 `failed to connect to user=... database=...`），但安全错误与测试断言均不含口令或凭据。
- seed 首启仍创建 `root/123456` 并强制改密；日志只写「默认初始密码不写入日志，首登强制改密」，不再输出口令明文。

## 4. 迁移（`np migrate`）

```bash
cd apps/api-go && make build
./bin/np migrate --check   --db "$DATABASE_URL"   # 只读检查（账本不存在时创建账本表），输出一行 applied N, pending M
./bin/np migrate --apply   --db "$DATABASE_URL"   # 持迁移锁应用；成功输出最终 applied N, pending M
./bin/np migrate --recover <name> --db "$DATABASE_URL"
```

- 三库统一入口；`--db` 省略时用 `DATABASE_URL`。输出协议：`--check` 与 `--apply` 各打印一行 `applied N, pending M`。退出码：`0` 成功，`1` 运行时/数据失败，`2` 参数/配置错误或安全预检拒绝。
- **拒绝而非忽略**：已记录但未知的迁移版本（含已完成）、checksum/内容漂移、未完成（unfinished）记录都会使 `--check`/`--apply` 非零退出且不改库；`--check` 也不得把损坏历史报成健康。空库/新库可直接自跑迁移，测试不依赖 CI 预迁移。
- 迁移锁：SQLite 文件锁、MySQL/PG 数据库级互斥；`--apply` 在拿锁后才检查状态，避免空远端库上并发检查竞态建账本表。
- **中断与恢复**：
  - 测试覆盖真实进程 `SIGKILL`（SQLite 与至少一个远端库）：旧数据与账本保持一致，重启 `--check`/`--apply` 正确识别；SQLite/PG 的失败事务回滚真实。
  - PostgreSQL 单迁移在事务内执行，失败不留下部分改库。
  - **MySQL DDL 非事务、会部分生效**：迁移失败时账本保留 unfinished 记录与 `logs/applied_steps_count`，不会谎报 `rolled_back`；此时 `--check`/`--apply` 拒绝继续。
  - `np migrate --recover <name>` 只是把已核对过部分 DDL 的 unfinished 记录标为可重试，**不执行任何 DDL、也不回滚已生效的 DDL**。操作步骤：① 人工核对该迁移在目标 MySQL 上已生效/未生效的表结构；② 手工补齐或回退残留 DDL；③ 执行 `--recover <name>`（成功输出 `interrupted migration marked recoverable; review partial DDL, then re-run np migrate --apply`）；④ 再 `--apply`。缺失 name、对应记录不是 unfinished、未知迁移、状态不匹配均安全报错并非零退出；`--recover` 与 `--check/--apply` 互斥。
- 首次启动 API 会进程内自动 `ApplyMigrations` 并执行 root 种子；迁移/种子失败拒绝启动，不带未迁移 schema 提供 HTTP。

## 5. 便携逻辑备份/恢复（`np backup` / `np restore` / `np migrate-data`）

CLI 是跨三库的可移植运维入口，归档只包含 8 张业务表。语法以 `cmd/np/backup.go` 与 `cmd/np/migrate.go` 注释为准：

> 示例前置：`np backup` 的源库必须先启动一次 API 完成 root 种子（或写入至少一条业务数据）；八表业务行合计 0 行会被严格备份契约拒绝（三库一致，见下），与锁/权限/在线备份无关。

```bash
./bin/np backup   --db "$DATABASE_URL" --out /srv/backups/np-$(date +%Y%m%d%H%M%S).jsonl.gz
./bin/np restore  --db "$TARGET_DATABASE_URL" --in /srv/backups/np-....jsonl.gz
./bin/np restore  --db "$TARGET_DATABASE_URL" --in /srv/backups/np-....jsonl.gz --reset
./bin/np migrate-data --from "$SOURCE_URL" --to "$TARGET_URL" [--reset]
```

- **CLI 退出码**（`migrate`/`backup`/`restore`/`migrate-data` 统一）：`0` 成功；`1` 运行/数据/导入失败（导出、备份校验、`ApplyMigrations`、导入 `not_committed`、`migrate --apply/--check` 错误）；`2` 配置/用法/安全拒绝（空或坏 URL、多余位置参数、SQLite 源缺失/非普通文件、同源、非空目标未 `--reset`、v1 未带 `--allow-legacy` 或缺 `--legacy-manifest`、清单不匹配、`--allow-legacy` 与 `--reset` 组合、v1 目标非空等）；`3` 仅导入阶段：已提交但后置步骤失败（`committed_incomplete`），或提交状态未知（`commit_unknown`，目标可能已被替换，须先核实/对账）。
- `np backup --out <file> [--db <url>]` 输出 `backup written` 与 `sha256: <hex>`（stdout 仅这两行，不回显路径）；**输出恒为 gzip 压缩的 v2 JSONL，与文件扩展名无关**（示例用 `.jsonl.gz` 只是约定；`restore` 按内容 magic 自动识别 gzip 或普通 JSONL）。输出文件不覆盖已存在路径：先写 `0600` 且 `O_EXCL` 的 `.partial`，回读 gzip+`Parse` 全量校验后 rename 发布，失败不发布且不保留半成品。归档带 footer 校验、逐表行数、表结构/列契约、末尾 close 校验。`--db` 缺失/空/空白即拒绝，不回落默认 SQLite；源以只读方式打开（`db.OpenSourceReadOnly`），缺失 SQLite 文件不会因备份被创建，返回非零。
- `np restore --in <backup> [--db <url>] [--reset] [--allow-legacy --legacy-manifest <file>]` 先完整解析并校验备份，再打开目标做预检/迁移/导入；无效输入不会创建 SQLite 文件或空库。**目标非空默认拒绝**（退出码 2，文案 `restore: target is not empty; pass --reset to replace application data` / `migrate-data: target is not empty; pass --reset to replace application data`），仅在显式 `--reset` 时允许替换：`--reset` 仅对非空目标、在打开目标后与 `ApplyMigrations` 之前生成**已回读校验的 v2 预恢复快照**（0600、gzip JSONL、行数等于恢复前目标 inventory）：SQLite 位于目标库同目录 `.pre-restore-<UTC 时间 20060102T150405Z>-<12hex>.bak`，远端位于 OS 临时目录 `.pre-restore-<engine>-<stamp>-<hex>.bak`，然后才清空导入；成功时删除快照与 `.partial`；失败时保留并打印 `pre-restore safety snapshot retained: <path>` 与 `to recover, run: np restore --in "<path>" --db "$DATABASE_URL" --reset`。注意：若目标迁移账本未知导致 `ApplyMigrations` 本身失败，快照虽保留，但直接恢复到同一目标仍会被账本拒绝，须先修复账本或恢复到干净库。
- **v1 历史格式（无 footer/校验和）——仅受控导入，且必须有外部可信清单**：不再视为完整备份，默认拒绝（exit 2）。仅当同时满足 `--allow-legacy` + `--legacy-manifest <file>` + 目标为空 + 未携带 `--reset` 时才允许导入；`--legacy-manifest` 指向操作者另行保存/独立记录的可信清单（JSON 对象，字段仅 `format`、`sha256`、`tableRows`）：`format` 固定为 `nectarpush-legacy-manifest-v1`；`sha256` 是完整**未压缩** v1 JSONL 原始字节的 SHA-256（64 位小写十六进制）；`tableRows` 恰好列出 8 张业务表的预期行数（非负整数）。清单自身严格解析：未知字段、重复 JSON 键、缺失/空字段、非法 SHA-256、未知/缺失表、负数或非整数行数、空输入、非法 UTF-8、尾随数据都拒绝（exit 2），诊断不回显路径或内容（读取失败 `legacy manifest file is not readable`、格式失败 `legacy manifest validation failed`、与归档不匹配 `restore: legacy manifest does not match the legacy backup; refusing to import`）。清单与归档的 SHA-256 或任一表行数不匹配（含截断、尾行缺失、改行）时在打开目标前即拒绝（exit 2）；**不要用从待导入归档本身重算出的清单充当可信清单**，那不能提供完整性证据。v1 本身没有内置校验和/footer，完整性依赖该外部清单：缺清单或只给 `--allow-legacy` 被拒绝（`restore: --allow-legacy requires --legacy-manifest <file>`；库层还有 `legacy version 1 backups require a trusted external legacy manifest; allow-legacy alone is not sufficient`）；只给 `--legacy-manifest` 未给 `--allow-legacy` 被拒绝（`restore: --legacy-manifest requires --allow-legacy`）；`--allow-legacy --reset` 被拒绝（`restore: --allow-legacy cannot be combined with --reset`）；v1 目标非空被拒绝（`restore: --allow-legacy requires an empty target; target already contains application data`）；默认拒绝文案为 `restore: legacy (v1) backup refused; pass --allow-legacy with a matching --legacy-manifest <file> to import it only into an empty target without --reset`。缺表、仅表头、半行等仍报 `restore: invalid backup: ...` 且目标不变。不要宣称 v1 导入能自证完整性。`--allow-legacy` 必须与 `--legacy-manifest` 同时使用，因此携带 `--allow-legacy` 但不带清单的 v2 备份同样 exit 2；v2 同时携带两者且清单格式合法时按正常 v2 流程导入，清单不参与 v2 语义比对。v2 截断、footer 后多余数据、重复 JSON 键、行数不符、校验和不符、重复主键、唯一约束冲突、外键闭合/悬空、非法类型（文本列写 bool/number、整数超 2^53）、错误列结构、未知/重复表、表顺序异常全部拒绝；错误列结构在导出源校验阶段也会拒绝发布。
- **导入事务边界**（`internal/dbbackup/import.go`）：SQLite 在单个事务内导入数据并同步 `sqlite_sequence`，失败真实回滚；PostgreSQL 在单个事务内导入数据，并在同一事务内对 8 张表执行 `ALTER SEQUENCE … RESTART WITH <max(id)+1>` 同步序列（不使用会在 ROLLBACK 后残留的 `setval`/`nextval`），失败真实回滚；MySQL 的数据行在事务内，但 `AUTO_INCREMENT` 非事务：事务开始前捕获各表原计数器，失败回滚后尝试恢复原计数器（若恢复失败，错误会注明数据行已回滚但 MySQL AUTO_INCREMENT 计数器未恢复）；提交成功后逐表执行 `ALTER TABLE … AUTO_INCREMENT = <max(id)+1>`，任一表失败返回 `committed_incomplete`（stage 如 `mysql_auto_increment:<table>`）——此时数据行已提交、旧数据已被替换，仅自增计数未对齐，不能假定已回滚。
- **空库/未初始化种子与 `np backup`（2026-12-29 22:51 本机实测；A 确认属契约设计而非缺陷）**：`Export` 明确拒绝 8 张业务表合计 0 行的源（`backup contains no rows`；迁移账本行不算业务行），CLI 归类为通用 `operation failed` 并退出 1，不创建输出、不修改源；SQLite/MySQL/PostgreSQL 一致，`Parse` 同样拒绝零行业务备份。实测：仅执行 `np migrate --apply`（applied 3, pending 0）、从未启动 API 的 SQLite 库 `np backup --db file:/... --out ...` → `backup: sqlite backup export: operation failed`（exit 1）；先启动一次 API（完成 root 与默认数据种子，`/api/health` 返回 `database=ok`）后同一命令成功：`backup written` + `sha256: <hex>`（exit 0）。因此“先完成首启种子再备份”是正常前置；不要把空库备份失败当作权限、锁、磁盘或在线备份问题（与这些无关：源库不变、不产生输出文件或 `.partial`）。若只需复制空 schema 库，请用数据库原生复制或重新执行迁移。`np restore` 实测：空目标成功（0）、同一目标再次不带 `--reset` 被拒（2，`restore: target is not empty; pass --reset to replace application data`）、`--reset` 成功（0）；v2 备份仅带 `--allow-legacy` 无清单被拒（2，`restore: --allow-legacy requires --legacy-manifest <file>`）。
- **状态与对账**：`ImportError` 状态常量为 `not_committed`、`committed`、`committed_incomplete`、`commit_unknown`；成功路径返回 nil（CLI exit 0），不产生 `committed` 错误；失败路径实际出现 `not_committed`（exit 1）、`committed_incomplete`（exit 3；当前仅 MySQL 提交后 AUTO_INCREMENT 步骤失败触发）、`commit_unknown`（exit 3；`Commit` 调用失败或回滚失败）。失败诊断格式：`<cmd>: import failed: state=<state> stage=<stage>; category=<category>`，并附对应提示：`not_committed` → `import did not commit; the transaction was rolled back and old target data was not replaced by the import`；`committed_incomplete` → `import committed but a post-commit step failed; the old target data was replaced; reconcile the reported stage before retrying`；`commit_unknown` → `commit outcome is unknown; do not assume rollback or success; verify the target data before retrying`。对账：`not_committed` 时数据行保持旧数据（MySQL 另核对自增计数是否恢复）；`committed_incomplete` 先按 stage 核对并修正 MySQL AUTO_INCREMENT，可重跑幂等的 `SyncSequences`（库函数，无独立 CLI 子命令），仍无法对齐则用预恢复快照恢复或人工处理；`commit_unknown` 必须人工核对目标数据与源归档，再决定是否重试。`--reset` 失败时按上条提示用保留的预恢复快照恢复。
- `np migrate-data --from <url> --to <url> [--reset]`：`--from`/`--to` 必填且非空；源只读预检要求源库已存在且有业务数据（缺失 SQLite 文件/非普通文件/空源拒绝，且不创建文件）；导出到 `0700` 私有临时目录下 `0600` spool 文件并用 `Parse` 校验，结束后清理；源与目标同源（硬链接/软链接/同文件/别名/默认端口归一化后的同一远端库）在打开目标前拒绝；目标非空默认拒绝，`--reset` 才替换；成功 stdout 打印 `data migration completed`；复用 `np restore` 的导入状态语义与退出码。迁移目标 schema 由内嵌迁移建立，不复制来源账本。

## 6. SQLite 目录/卷的部署备份与恢复（`deploy/`）

适用于宿主机目录或 Docker 命名卷，不做跨引擎搬迁。示例镜像标签 `0.5.0` 对应候选版本，正式发布前镜像可用性待确认：

```bash
# 备份：必须显式指定来源与输出根目录（环境变量 NP_DATA_DIR/NP_BACKUP_ROOT 亦可）
bash deploy/backup.sh -d /srv/nectarpush/data -o /var/backups/nectarpush
# 容器原本在运行时，-c 会先停写、备份后自动启动并等待运行/健康检查
bash deploy/backup.sh -d /srv/nectarpush/data -o /var/backups/nectarpush -c nectarpush
# 命名卷（需 --image 或由 -c 推导）
bash deploy/backup.sh -v nectarpush_data -o /var/backups/nectarpush --image ghcr.io/leunghope/nectarpush:0.5.0

# 恢复：先校验归档，再恢复到已存在的空目录或全新命名卷
bash deploy/restore.sh -d /srv/nectarpush/data /var/backups/nectarpush/nectarpush-....tar.gz
# 目标非空时默认拒绝；确认后用 --replace-existing（--force 为别名）替换，原目录完整保留在 previous/
bash deploy/restore.sh --replace-existing -d /srv/nectarpush/data /var/backups/nectarpush/nectarpush-....tar.gz
# 恢复目录中的指定归档或 latest；命名卷只接受全新卷，拒绝 --replace-existing/--force 与 --container
bash deploy/restore.sh -d /srv/nectarpush/data /var/backups/nectarpush/nectarpush-<归档>.tar.gz
```

- 备份范围与校验：**只归档并校验 SQLite 数据文件**；数据目录只允许预期数据库文件（`nectarpush.db`，按 `DATABASE_URL`/`--expect-name` 确定）、允许的 `-wal`/`-shm`/`-journal` 侧车文件，以及 Go 后端持久迁移锁 `<db>.migrate.lock`（**必须为 0 字节普通文件**，不是数据库，不参与 schema/完整性校验）。非 0 字节、错误文件名（如 `other.db.migrate.lock`）、符号链接或目录形式的 `.migrate.lock` 均拒绝；归档成员白名单与目录规则一致。出现额外/未知文件拒绝备份（不会把密钥或其他文件打进归档）。**备份归档保留 0 字节 `.migrate.lock`，恢复时原样恢复（模式 0600）；`--replace-existing` 的旧数据保留区也包含该锁文件；恢复不会把它当作数据库。** MySQL/PostgreSQL 等远端库请用 §5 的 `np backup` 原生逻辑备份，`backup.sh` 遇到远端 `DATABASE_URL` 直接拒绝。流程：校验数据身份（源目录/卷、数据库文件名、`DATABASE_URL` 与 `--expect-name` 一致；不再根据 `deploy/data` 是否存在猜测）→ 可选停容器 → 在输出同文件系统私有工作区生成稳定快照 → 打包 → 严格校验归档（SQLite 结构/列/迁移账本/8 表业务行数）→ 原子发布；任一步失败不发布半成品、不修改源数据。归档命名 `nectarpush-<时间>-<pid>.tar.gz`，脚本最终打印归档路径、`备份完成：<路径>（<字节> 字节）`与 `sha256：<hex>`（摘要不写入文件，需自行记录/校验）。
- **`deploy/backup.sh` 与 `<db>.migrate.lock`（2026-12-29 22:54 修复复测）**：Go 迁移/API 启动持久创建零字节锁文件 `<db>.migrate.lock`（`internal/db/migrate_lock.go`）。D 22:52 更新 `deploy/check_sqlite.py` 白名单并补测试后，22:54 实测对含该锁文件的数据目录 `bash deploy/backup.sh -d ... -o ...` 退出 0，归档 3961 字节，成员 `./`、`nectarpush.db`、`nectarpush.db.migrate.lock`，并打印 sha256；`deploy/restore.sh` 恢复到空目录退出 0，恢复出 DB（114688 字节，sha256 `1534bd9a97f6edbc8fa9a24a60b99d53bf3e162b1656fbc98d1b368b8da3b001`）与 0 字节锁（模式 `0600`，sha256 `e3b0c442…b7852b855`），与源一致且源目录不变；非 0 字节锁（1 字节）被拒绝：`backup_rc=1`、无归档。22:51 旧版曾以 `数据目录包含意外的额外条目 'nectarpush.db.migrate.lock'` 退出 1；此限制已解除，无需再手工剥离锁文件。`deploy/test_restore.py` 现 72 tests OK（`/tmp/np2-deploy/p0-migrate-lock-full.log`；真实 CLI 日志 `p0-migrate-lock-real-cli.log`、非 0 锁负例 `p0-migrate-lock-nonzero-reject.log`）。`deploy/restore.sh` 实测：空目标 exit 0；非空目标未 `--replace-existing` exit 1（提示改用独立空目录或显式 `--replace-existing`）；`--replace-existing` exit 0。
- 恢复前校验：归档完整解包到私有临时工作区，校验归档成员（拒绝额外/未知文件、重复/缺失、路径异常）与 SQLite 结构/列/账本/8 表业务行数，拒绝缺少归档、伪结构、额外表、未知迁移、损坏/截断归档。目标非空默认拒绝（`错误：恢复目标非空，拒绝覆盖已有数据；请改用独立空目录，或确认后显式使用 --replace-existing（原目录会完整保留为 previous）`）；`--replace-existing`（`--force` 仅别名）要求目标本身是合法 NectarPush 目录，拒绝命名卷模式与 `--container`；恢复先生成 `previous/` 保留原件，再在私有工作区交换，失败自动回滚且原目录不被破坏；成功后打印 JSON 摘要（`mode`、`backup`、`backup_kind`、`database`、`database_sha256`、`database_size`、`files`、`business_rows`、`table_counts`、`migrations`、`schema_version`、`previous_data`、`restored_to`、`workspace`；卷模式还有 `volume`/`runtime_uid`/`runtime_gid`/`image`，不含 `restored_to`/`previous_data`/`workspace`）。命名卷只写入全新卷，绝不覆盖已有卷。
- 退出码：`0` 成功；`1` 校验/恢复/备份失败；`2` 用法错误。脚本依赖本机 `python3`、`tar`、`sha256sum`/`shasum`；`-c`/命名卷模式还需 `docker`（本机无 Docker；`-c` 与命名卷分支已在远端隔离测试主机由 `deploy/test_go_volume.sh` 实测，SQLite 命名卷停机归档→新卷恢复→重启持久化均通过；非 root 运行、恢复卷与源卷校验见第二轮整改验收记录（内部证据，不在公开快照））。
- 恢复不要只看目录是否非空：脚本已对归档内容和目标身份做预检；不要 `rm -rf` 目标数据目录或 `docker volume rm` 做「先清后恢复」（会丢失旧数据且破坏可回滚性）。

## 7. 三库真实库验证与 TLS/权限夹具

- **核心三库门禁**（`NP_VERIFY_REAL_DB=1 bash scripts/verify.sh`）：需要 8 个真实库变量，缺任一即失败并列出缺失项；未设置 `NP_VERIFY_REAL_DB=1` 时真实库步骤不执行（只是跳过，不等于真实库验证通过；SQLite 单测仍运行）：
  `NP_INTEGRATION_MYSQL_URL`、`NP_INTEGRATION_POSTGRES_URL`、`NP_TEST_MYSQL_URL`、`NP_TEST_POSTGRES_URL`、`NP_RUNTIME_MYSQL_URL`、`NP_RUNTIME_MYSQL_EMPTY_URL`、`NP_RUNTIME_POSTGRES_URL`、`NP_RUNTIME_POSTGRES_EMPTY_URL`。
  其中 `NP_INTEGRATION_*` 为迁移/集成测试库，`NP_TEST_*` 为 DB-03 测试库，`NP_RUNTIME_*` 为运行账号（仅 DML）测试库及其空库。变量说明与负例口径见内部验证清单（不在公开快照）；未设置 `NP_VERIFY_REAL_DB=1` 时真实库步骤跳过，不能当作真实库通过。
- **TLS 与最小权限夹具**（B1 新增，无需 Docker）：`bash scripts/test-db-tls.sh` 生成私有 CA、错误 CA 与仅 SAN `IP:127.0.0.1` 的服务证书，在本机回环端口起 MySQL 8.4 TLS/PLAIN 与 PostgreSQL 17 TLS/PLAIN 隔离实例，先用 `mysql`/`psql` CLI 证明 GOOD 可连接且 PLAIN 拒绝 TLS，再跑 Go `TestTLSVerificationIntegration`（8 个 `NP_TLS_*` 变量），全部通过后清理实例。`bash scripts/test-db-tls.sh --runtime` 额外创建低权运行账号、应用管理员迁移并跑 `TestRuntimeLeastPrivilege`（4 个 `NP_RUNTIME_*` 变量）。
  - 首选 `bash scripts/test-db-tls.sh --verify-local`。在临时实例内创建独立集成库、备份库和每轮各自的浏览器空库，执行三轮三引擎门禁并关停全部实例。只在隔离测试机运行。不得与 KEEP 或外部 env-out 组合。
  - `--runtime` 可以独立验证 TLS 和运行账号。默认动态选择回环端口。仅在外层[受管任务](../CONTRIBUTING.md#临时资源生命周期)内使用 `NP_TLS_KEEP=1` 和 `--env-out "$NP_RUN_WORK/tls.env"` 分步复用，失败时立即请求停库。临时凭据文件为 0600，脱敏日志默认归档到 `NP_RUN_EVIDENCE`，可通过 `NP_DB_TLS_LOG_DIR` 设置。普通退出不保留数据目录和证书。
  - `scripts/verify-db-fixture.sh` 默认随机前缀，只创建新库和新账号。已有库、账号或输出文件冲突时失败，禁止删除后重试。外部管理员连接须指向经确认的单次测试实例，造库脚本不会自行释放外接服务器，调用方须把整台测试实例纳入收尾清单。
  - 8 个 TLS 变量：`NP_TLS_MYSQL_GOOD_URL`、`NP_TLS_MYSQL_BAD_CA_URL`、`NP_TLS_MYSQL_BAD_HOST_URL`、`NP_TLS_MYSQL_PLAIN_URL`、`NP_TLS_POSTGRES_GOOD_URL`、`NP_TLS_POSTGRES_BAD_CA_URL`、`NP_TLS_POSTGRES_BAD_HOST_URL`、`NP_TLS_POSTGRES_PLAIN_URL`。负例口径：GOOD 必须真实连接成功（MySQL 8.4.2/TLS_AES_128_GCM_SHA256，PG 17.12/TLS_AES_256_GCM_SHA384）；BAD_CA、BAD_HOST 必须报 `* connect: TLS verification failed`；PLAIN 报 `* connect: TLS negotiation failed`；失败后 GOOD 复测仍成功；错误输出不含凭据。缺变量时带 `NP_REQUIRE_TLS_INTEGRATION=1` 会硬失败并列出缺失变量。
  - 要求：本机 `go`、`openssl`、MySQL 8.4（`NP_MYSQL_BASE`，默认 `/private/tmp/np-mysql`）、PostgreSQL 17（`NP_PG_BASE`，默认 `/private/tmp/np-pg`）；只绑定 `127.0.0.1`。每轮使用独立随机口令。运行账号创建/授权 SQL 示例保留在 B1 证据目录（不随仓库提交）。
  - 本机结果（2026-12-29）：`bash scripts/test-db-tls.sh --runtime` 退出 0（运行目录 `/tmp/np2-dbconn/tls-Fb2MK7`）；6 个固定实例端口 33221/33222/33223（MySQL TLS/PLAIN/runtime）与 55321/55322/55323（PG TLS/PLAIN/runtime）均只绑回环、退出时清理，未遗留进程。缺失变量负例（未带 `NP_REQUIRE_TLS_INTEGRATION`/`NP_REQUIRE_DB_INTEGRATION`）显示 SKIP 并硬失败，见 §8。
- 测试负例口径：要求 `NP_REQUIRE_TLS_INTEGRATION=1` 时缺任一 TLS 变量必须失败并报 `requires all TLS fixtures; missing: ...`（退出 1）；`NP_REQUIRE_DB_INTEGRATION=1` 缺 `NP_RUNTIME_MYSQL_URL`/`NP_RUNTIME_MYSQL_EMPTY_URL`（及 PG 对应）同样硬失败。不要以 SKIP 当作通过。

## 8. 现状与未验证项（截至 2026-12-30 最终树定稿）

| 项目 | 代码 | 本机验证 | 未验证/阻塞 |
| --- | --- | --- | --- |
| SQLite 迁移/备份恢复/回滚 | 已实现 | 单测 + 真实文件/`deploy` 脚本 | 无 |
| MySQL/PG 迁移、未知版本、漂移、未完成、中断 | 已实现 | B2 本机真实 MySQL 8.4.2 / PG 17.12 测试（含 SIGKILL 子进程、MySQL 部分 DDL 状态） | 生产库未验证；远端仅做容器化应用冒烟（全新应用库 `--check`/`--apply`、重启持久化；未覆盖漂移/中断/部分 DDL） |
| MySQL/PG TLS 矩阵 | 已实现 | B1 `test-db-tls.sh`（TLS-only 与 `--runtime`）本机通过 | 容器化/远端主机上的 MySQL/PG 未验 TLS：本轮容器化冒烟走隔离桥接明文并显式设置 `NP_ALLOW_INSECURE_DB=1`（本机回环实例已验 TLS） |
| 运行账号最小权限 | 已实现 | B1 真实 MySQL/PG 账号验证 DDL 被拒、DML 可用；远端容器化冒烟使用 DML-only 运行账号 `np_*_run` 与迁移账号 `np_*_mig` 启动 | 生产账号权限配置待核对 |
| 便携备份/恢复 v1/v2、状态机、`migrate-data` | 已实现（A/C） | A 本轮实跑 `go test -count=1 ./cmd/np/... ./cmd/dbdump/...` 183 PASS（含子测试；34 个顶层测试）；真实 MySQL/PG 上完成 SQLite→远端、远端原地/新库 `--reset` 恢复、同源拒绝 exit 2 与 9 份备份逐表行数/归一化 SHA 对账（内部第二轮最终验证报告，最终数字以该报告为准） | 生产数据实跑 |
| `deploy/backup.sh`/`restore.sh` | 已实现（D） | 本机真实 SQLite 目录合法/伪造/非空拒绝/`--replace-existing` 成功；远端隔离测试机最终镜像 `8f75e6302980…` 命名卷备份/恢复（`-v`，`deploy/test_go_volume.sh`）通过 | `-c` 重启路径与生产目录/卷未验证 |
| `deploy/compose.sh`/`compose_preflight.py` | 已实现（D） | `deploy/test_compose.py` 42 tests：本机静态 42 tests `OK (skipped=2)`（2 个真实 Docker/Compose 用例显式 skip）；远端隔离测试机 live Compose 42/42 通过（含预检缺失目录拒绝、新装/重启/停启/`down`+`up` 持久化）；预检真实 subprocess 单测覆盖缺失/空/相对路径/非目录/`.env` 与 `--env-file` | 仅 amd64 单架构隔离环境；生产未验证 |
| 真实库 8 变量门禁 | 已实现（E） | 见验证清单与 Lead 最终验证报告（本机回环 MySQL/PG 实例） | 完整 8 变量门禁未在远端执行（远端为容器化应用冒烟 460/460，不等同该门禁）；生产库未验证 |
| Docker 镜像/Compose、非 root 10001、只读根 | 已实现 | 远端隔离 amd64 测试机从远端构建包 `final-src.tar.gz`（506 文件，不含 `docs/`，早于 02:04 测试-only 断言修正；镜像不含测试文件）重建镜像 `8f75e6302980…` 后实测：`test_go_image.sh`、`test_go_entrypoint.sh`、`test_go_volume.sh`、live Compose 42/42、ENV-03 7/7、容器化 MySQL/PG 应用冒烟 460/460 均通过（非 root `10001:10001`、只读根、默认入口 PID 1、tmpfs/命名卷持久化）；最终树完整 `verify.sh` 复跑通过（默认 17/17、真实三库 23/23、`--go` 16/16） | 本机无 Docker（仅静态/脚本检查，`test_compose.py` 42 OK/skipped=2）；arm64 镜像、真实 GitHub Actions 工作流、生产部署与生产库未验证 |

## 9. 存量数据迁移（Node 时期留存的 SQLite）

1. 停写（停 Go 进程；确认无 WAL 写入者），按 §6 先做完整备份并记录归档 sha256。
2. 在备份/测试副本上执行一次 `np migrate --check --db <SQLite URL>`，确认账本可读、无 drifted/未完成记录；历史 `_prisma_migrations` 保留不重建。
3. 需要换引擎时用 `np migrate-data --from <旧 SQLite URL> --to <目标引擎 URL>`；源文件缺失/同源/目标非空（未带 `--reset`）都会在写入前拒绝，目标库先由内嵌迁移建好 8 表 schema。
4. 迁移后核对 8 表行数（`restore`/`migrate-data` 成功路径与 `deploy` 脚本均有行数校验）；再切换 `DATABASE_URL` 指向新库，启动 Go API 观察强制密码改密与 `/api/health`。
5. 回退只通过保留的备份归档恢复；Node 后端已退役，回退到 Node 版本不在支持范围。

## 10. 相关文档

- [部署指南](DEPLOYMENT.md)（Compose 环境变量、NP_DATA_DIR、非 root/只读根、备份恢复）
- 内部材料（不在公开快照）：验证清单（统一门禁、三轮构建、真实库/TLS/E2E 变量、负例与证据口径）、架构文档、第二轮最终验证报告、整改验收记录、Node 互操作与 NODE-01 证据。
