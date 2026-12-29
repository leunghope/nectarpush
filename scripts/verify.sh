#!/usr/bin/env bash
# 一键检查入口：类型检查 → 构建 → 单元测试 → 端到端（可选追加 Go 后端段）。
# 本地与 CI 用同一套命令，避免“我本机是好的”。
#
# 用法：
#   scripts/verify.sh              # 全量
#   scripts/verify.sh --no-e2e     # 跳过 Playwright
#   scripts/verify.sh --go         # 追加 Go 后端段（可与 --no-e2e 组合）
#   scripts/verify.sh --go-only   # 仅验证 Go、Web 和共享类型，浏览器使用 Go
#   scripts/verify.sh --install    # 先 pnpm install --frozen-lockfile
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT" || exit 1

DO_INSTALL=0
DO_E2E=1
DO_GO=0
DO_NODE=1
for arg in "$@"; do
  case "$arg" in
    --install) DO_INSTALL=1 ;;
    --no-e2e) DO_E2E=0 ;;
    --go) DO_GO=1 ;;
    --go-only) DO_NODE=0 ;;
    -h|--help)
      sed -n '2,10p' "$0" | sed 's/^# \{0,1\}//'
      exit 0 ;;
    *) echo "未知参数：$arg" >&2; exit 2 ;;
  esac
done
if [[ $DO_NODE -eq 0 ]]; then
  if [[ $DO_GO -eq 1 ]]; then
    echo "--go 与 --go-only 不能同时使用" >&2
    exit 2
  fi
  DO_GO=1
elif [[ ! -f apps/api/package.json ]]; then
  echo "缺少 Node 后端，独立验证请使用 --go-only" >&2
  exit 1
fi

if [[ -t 1 ]]; then
  C_OK=$'\033[32m'; C_BAD=$'\033[31m'; C_DIM=$'\033[2m'; C_END=$'\033[0m'
else
  C_OK=''; C_BAD=''; C_DIM=''; C_END=''
fi

# Store only fingerprints. An EXIT trap also checks failed runs.
check_worktree_on_exit() {
  local code=$?
  if ! printf '%s' "$BEFORE" | node scripts/verify-worktree.mjs after; then
    exit 1
  fi
  if [[ $code -eq 0 ]]; then
    printf '\n%s全部通过，工作区无新增改动%s\n' "$C_OK" "$C_END"
  fi
  exit "$code"
}

TOOLS=(node pnpm git)
if [[ $DO_NODE -eq 1 ]]; then
  TOOLS+=(sqlite3)
fi
if [[ $DO_GO -eq 1 ]]; then
  TOOLS+=(go make golangci-lint)
fi
for tool in "${TOOLS[@]}"; do
  command -v "$tool" >/dev/null || { echo "缺少验证工具：$tool" >&2; exit 1; }
done

BEFORE=$(node scripts/verify-worktree.mjs before) || exit 1
trap check_worktree_on_exit EXIT

STEP_NO=0
STEP_TOTAL=$((4 + DO_NODE + DO_INSTALL + DO_E2E + DO_GO * 5))

run_step() { # 标题 命令...
  local title=$1; shift
  STEP_NO=$((STEP_NO + 1))
  printf '\n[%d/%d] %s\n' "$STEP_NO" "$STEP_TOTAL" "$title"
  local start=$SECONDS
  "$@"
  local code=$?
  local elapsed=$((SECONDS - start))
  if [[ $code -eq 0 ]]; then
    printf '%s  ✔ %s（%ds）%s\n' "$C_OK" "$title" "$elapsed" "$C_END"
  else
    printf '%s  ✘ %s（%ds，退出码 %d）%s\n' "$C_BAD" "$title" "$elapsed" "$code" "$C_END"
    return $code
  fi
}

echo "NectarPush 校验：$REPO_ROOT"

if [[ $DO_INSTALL -eq 1 ]]; then
  if [[ $DO_NODE -eq 1 ]]; then
    run_step "安装依赖（frozen lockfile）" pnpm install --frozen-lockfile || exit 1
  else
    run_step "安装 Web 和共享类型依赖" pnpm install --frozen-lockfile --filter web... --filter @nectarpush/shared || exit 1
  fi
else
  echo "${C_DIM}跳过安装依赖（需要时加 --install）${C_END}"
fi

run_step "共享类型与 OpenAPI 一致性" pnpm --filter @nectarpush/shared gen:check || exit 1
run_step "Web 类型检查" pnpm --filter web typecheck || exit 1
if [[ $DO_NODE -eq 1 ]]; then
  # API integration tests start apps/api/dist/main.js.
  run_step "构建（API + Web）" bash -c 'pnpm --filter api build && pnpm --filter web build' || exit 1
  run_step "API 单元测试" pnpm --filter api test || exit 1
else
  run_step "构建 Web" pnpm --filter web build || exit 1
fi
run_step "Web 单元测试" pnpm --filter web test || exit 1

if [[ $DO_GO -eq 1 ]]; then
  if [[ ! -d apps/api-go ]]; then
    printf '%s  ✘ Go 段：找不到 apps/api-go%s\n' "$C_BAD" "$C_END"
    exit 1
  fi
  # Go 模块在 apps/api-go，所有 go 命令都在该目录下执行。
  # `env -u GOROOT`：宿主若导出了指向另一份 Go 安装的 GOROOT，go 会报
  # `compile: version "goX" does not match go tool version "goY"`。脚本里显式摘掉，
  # 让 go 用自己二进制所在的那套工具链——在 CI（setup-go 已设好 GOROOT）里摘掉同样安全。
  # Rebuild the embedded frontend and validators from this run's Web build.
  if [[ $DO_NODE -eq 1 ]]; then
    export GO_TAGS=nodeinterop
    run_step "Go 嵌入 Web 静态资源" env -u GOROOT make -C apps/api-go web WEB_DIST=../web/dist || exit 1
  else
    export GO_TAGS=""
    run_step "Go 构建内嵌 Web 的二进制" env -u GOROOT make -C apps/api-go build WEB_DIST=../web/dist || exit 1
  fi
  export WEB_DIST="$REPO_ROOT/apps/web/dist"
  export NP_FULL_VERIFY=1
  run_step "Go 构建（go build ./...）" \
    bash -c 'cd apps/api-go && env -u GOROOT go build ./...' || exit 1
  run_step "Go 静态检查（go vet ./...）" \
    env -u GOROOT make -C apps/api-go vet || exit 1
  run_step "Go 单元测试（go test ./...）" \
    env -u GOROOT make -C apps/api-go test || exit 1
  run_step "Go Lint（golangci-lint run ./...）" \
    env -u GOROOT make -C apps/api-go lint || exit 1
fi

if [[ $DO_E2E -eq 0 ]]; then
  echo "${C_DIM}跳过端到端（--no-e2e）${C_END}"
elif [[ $DO_NODE -eq 1 ]]; then
  run_step "端到端（Playwright）" pnpm --filter web exec playwright test || exit 1
else
  run_step "Go 端到端（Playwright）" env NP_API_RUNTIME=go pnpm --filter web exec playwright test || exit 1
fi
