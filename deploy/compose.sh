#!/usr/bin/env bash
# NectarPush Compose 入口：先做必填变量与 NP_DATA_DIR 绝对路径预检，再原样调用 docker compose。
# 为什么需要：Compose 的 ${NP_DATA_DIR:?} 只检查非空，不拒绝“相对但存在”的目录；
# 本包装器在创建任何容器/卷之前拒绝相对路径、缺失或非目录的 NP_DATA_DIR。
# 用法：在仓库根目录或 deploy/ 下执行 `bash deploy/compose.sh <docker compose 子命令与参数>`；
# 认证/配置继续来自 deploy/.env（或显式 --env-file），本脚本不打印任何变量值。
set -euo pipefail

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
PYTHON_BIN="${PYTHON:-python3}"
if ! command -v "$PYTHON_BIN" >/dev/null 2>&1; then
  printf '错误：找不到 %s，无法执行 Compose 启动前校验\n' "$PYTHON_BIN" >&2
  exit 2
fi

# 与 Compose 的默认 .env 定位一致：在 deploy/ 下执行，并支持显式 --env-file（由 preflight 解析）。
cd "$SCRIPT_DIR"
"$PYTHON_BIN" -B "$SCRIPT_DIR/compose_preflight.py" --script-dir "$SCRIPT_DIR" "$@"

if ! command -v docker >/dev/null 2>&1; then
  printf '错误：找不到 docker（预检已通过，但本机无 Docker/Compose 可执行文件）\n' >&2
  exit 127
fi
exec docker compose "$@"
