#!/usr/bin/env bash
# 统一验证入口（Go 单后端）：类型检查 → 初始 Web 构建/内嵌（常规测试需要）→ 强制隔离的
# 常规测试 → 真实库门禁（可选）→ 连续三轮干净重建 + 内嵌校验 + 逐轮浏览器 E2E → lint → 恢复工具测试。
#
# 用法：bash scripts/verify.sh [--install] [--no-e2e] [--go|--go-only]
#   --go / --go-only  过渡兼容参数；行为与默认完全一致（Go 是唯一后端）。
#   --install         先执行 pnpm install --frozen-lockfile。
#   --no-e2e          跳过浏览器 E2E；仍执行三轮构建校验与真实库门禁（若启用）。
#
# 环境变量：
#   NP_VERIFY_REAL_DB=1              开启真实库门禁；必须提供：
#     NP_INTEGRATION_{MYSQL,POSTGRES}_URL    NP_TEST_{MYSQL,POSTGRES}_URL
#     NP_RUNTIME_MYSQL_URL / NP_RUNTIME_MYSQL_EMPTY_URL
#     NP_RUNTIME_POSTGRES_URL / NP_RUNTIME_POSTGRES_EMPTY_URL
#     NP_TLS_{MYSQL,POSTGRES}_{GOOD,BAD_CA,BAD_HOST,PLAIN}_URL
#   缺失必需变量直接失败（不以 SKIP 通过）；verify.sh 强制 NP_REQUIRE_DB_INTEGRATION=1 /
#   NP_REQUIRE_TLS_INTEGRATION=1。各库必须由 scripts/verify-db-fixture.sh（4 个主库）与
#     scripts/test-db-tls.sh --runtime --env-out …（运行账号与 8 个 TLS 变量）重新提供。
#   NP_VERIFY_REAL_DB_SCOPE=all|db|tls  默认 all。
#   REAL_SCOPE=all|db 时真实库阶段同时运行 cmd/np 的 931 行跨引擎 CLI 测试
#   （backup→restore 与 migrate-data，SQLite→MySQL/PostgreSQL）；它们使用
#   NP_TEST_{MYSQL,POSTGRES}_URL，创建并清理独占的 np2_cli_* 临时库。
#   NP_VERIFY_BUILD_ROUNDS=3         连续干净重建轮数（默认 3；最少 1 仅用于调试）。
#   NP_VERIFY_E2E_ROUNDS=3           E2E 轮数（默认等于构建轮数，只能在末尾轮运行）。
#   NP_VERIFY_E2E_ENGINES=sqlite     逗号分隔的引擎集合：sqlite,mysql,postgres（默认 sqlite）；
#                                    mysql/postgres 需要 NP_E2E_{MYSQL,POSTGRES}_URL_R1..RN
#                                    （由 verify-db-fixture.sh 创建的空库提供）。
#   NP_VERIFY_ALLOW_DIRTY=1          受控脏树模式；默认工作区必须干净且验证期间不得变化。
#   NP_VERIFY_EVIDENCE_DIR=<dir>     证据目录；默认 本轮 NP_RUN_EVIDENCE。
#   NP_VERIFY_EXPECT_BUILD_ROUNDS/NP_VERIFY_E2E_ROUNDS 之外的历史别名不存在。
#
# 常规 Go 测试阶段显式清空所有真实库/TLS/运行变量与生产配置；不应误用外部地址。
# E2E 一律通过 apps/web/scripts/run-e2e.mjs（pnpm --filter web e2e:go，prebuilt 模式）
# 调用，并显式传入 NP_E2E_EXPECT_ENGINE、NP_E2E_EXPECT_BUILD_ROUND、
# NP_E2E_EXPECT_BUILD_STARTED_AT_MS、NP_E2E_EVIDENCE_FILE；远端引擎另传
# NP_E2E_DATABASE_URL、NP_E2E_CONFIRM_TEST_DATABASE=1 与 NP_E2E_CURRENT_ROUND。
# 在任何构建/Playwright/数据库操作前，E2E 轮次地址还会与同引擎
# NP_TEST/NP_INTEGRATION/NP_RUNTIME 及彼此做同库隔离预检（含别名归一化）。
#
# 文档：真实库/TLS 变量见 docs/DATABASE.md §7。
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT" || exit 1

DO_INSTALL=0
DO_E2E=1
for arg in "$@"; do
  case "$arg" in
    --install) DO_INSTALL=1 ;;
    --no-e2e) DO_E2E=0 ;;
    --go|--go-only) ;;
    -h|--help) sed -n '2,34p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "未知参数：$arg" >&2; exit 2 ;;
  esac
done

source "$REPO_ROOT/scripts/lifecycle.sh"
np_enter verify "$@"
np_exit_signals

if [[ -t 1 ]]; then
  C_OK=$'\033[32m'; C_BAD=$'\033[31m'; C_DIM=$'\033[2m'; C_END=$'\033[0m'
else
  C_OK=''; C_BAD=''; C_DIM=''; C_END=''
fi

REAL_DB="${NP_VERIFY_REAL_DB:-0}"
case "$REAL_DB" in
  0|1) ;;
  *) echo "NP_VERIFY_REAL_DB 必须为 1 或 0，实际为：$REAL_DB" >&2; exit 2 ;;
esac
REAL_SCOPE="${NP_VERIFY_REAL_DB_SCOPE:-all}"
case "$REAL_SCOPE" in
  all|db|tls) ;;
  *) echo "NP_VERIFY_REAL_DB_SCOPE 必须为 all|db|tls，实际为：$REAL_SCOPE" >&2; exit 2 ;;
esac
BUILD_ROUNDS="${NP_VERIFY_BUILD_ROUNDS:-3}"
[[ "$BUILD_ROUNDS" =~ ^[1-9][0-9]?$ ]] || { echo "NP_VERIFY_BUILD_ROUNDS 必须为 1-99 的整数" >&2; exit 2; }
E2E_ROUNDS="${NP_VERIFY_E2E_ROUNDS:-$BUILD_ROUNDS}"
[[ "$E2E_ROUNDS" =~ ^[1-9][0-9]?$ ]] || { echo "NP_VERIFY_E2E_ROUNDS 必须为 1-99 的整数" >&2; exit 2; }
if [[ "$DO_E2E" == 1 && "$E2E_ROUNDS" -gt "$BUILD_ROUNDS" ]]; then
  echo "NP_VERIFY_E2E_ROUNDS ($E2E_ROUNDS) 不能大于 NP_VERIFY_BUILD_ROUNDS ($BUILD_ROUNDS)" >&2
  exit 2
fi

E2E_ENGINES_RAW="${NP_VERIFY_E2E_ENGINES:-sqlite}"
IFS=',' read -r -a E2E_ENGINES_ARR <<< "$E2E_ENGINES_RAW"
E2E_ENGINES=()
for engine in "${E2E_ENGINES_ARR[@]}"; do
  engine="${engine//[[:space:]]/}"
  [[ -n "$engine" ]] || continue
  case "$engine" in
    sqlite|mysql|postgres) E2E_ENGINES+=("$engine") ;;
    *) echo "NP_VERIFY_E2E_ENGINES 含未知引擎：${engine}（允许 sqlite,mysql,postgres）" >&2; exit 2 ;;
  esac
done
[[ ${#E2E_ENGINES[@]} -gt 0 ]] || { echo "NP_VERIFY_E2E_ENGINES 为空" >&2; exit 2; }

RUN_ID="$NP_RUN_ID"
EVIDENCE_DIR="${NP_VERIFY_EVIDENCE_DIR:-$NP_RUN_EVIDENCE}"
mkdir -p "$EVIDENCE_DIR" || { echo "无法创建证据目录：$EVIDENCE_DIR" >&2; exit 1; }
chmod 700 "$EVIDENCE_DIR" 2>/dev/null || true
LOG_FILE="$EVIDENCE_DIR/verify.log"
: > "$LOG_FILE"

log() { printf '%s\n' "$*" | tee -a "$LOG_FILE"; }
die() { printf '%s[verify] FAIL: %s%s\n' "$C_BAD" "$*" "$C_END" | tee -a "$LOG_FILE" >&2; exit 1; }

# ---------------------------------------------------------------------------
# Preflight: tools, real-DB variables, E2E fixture variables.
# ---------------------------------------------------------------------------
TOOLS=(node pnpm git go make golangci-lint sqlc oapi-codegen python3)
for tool in "${TOOLS[@]}"; do
  command -v "$tool" >/dev/null 2>&1 || { echo "缺少验证工具：${tool}（请在 PATH 中固定安装正确版本）" >&2; exit 1; }
done
unset GO_TAGS

DB_VARS=(
  NP_INTEGRATION_MYSQL_URL NP_INTEGRATION_POSTGRES_URL
  NP_TEST_MYSQL_URL NP_TEST_POSTGRES_URL
  NP_RUNTIME_MYSQL_URL NP_RUNTIME_MYSQL_EMPTY_URL
  NP_RUNTIME_POSTGRES_URL NP_RUNTIME_POSTGRES_EMPTY_URL
)
TLS_VARS=(
  NP_TLS_MYSQL_GOOD_URL NP_TLS_MYSQL_BAD_CA_URL NP_TLS_MYSQL_BAD_HOST_URL NP_TLS_MYSQL_PLAIN_URL
  NP_TLS_POSTGRES_GOOD_URL NP_TLS_POSTGRES_BAD_CA_URL NP_TLS_POSTGRES_BAD_HOST_URL NP_TLS_POSTGRES_PLAIN_URL
)
REQUIRED_URLS=()
if [[ "$REAL_DB" == 1 ]]; then
  if [[ "$REAL_SCOPE" == all || "$REAL_SCOPE" == db ]]; then REQUIRED_URLS+=("${DB_VARS[@]}"); fi
  if [[ "$REAL_SCOPE" == all || "$REAL_SCOPE" == tls ]]; then REQUIRED_URLS+=("${TLS_VARS[@]}"); fi
  MISSING=()
  for var in "${REQUIRED_URLS[@]}"; do
    [[ -n "${!var:-}" ]] || MISSING+=("$var")
  done
  if [[ ${#MISSING[@]} -gt 0 ]]; then
    {
      echo "[verify] 真实库门禁已启用（NP_VERIFY_REAL_DB=1 scope=${REAL_SCOPE}），但缺少必需变量，拒绝以 SKIP 通过："
      printf '  %s\n' "${MISSING[@]}"
      echo "  本机隔离验收请运行 bash scripts/test-db-tls.sh --verify-local"
      echo "  分步运行时请在受管任务内创建并载入独占的真实库及 TLS 变量。"
    } >&2
    exit 1
  fi
fi

E2E_URL_VARS=()
if [[ "$DO_E2E" == 1 ]]; then
  for engine in "${E2E_ENGINES[@]}"; do
    case "$engine" in
      sqlite)
        [[ -n "${NP_E2E_DATABASE_URL:-}" ]] && [[ "${NP_E2E_EXPECT_ENGINE:-sqlite}" == "sqlite" ]] && {
          echo "NP_VERIFY_E2E_ENGINES 含 sqlite，但环境设置了 NP_E2E_DATABASE_URL；SQLite E2E 只能用临时文件" >&2; exit 1;
        }
        ;;
      mysql|postgres)
        upper="$(printf '%s' "$engine" | tr '[:lower:]' '[:upper:]')"
        for ((i=1; i<=E2E_ROUNDS; i++)); do
          var="NP_E2E_${upper}_URL_R${i}"
          E2E_URL_VARS+=("$var")
          [[ -n "${!var:-}" ]] || {
            echo "[verify] 缺少 ${var}：引擎 ${engine} 的 E2E 需要 scripts/verify-db-fixture.sh 生成的第 ${i} 轮空库 URL" >&2
            exit 1
          }
        done
        ;;
    esac
  done
fi

# Same-database isolation preflight: reject duplicate E2E round targets and
# targets overlapping NP_TEST/NP_INTEGRATION/NP_RUNTIME before any build,
# Playwright launch or database work. Failure here performs zero DB operations.
if [[ "$DO_E2E" == 1 ]]; then
  E2E_ENGINES_CSV="$(IFS=,; printf '%s' "${E2E_ENGINES[*]}")"
  PREFLIGHT_OUTPUT="$(node apps/web/scripts/e2e-db-preflight.mjs --engines "$E2E_ENGINES_CSV" --rounds "$E2E_ROUNDS" 2>&1)" || {
    printf '%s\n' "$PREFLIGHT_OUTPUT" | tee -a "$LOG_FILE" >&2
    exit 1
  }
  printf '%s\n' "$PREFLIGHT_OUTPUT" | tee -a "$LOG_FILE"
fi

WORKTREE_BEFORE=""
check_worktree_on_exit() {
  local code=$?
  if [[ -n "$WORKTREE_BEFORE" ]]; then
    if ! printf '%s' "$WORKTREE_BEFORE" | node scripts/verify-worktree.mjs after >>"$LOG_FILE" 2>&1; then
      echo "[verify] 工作区在验证期间发生变化或检查失败，详见 $LOG_FILE" >&2
      exit 1
    fi
  fi
  if [[ $code -eq 0 ]]; then
    printf '\n%s门禁步骤通过，待资源复核；证据目录：%s%s\n' "$C_OK" "$EVIDENCE_DIR" "$C_END"
  else
    printf '\n%s验证失败（退出码 %d）；证据目录：%s%s\n' "$C_BAD" "$code" "$EVIDENCE_DIR" "$C_END" >&2
  fi
  exit "$code"
}

WORKTREE_BEFORE=$(node scripts/verify-worktree.mjs before 2>>"$LOG_FILE") || {
  echo "[verify] 工作区检查失败（默认严格干净；受控脏树请显式 NP_VERIFY_ALLOW_DIRTY=1）" >&2
  cat "$LOG_FILE" >&2
  exit 1
}
trap check_worktree_on_exit EXIT

STEP_NO=0
# 实际执行到的 run_step 数：共享/类型/单测/Go 生成物/初始 Web 构建/Go 常规/Go build/vet/
# 构建轮次一致性/lint/恢复工具固定 10 步，再叠加可选安装、真实库与各轮构建/E2E。
STEP_TOTAL=$((11 + BUILD_ROUNDS + (DO_E2E == 1 ? E2E_ROUNDS * ${#E2E_ENGINES[@]} : 0) + (DO_INSTALL == 1 ? 1 : 0) + (REAL_DB == 1 ? 1 : 0)))
run_step() {
  local title=$1; shift
  STEP_NO=$((STEP_NO + 1))
  printf '\n[%d/%d] %s\n' "$STEP_NO" "$STEP_TOTAL" "$title" | tee -a "$LOG_FILE"
  local start=$SECONDS
  local code=0
  "$@" || code=$?
  local elapsed=$((SECONDS - start))
  if [[ $code -eq 0 ]]; then
    printf '%s  ✔ %s（%ds）%s\n' "$C_OK" "$title" "$elapsed" "$C_END" | tee -a "$LOG_FILE"
  else
    printf '%s  ✘ %s（%ds，退出码 %d）%s\n' "$C_BAD" "$title" "$elapsed" "$code" "$C_END" | tee -a "$LOG_FILE"
  fi
  return $code
}

log "NectarPush 单后端校验（Go）：$REPO_ROOT"
log "run_id=$RUN_ID evidence_dir=$EVIDENCE_DIR build_rounds=$BUILD_ROUNDS e2e=$DO_E2E e2e_rounds=$E2E_ROUNDS e2e_engines=${E2E_ENGINES[*]} real_db=$REAL_DB scope=$REAL_SCOPE"
log "tool versions: node=$(node --version) pnpm=$(pnpm --version) go=$(go version | awk '{print $3}') sqlc=$(sqlc version 2>/dev/null || echo unknown) oapi-codegen=$(oapi-codegen -version 2>/dev/null | head -1 || echo unknown) golangci-lint=$(golangci-lint version 2>/dev/null | head -1 || echo unknown)"

# The regular Go phase must never consume external database or production runtime env.
CLEAN_DB_ENV=(
  -u NP_INTEGRATION_MYSQL_URL -u NP_INTEGRATION_POSTGRES_URL
  -u NP_TEST_MYSQL_URL -u NP_TEST_POSTGRES_URL
  -u NP_RUNTIME_MYSQL_URL -u NP_RUNTIME_MYSQL_EMPTY_URL
  -u NP_RUNTIME_POSTGRES_URL -u NP_RUNTIME_POSTGRES_EMPTY_URL
  -u NP_TLS_MYSQL_GOOD_URL -u NP_TLS_MYSQL_BAD_CA_URL -u NP_TLS_MYSQL_BAD_HOST_URL -u NP_TLS_MYSQL_PLAIN_URL
  -u NP_TLS_POSTGRES_GOOD_URL -u NP_TLS_POSTGRES_BAD_CA_URL -u NP_TLS_POSTGRES_BAD_HOST_URL -u NP_TLS_POSTGRES_PLAIN_URL
  -u NP_REQUIRE_DB_INTEGRATION -u NP_REQUIRE_TLS_INTEGRATION
  -u NP_TEST_DB_CONFIRM -u NP_TEST_MYSQL_DB_CONFIRM -u NP_TEST_POSTGRES_DB_CONFIRM
  -u DATABASE_URL -u SESSION_SECRET -u ENCRYPTION_KEY
  -u NP_E2E_DATABASE_URL -u NP_E2E_EXPECT_ENGINE -u NP_E2E_CONFIRM_TEST_DATABASE -u NP_E2E_CURRENT_ROUND
)
# Bash 3.2 with nounset rejects empty array expansion in SQLite-only runs.
if [[ ${#E2E_URL_VARS[@]} -gt 0 ]]; then
  for var in "${E2E_URL_VARS[@]}"; do CLEAN_DB_ENV+=(-u "$var"); done
fi

go_regular() {
  local jsonl="$EVIDENCE_DIR/go-regular.jsonl" err="$EVIDENCE_DIR/go-regular.stderr" rc=0
  ( cd "$REPO_ROOT/apps/api-go" && env -u GOROOT "${CLEAN_DB_ENV[@]}" go test -count=1 -json ./... ) >"$jsonl" 2>"$err" || rc=$?
  node scripts/verify-test-report.mjs --input "$jsonl" --mode sqlite --out "$EVIDENCE_DIR/go-regular-report.json" || rc=1
  if [[ $rc -ne 0 ]]; then
    echo "--- go test stderr (tail) ---" >&2
    tail -n 20 "$err" >&2
    echo "--- failing test output (tail, JSONL) ---" >&2
    node scripts/verify-test-report.mjs --input "$jsonl" --mode sqlite 2>&1 | tail -n 25 >&2 || true
  fi
  return $rc
}

go_real() {
  local jsonl="$EVIDENCE_DIR/go-real.jsonl" err="$EVIDENCE_DIR/go-real.stderr" rc=0
  local -a env_args=(-u GOROOT -u NP_REQUIRE_DB_INTEGRATION -u NP_REQUIRE_TLS_INTEGRATION)
  local -a report_args=(--mode real)
  local -a pkgs=(./internal/db ./internal/dbbackup)
  if [[ "$REAL_SCOPE" == all || "$REAL_SCOPE" == db ]]; then
    env_args+=(NP_REQUIRE_DB_INTEGRATION=1)
    report_args+=(--db 1)
    pkgs+=(./cmd/np)
  fi
  if [[ "$REAL_SCOPE" == all || "$REAL_SCOPE" == tls ]]; then
    env_args+=(NP_REQUIRE_TLS_INTEGRATION=1)
    report_args+=(--tls 1)
  fi
  ( cd "$REPO_ROOT/apps/api-go" && env "${env_args[@]}" go test -count=1 -json "${pkgs[@]}" ) >"$jsonl" 2>"$err" || rc=$?
  node scripts/verify-test-report.mjs --input "$jsonl" "${report_args[@]}" --out "$EVIDENCE_DIR/go-real-report.json" || rc=1
  if [[ $rc -ne 0 ]]; then
    echo "--- go test stderr (tail) ---" >&2
    tail -n 25 "$err" >&2
    echo "--- failing test output (tail, JSONL) ---" >&2
    node scripts/verify-test-report.mjs --input "$jsonl" "${report_args[@]}" 2>&1 | tail -n 25 >&2 || true
  fi
  return $rc
}

validate_build_rounds() {
  node -e '
const fs = require("node:fs");
const [file, expectedRaw] = process.argv.slice(1);
const expected = Number(expectedRaw);
const rows = fs.readFileSync(file, "utf8").split(/\n/).filter(Boolean).map((line) => JSON.parse(line));
if (rows.length !== expected) { console.error(`[verify] build round record count ${rows.length} != ${expected}`); process.exit(1); }
const uniq = (key) => { const seen = new Set(); for (const row of rows) { const v = row[key]; if (v === undefined || v === null || v === "") { console.error(`[verify] build round missing ${key}`); process.exit(1); } if (seen.has(v)) { console.error(`[verify] duplicate ${key} across rounds: ${v}`); process.exit(1); } seen.add(v); } };
for (const key of ["roundLabel", "roundStartedAtMs", "manifestStartedAtMs", "manifestFinishedAtMs", "buildId", "binarySha256"]) uniq(key);
for (let i = 0; i < rows.length; i += 1) {
  const r = rows[i];
  if (r.round !== i + 1) { console.error(`[verify] round sequence break at ${i}: ${r.round}`); process.exit(1); }
  if (!/^[0-9a-f]{64}$/.test(r.binarySha256) || !/^[0-9a-f]{64}$/.test(r.digest)) { console.error(`[verify] invalid digest in round ${r.round}`); process.exit(1); }
  if (r.roundStartedAtMsManifest !== r.roundStartedAtMs) { console.error(`[verify] round ${r.round} manifest roundStartedAtMs ${r.roundStartedAtMsManifest} != captured round start ${r.roundStartedAtMs}`); process.exit(1); }
  if (r.manifestStartedAtMs < r.roundStartedAtMs || r.manifestFinishedAtMs < r.manifestStartedAtMs) { console.error(`[verify] round ${r.round} timestamps inconsistent`); process.exit(1); }
  if (i > 0 && r.roundStartedAtMs <= rows[i - 1].roundStartedAtMs) { console.error(`[verify] round start timestamps are not strictly increasing`); process.exit(1); }
}
console.log(`[verify] ${rows.length} fresh build rounds verified: unique binarySha256/buildId/round labels/timestamps; rounds=${rows.map((r) => `r${r.round}:${r.binarySha256.slice(0, 12)}@${r.roundStartedAtMs}`).join(" ")}`);
' "$EVIDENCE_DIR/build-rounds.jsonl" "$BUILD_ROUNDS"
}

build_round() {
  local round=$1 round_start round_label manifest_before sha
  round_start=$(node -e 'process.stdout.write(String(Date.now()))')
  round_label="verify-r${round}-${RUN_ID}"
  local rlog="$EVIDENCE_DIR/build-r${round}.log"
  echo "[verify] round ${round}: start_ms=${round_start} label=${round_label} cleaning old artifacts"
  {
    echo "=== round=${round} label=${round_label} roundStart=${round_start} ==="
    echo "--- cleaning old artifacts at $(date -u +%Y-%m-%dT%H:%M:%SZ) ---"
    rm -rf "$REPO_ROOT/apps/web/dist" "$REPO_ROOT/apps/api-go/bin/np" "$REPO_ROOT/apps/api-go/internal/web/dist"
    for path in apps/web/dist apps/api-go/bin/np apps/api-go/internal/web/dist; do
      if [[ -e "$REPO_ROOT/$path" ]]; then echo "cleanup failed: $path still exists"; exit 1; fi
    done
    echo "cleaned: apps/web/dist, apps/api-go/bin/np, apps/api-go/internal/web/dist"
  } | tee -a "$rlog"
  if [[ ${PIPESTATUS[0]} -ne 0 ]]; then return 1; fi

  echo "--- pnpm --filter web build (NP_BUILD_STARTED_AT_MS=${round_start} NP_BUILD_ROUND=${round_label}) ---" >> "$rlog"
  if ! env NP_BUILD_STARTED_AT_MS="$round_start" NP_BUILD_ROUND="$round_label" pnpm --filter web build >> "$rlog" 2>&1; then
    echo "[verify] Web build failed in round ${round}; log tail:" >&2
    tail -n 25 "$rlog" >&2
    return 1
  fi
  echo "--- make -C apps/api-go build (NP_BUILD_STARTED_AT_MS=${round_start} NP_BUILD_ROUND=${round_label}) ---" >> "$rlog"
  if ! env NP_BUILD_STARTED_AT_MS="$round_start" NP_BUILD_ROUND="$round_label" make -C apps/api-go build >> "$rlog" 2>&1; then
    echo "[verify] Go embedded build failed in round ${round}; log tail:" >&2
    tail -n 25 "$rlog" >&2
    return 1
  fi

  local check_log="$EVIDENCE_DIR/check-generated-r${round}.log"
  env -u GOROOT NP_VERIFY_EXPECT_ROUND="$round_label" NP_VERIFY_EXPECT_ROUND_STARTED_AT_MS="$round_start" \
    node scripts/verify-worktree.mjs check-generated 2>&1 | tee "$check_log" >> "$rlog"
  local rc=${PIPESTATUS[0]}
  if [[ $rc -ne 0 ]]; then
    echo "[verify] generated-artifact consistency check failed in round ${round}" >&2
    tail -n 20 "$check_log" >&2
    return 1
  fi

  node -e '
const fs = require("node:fs");
const crypto = require("node:crypto");
const [out, roundRaw, label, startRaw] = process.argv.slice(1);
const manifest = JSON.parse(fs.readFileSync("apps/web/dist/.np-build-manifest.json", "utf8"));
const binary = fs.readFileSync("apps/api-go/bin/np");
const rec = {
  round: Number(roundRaw),
  roundLabel: label,
  roundStartedAtMs: Number(startRaw),
  roundStartedAtMsManifest: manifest.roundStartedAtMs ?? null,
  manifestRound: manifest.round ?? null,
  manifestStartedAtMs: manifest.startedAtMs,
  manifestFinishedAtMs: manifest.finishedAtMs,
  digest: manifest.digest,
  buildId: manifest.buildId,
  files: manifest.files.length,
  binarySha256: crypto.createHash("sha256").update(binary).digest("hex"),
  binaryBytes: binary.length,
  cleanedBeforeBuild: true,
  recordedAt: new Date().toISOString()
};
if (rec.roundStartedAtMsManifest !== rec.roundStartedAtMs) {
  console.error(`[verify] manifest roundStartedAtMs ${rec.roundStartedAtMsManifest} != round start ${rec.roundStartedAtMs}`);
  process.exit(1);
}
if (rec.manifestRound !== label) {
  console.error(`[verify] manifest round ${JSON.stringify(rec.manifestRound)} != label ${JSON.stringify(label)}`);
  process.exit(1);
}
fs.appendFileSync(out, JSON.stringify(rec) + "\n");
console.log(`[verify] round ${rec.round} build record: binarySha256=${rec.binarySha256} bytes=${rec.binaryBytes} webDigest=${rec.digest} buildId=${rec.buildId} manifestRound=${rec.manifestRound} roundStartedAtMs=${rec.roundStartedAtMs}`);
' "$EVIDENCE_DIR/build-rounds.jsonl" "$round" "$round_label" "$round_start" || return 1
}

run_e2e() {
  local engine=$1 e2e_idx=$2 round_label=$3 round_start=$4
  local evidence="$EVIDENCE_DIR/e2e-${engine}-r${e2e_idx}.json"
  local log="$EVIDENCE_DIR/e2e-${engine}-r${e2e_idx}.log"
  rm -f "$evidence"
  local -a e2e_env=(
    -u NP_E2E_DATABASE_URL -u NP_E2E_EXPECT_ENGINE -u NP_E2E_CONFIRM_TEST_DATABASE -u NP_E2E_EVIDENCE_FILE -u NP_E2E_CURRENT_ROUND
    -u NP_E2E_EXPECT_BUILD_ROUND -u NP_E2E_EXPECT_BUILD_STARTED_AT_MS -u NP_E2E_PREBUILT
    NP_E2E_EXPECT_ENGINE="$engine"
    NP_E2E_EXPECT_BUILD_ROUND="$round_label"
    NP_E2E_EXPECT_BUILD_STARTED_AT_MS="$round_start"
    NP_E2E_EVIDENCE_FILE="$evidence"
    NP_E2E_CURRENT_ROUND="$e2e_idx"
  )
  if [[ "$engine" != sqlite ]]; then
    local upper url_var url_value
    upper="$(printf '%s' "$engine" | tr '[:lower:]' '[:upper:]')"
    url_var="NP_E2E_${upper}_URL_R${e2e_idx}"
    url_value="${!url_var:-}"
    [[ -n "$url_value" ]] || { echo "[verify] 缺少 $url_var" >&2; return 1; }
    e2e_env+=(NP_E2E_DATABASE_URL="$url_value" NP_E2E_CONFIRM_TEST_DATABASE=1)
  fi
  echo "[verify] E2E engine=${engine} e2e_round=${e2e_idx}/${E2E_ROUNDS} current_round=${e2e_idx} build_round_label=${round_label} build_round_start=${round_start} mode=prebuilt launcher=pnpm --filter web e2e:go"
  if ! env "${e2e_env[@]}" pnpm --filter web e2e:go > "$log" 2>&1; then
    echo "[verify] E2E failed engine=${engine} e2e_round=${e2e_idx}; log tail:" >&2
    tail -n 30 "$log" >&2
    return 1
  fi
  tail -n 12 "$log"
  node -e '
const fs = require("node:fs");
const [file, engine] = process.argv.slice(1);
if (!fs.existsSync(file)) { console.error(`[verify] E2E evidence missing: ${file}`); process.exit(1); }
const e = JSON.parse(fs.readFileSync(file, "utf8"));
if (e.status !== "verified") { console.error(`[verify] E2E evidence status=${e.status} engine=${engine}`); process.exit(1); }
if (e.engine !== engine || e.database?.engine !== engine || e.database?.actualEngine !== engine) {
  console.error(`[verify] E2E evidence engine mismatch: expected=${engine} engine=${e.engine} dbEngine=${e.database?.engine} actual=${e.database?.actualEngine}`);
  process.exit(1);
}
const wantMode = engine === "sqlite" ? "sqlite-temp" : "external";
if (e.database?.mode !== wantMode) { console.error(`[verify] E2E evidence database mode=${e.database?.mode}, want ${wantMode}`); process.exit(1); }
if (!e.reconcile) { console.error(`[verify] E2E evidence lacks reconcile table counts`); process.exit(1); }
const counts = e.reconcile.tableCounts ?? e.reconcile.counts ?? {};
const names = Object.keys(counts);
if (names.length === 0) { console.error(`[verify] E2E reconcile table counts are empty`); process.exit(1); }
console.log(`[verify] E2E evidence verified: engine=${e.engine} actual=${e.database.actualEngine} mode=${e.database.mode} db=${e.database.name} marker=${e.roundToken} status=${e.status} reconcileTables=${names.length} counts=${JSON.stringify(counts)} build=${JSON.stringify(e.build ?? {})}`);
' "$evidence" "$engine" || return 1
}

if [[ $DO_INSTALL -eq 1 ]]; then
  run_step "安装依赖（frozen lockfile）" pnpm install --frozen-lockfile || die "依赖安装失败"
else
  echo "${C_DIM}跳过安装依赖（需要时加 --install）${C_END}"
fi

run_step "资源生命周期回归" python3 -B deploy/test_lifecycle.py || die "资源生命周期回归失败"
run_step "共享类型与 OpenAPI 一致性" pnpm --filter @nectarpush/shared gen:check || die "共享类型生成物检查失败"
run_step "Web 类型检查" pnpm --filter web typecheck || die "Web 类型检查失败"
run_step "Web 单元测试" pnpm --filter web test || die "Web 单元测试失败"
run_step "Go 生成物检查（SQLC + OpenAPI）" env -u GOROOT make -C apps/api-go gen-check || die "Go 生成物检查失败"
# 干净副本/CI 首次运行时 apps/web/dist 与内嵌目录尚不存在；Go 常规测试会实启
# 二进制并断言静态资源/SPA，因此必须先完成一次 Web 构建并同步内嵌资源。
run_step "初始 Web 构建与内嵌资源同步" bash -c 'pnpm --filter web build && env -u GOROOT make -C apps/api-go web' || die "初始 Web 构建/内嵌失败"
run_step "Go 常规测试（显式隔离真实库/TLS 环境）" go_regular || die "常规 Go 测试未通过或缺少必需 SQLite 叶子"
run_step "Go build/vet" bash -c 'cd apps/api-go && env -u GOROOT go build ./... && env -u GOROOT go vet ./...' || die "Go build/vet 失败"

if [[ "$REAL_DB" == 1 ]]; then
  run_step "Go 真实库门禁（NP_VERIFY_REAL_DB=1 scope=${REAL_SCOPE}；逐叶子校验）" go_real || die "真实库门禁失败或缺少必需叶子"
else
  echo "${C_DIM}跳过真实库门禁（设置 NP_VERIFY_REAL_DB=1 并 source fixture/TLS 环境后启用）${C_END}"
fi

# Build rounds + per-round E2E. All rounds are clean rebuilds; E2E runs in the
# last E2E_ROUNDS rounds, each against its own fresh build and database.
E2E_FIRST_BUILD_ROUND=$((BUILD_ROUNDS - E2E_ROUNDS + 1))
for ((round=1; round<=BUILD_ROUNDS; round++)); do
  run_step "第 ${round}/${BUILD_ROUNDS} 轮干净重建 + 内嵌校验" build_round "$round" || die "第 ${round} 轮构建/内嵌校验失败"
  if [[ "$DO_E2E" == 1 && "$round" -ge "$E2E_FIRST_BUILD_ROUND" ]]; then
    e2e_idx=$((round - E2E_FIRST_BUILD_ROUND + 1))
    round_label="verify-r${round}-${RUN_ID}"
    round_start=$(node -e 'const fs=require("fs");const rows=fs.readFileSync(process.argv[1],"utf8").split(/\n/).filter(Boolean).map(JSON.parse);const r=rows.find(x=>x.round===Number(process.argv[2]));process.stdout.write(String(r?r.roundStartedAtMs:""))' "$EVIDENCE_DIR/build-rounds.jsonl" "$round")
    for engine in "${E2E_ENGINES[@]}"; do
      run_step "E2E ${engine} r${e2e_idx}/${E2E_ROUNDS}（第 ${round} 轮重建产物，prebuilt launcher）" run_e2e "$engine" "$e2e_idx" "$round_label" "$round_start" || die "E2E ${engine} 第 ${e2e_idx} 轮失败"
    done
  fi
done

run_step "构建轮次一致性校验（三轮产物互异/时间戳/哈希）" validate_build_rounds || die "构建轮次校验失败"
run_step "Go Lint（golangci-lint run ./...）" env -u GOROOT make -C apps/api-go lint || die "golangci-lint 失败"
run_step "SQLite 数据目录与恢复工具测试" env PYTHONPATH=deploy python3 -B -m unittest deploy/test_restore.py || die "恢复工具测试失败"

if [[ "$DO_E2E" == 0 ]]; then
  echo "${C_DIM}跳过端到端（--no-e2e）；仍已完成构建轮次校验${C_END}" | tee -a "$LOG_FILE"
fi

node -e '
const fs = require("node:fs");
const path = require("node:path");
const dir = process.argv[1];
const readIf = (name) => { const p = path.join(dir, name); return fs.existsSync(p) ? JSON.parse(fs.readFileSync(p, "utf8")) : null; };
const summary = {
  generatedAt: new Date().toISOString(),
  runId: process.argv[2],
  evidenceDir: dir,
  buildRounds: fs.existsSync(path.join(dir, "build-rounds.jsonl")) ? fs.readFileSync(path.join(dir, "build-rounds.jsonl"), "utf8").split(/\n/).filter(Boolean).map(JSON.parse) : [],
  goRegularReport: readIf("go-regular-report.json"),
  goRealReport: readIf("go-real-report.json"),
  e2eEvidence: fs.readdirSync(dir).filter((f) => /^e2e-.*\.json$/.test(f)).sort().map((f) => readIf(f)),
};
fs.writeFileSync(path.join(dir, "summary.json"), JSON.stringify(summary, null, 2) + "\n", { mode: 0o600 });
console.log(`[verify] summary written: ${path.join(dir, "summary.json")}`);
' "$EVIDENCE_DIR" "$RUN_ID" | tee -a "$LOG_FILE"
