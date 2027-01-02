#!/usr/bin/env bash
# NectarPush 严格恢复脚本：先校验备份，再安全恢复到已存在的空目录或全新命名卷。
#
# 目录恢复默认拒绝非空目标；只有显式 --replace-existing（别名 --force）且原目录本身是
# 合法 NectarPush 数据目录时才允许替换，原目录会完整保留在工作区 previous/ 中。
# 恢复失败会回滚，原数据目录不会被破坏。命名卷模式只写入全新卷，绝不覆盖已有卷。
#
# 用法：
#   bash deploy/restore.sh -d /srv/nectarpush/data /var/backups/nectarpush/nectarpush-....tar.gz
#   bash deploy/restore.sh -d /srv/nectarpush/data /var/backups/nectarpush -c nectarpush
#   bash deploy/restore.sh -v nectarpush_restore_check /var/backups/nectarpush/latest.tar.gz --image ghcr.io/leunghope/nectarpush:0.5.0
#   bash deploy/restore.sh --replace-existing -d /srv/nectarpush/data /var/backups/nectarpush/<archive>.tar.gz
set -euo pipefail
umask 077

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
PYTHON_BIN="${PYTHON:-python3}"
RESTORE_PY="$SCRIPT_DIR/restore_directory.py"

usage() {
  cat <<'EOF'
用法: bash deploy/restore.sh [选项] <备份路径>
      bash deploy/restore.sh [选项] -b/--backup <备份路径>

备份路径（位置参数或 -b/--backup，二选一）:
  <备份路径>  可为以下任一：
              * 单个 .tar.gz 备份归档；
              * 解包后的备份/数据目录（含预期数据库文件）；
              * 备份根目录（其中仅有 .tar.gz 归档时，按文件名排序选择最新一个；
                最新归档损坏时直接失败，不会静默回退到旧归档）。
              备份中的数据库必须为预期文件名（缺省 nectarpush.db），只允许预期
              SQLite 数据库、匹配的 -wal/-shm/-journal 侧车及 0 字节普通文件
              <db>.migrate.lock（Go 持久迁移锁）；非 0 字节、错名、符号链接、
              目录形式均拒绝，其他额外/未知文件、伪结构、未知迁移、损坏/截断归档均拒绝。

恢复目标（必须且只能指定一个）:
  -d, --dir, --data-dir <绝对路径>  已存在的目标目录（也可用 NP_DATA_DIR，兼容 NP_DATA）
  -v, --volume <新卷名>             要新建的 Docker 命名卷（也可用 NP_VOLUME）
                                   只写全新卷；已存在（含同名旧卷）一律拒绝，不覆盖

目录恢复选项:
  -c, --container <名字>            仅在容器原本运行时停止它，恢复成功后启动并等待
                                   运行/健康检查；失败时回滚并重启旧容器（NP_CONTAINER）
      --replace-existing, --force   显式允许替换非空目标；目标必须是合法 NectarPush
                                   数据目录，原数据完整保留在工作区 previous/。
                                   未指定时非空目标直接拒绝，绝不自动清空。

命名卷恢复选项:
      --image <镜像>                必填（或 NP_IMAGE）；镜像必须声明数字非 root
                                   UID[:GID]（Config.User），用于写入/校验新卷属主与权限
  命名卷模式拒绝 --replace-existing/--force 与 --container。

数据库身份（应与运行中配置一致）:
      --database-url <URL>          SQLite 配置（也可用环境变量 DATABASE_URL；缺省
                                   file:/data/nectarpush.db）；拒绝远端 mysql/postgres 等
      --expect-name <文件名>        显式预期数据库文件名（须与 DATABASE_URL 一致）

其他:
  -b, --backup <路径>              以选项方式指定备份路径（与位置参数互斥）
  -h, --help                       显示帮助

环境变量: NP_DATA_DIR(兼容 NP_DATA) / NP_VOLUME / NP_BACKUP_SOURCE / NP_CONTAINER /
          NP_IMAGE / DATABASE_URL / PYTHON（解释器，缺省 python3）
退出码: 0 成功；1 校验/恢复失败；2 用法错误
EOF
}

die() { echo "错误：$*" >&2; exit 1; }
usage_die() { echo "错误：$*" >&2; usage >&2; exit 2; }

DATA_DIR="${NP_DATA_DIR:-${NP_DATA:-}}"
VOLUME="${NP_VOLUME:-}"
CONTAINER="${NP_CONTAINER:-}"
IMAGE="${NP_IMAGE:-}"
DATABASE_URL="${DATABASE_URL:-}"
EXPECT_NAME=""
REPLACE_EXISTING=0
BACKUP_OPTION="${NP_BACKUP_SOURCE:-}"
POSITIONAL=""
POSITIONAL_COUNT=0

if [[ -n "${NP_DATA_DIR:-}" && -n "${NP_DATA:-}" && "$NP_DATA_DIR" != "$NP_DATA" ]]; then
  usage_die "NP_DATA_DIR 与旧变量 NP_DATA 同时存在且不一致；请只保留 NP_DATA_DIR"
fi

while [[ $# -gt 0 ]]; do
  case "$1" in
    -d|--dir|--data-dir)
      [[ $# -ge 2 ]] || usage_die "$1 需要参数"
      DATA_DIR="$2"; shift 2 ;;
    -v|--volume)
      [[ $# -ge 2 ]] || usage_die "$1 需要参数"
      VOLUME="$2"; shift 2 ;;
    -c|--container)
      [[ $# -ge 2 ]] || usage_die "$1 需要参数"
      CONTAINER="$2"; shift 2 ;;
    --image)
      [[ $# -ge 2 ]] || usage_die "$1 需要参数"
      IMAGE="$2"; shift 2 ;;
    --database-url)
      [[ $# -ge 2 ]] || usage_die "$1 需要参数"
      DATABASE_URL="$2"; shift 2 ;;
    --expect-name)
      [[ $# -ge 2 ]] || usage_die "$1 需要参数"
      EXPECT_NAME="$2"; shift 2 ;;
    -b|--backup)
      [[ $# -ge 2 ]] || usage_die "$1 需要参数"
      BACKUP_OPTION="$2"; shift 2 ;;
    --replace-existing|--force)
      REPLACE_EXISTING=1; shift ;;
    -h|--help)
      usage; exit 0 ;;
    --)
      shift
      while [[ $# -gt 0 ]]; do
        POSITIONAL_COUNT=$((POSITIONAL_COUNT + 1))
        [[ "$POSITIONAL_COUNT" -le 1 ]] || usage_die "只接受一个备份路径位置参数"
        POSITIONAL="$1"; shift
      done ;;
    -*)
      usage_die "未知选项: $1" ;;
    *)
      POSITIONAL_COUNT=$((POSITIONAL_COUNT + 1))
      [[ "$POSITIONAL_COUNT" -le 1 ]] || usage_die "只接受一个备份路径位置参数"
      POSITIONAL="$1"; shift ;;
  esac
done

if [[ -n "$POSITIONAL" && -n "$BACKUP_OPTION" ]]; then
  usage_die "备份路径只能通过位置参数或 -b/--backup 指定一次"
fi
BACKUP_SOURCE="${POSITIONAL:-$BACKUP_OPTION}"
[[ -n "$BACKUP_SOURCE" ]] || usage_die "必须指定备份路径（位置参数或 -b/--backup）"
[[ -n "$DATA_DIR" || -n "$VOLUME" ]] || usage_die "必须指定恢复目标：-d/--data-dir 或 -v/--volume"
if [[ -n "$DATA_DIR" && -n "$VOLUME" ]]; then
  usage_die "不能同时指定恢复目录（-d/NP_DATA_DIR）与恢复卷（-v/NP_VOLUME）"
fi
[[ -f "$RESTORE_PY" ]] || die "恢复实现缺失：$RESTORE_PY"
command -v "$PYTHON_BIN" >/dev/null 2>&1 || die "未找到 Python 解释器：$PYTHON_BIN"

if [[ -n "$DATA_DIR" ]]; then
  [[ "$DATA_DIR" == /* ]] || usage_die "恢复目标目录必须是绝对路径：$DATA_DIR"
  if [[ -n "$IMAGE" ]]; then
    die "目录恢复不接受 --image"
  fi
  if [[ "$REPLACE_EXISTING" == "1" && -n "$VOLUME" ]]; then
    usage_die "--replace-existing 不能与命名卷模式同时使用"
  fi
else
  if [[ "$REPLACE_EXISTING" == "1" ]]; then
    usage_die "命名卷模式拒绝 --replace-existing/--force；请只恢复到新卷"
  fi
  if [[ -n "$CONTAINER" ]]; then
    usage_die "命名卷模式不接受 --container；请使用新的独立卷并另行切换"
  fi
fi

set -- restore --backup "$BACKUP_SOURCE" "--database-url=$DATABASE_URL"
if [[ -n "$EXPECT_NAME" ]]; then
  set -- "$@" "--expect-name=$EXPECT_NAME"
fi
if [[ -n "$DATA_DIR" ]]; then
  set -- "$@" --data-dir "$DATA_DIR"
  if [[ -n "$CONTAINER" ]]; then
    set -- "$@" --container "$CONTAINER"
  fi
  if [[ "$REPLACE_EXISTING" == "1" ]]; then
    set -- "$@" --replace-existing
  fi
else
  set -- "$@" --volume "$VOLUME"
  if [[ -n "$IMAGE" ]]; then
    set -- "$@" --image "$IMAGE"
  fi
fi

exec "$PYTHON_BIN" -B "$RESTORE_PY" "$@"
