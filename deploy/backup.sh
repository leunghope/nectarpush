#!/usr/bin/env bash
# NectarPush 严格备份脚本：只归档经过身份与 SQLite 结构校验的数据，发布前再次校验归档。
#
# 必须显式指定数据来源（不会再根据 deploy/data 是否存在自动猜测）：
#   目录： -d/--data-dir <绝对路径>  [或 NP_DATA_DIR（兼容旧 NP_DATA）]
#   命名卷： -v/--volume <卷名>       [或 NP_VOLUME]
# 必须显式指定输出根目录： -o/--out <绝对路径> [或 NP_BACKUP_ROOT（兼容旧 NP_BACKUP_DIR）]
#
# 目录备份流程：校验源 -> （可选）停容器 -> 稳定快照 -> （可选）恢复容器 -> 打包 -> 校验归档 -> 原子发布。
# 命名卷备份流程：检查卷/镜像/容器 -> （可选）停容器 -> 只读导出 tar -> （可选）恢复容器 -> 严格校验归档 -> 原子发布。
# 失败时不会发布未完成或未通过校验的归档，不会修改源数据。
#
# 用法：
#   bash deploy/backup.sh -d /srv/nectarpush/data -o /var/backups/nectarpush -c nectarpush
#   bash deploy/backup.sh -v nectarpush_data -o /var/backups/nectarpush -c nectarpush --image ghcr.io/leunghope/nectarpush:0.5.0
#   NP_DATA_DIR=/srv/nectarpush/data NP_BACKUP_ROOT=/var/backups/nectarpush bash deploy/backup.sh
set -euo pipefail
umask 077

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
REPO_ROOT="$(cd -- "$SCRIPT_DIR/.." && pwd -P)"
PYTHON_BIN="${PYTHON:-python3}"
CHECK="$SCRIPT_DIR/check_sqlite.py"

usage() {
  cat <<'EOF'
用法: bash deploy/backup.sh [选项]

数据来源（必须且只能指定一个）:
  -d, --data-dir <绝对路径>   要备份的宿主机数据目录（也可用环境变量 NP_DATA_DIR，兼容 NP_DATA）
  -v, --volume <卷名>         要备份的 Docker 命名卷（也可用环境变量 NP_VOLUME）

输出:
  -o, --out <绝对路径>        备份根目录（必填；也可用 NP_BACKUP_ROOT，兼容 NP_BACKUP_DIR）
                              不存在时创建；归档发布为 <out>/nectarpush-<UTC时间>-<pid>.tar.gz

容器与镜像:
  -c, --container <名字>      仅在容器原本运行时停止它，备份后自动启动并等待运行/健康检查；
                              原本已停止则保持停止（也可用 NP_CONTAINER）
      --image <镜像>          命名卷导出所需镜像（含 tar）；也可用 NP_IMAGE，或由 --container 推导

数据库身份:
      --database-url <URL>    预期 SQLite 配置（也可用环境变量 DATABASE_URL；缺省 file:/data/nectarpush.db）
                              拒绝远端 mysql/postgres 等配置；严格核对文件名与数据目录/卷位置
      --expect-name <文件名>  显式预期数据库文件名（须与 DATABASE_URL 一致）

其他:
  -h, --help                  显示帮助

说明:
  * 数据目录与输出目录都必须是绝对路径；输出目录不得位于数据目录内。
  * 数据目录只允许预期 SQLite 数据库、匹配的 -wal/-shm/-journal 侧车文件，以及 0 字节普通文件 <db>.migrate.lock（Go 持久迁移锁）；非 0 字节、错名、符号链接或目录形式均拒绝，不接受其他额外/未知文件。
  * 命名卷在传入 --container 时会停写后导出；未传时请自行确认没有写入者。
  * 本脚本只归档并校验 SQLite 数据文件（含 0 字节迁移锁侧车）；MySQL/PostgreSQL 等远端数据库请使用对应原生逻辑备份。
EOF
}

die() { echo "错误：$*" >&2; exit 1; }
usage_die() { echo "错误：$*" >&2; usage >&2; exit 2; }

# 环境变量默认值（CLI 会覆盖）
DATA_DIR="${NP_DATA_DIR:-${NP_DATA:-}}"
VOLUME="${NP_VOLUME:-}"
OUT_ROOT="${NP_BACKUP_ROOT:-${NP_BACKUP_DIR:-}}"
CONTAINER="${NP_CONTAINER:-}"
IMAGE="${NP_IMAGE:-}"
DATABASE_URL="${DATABASE_URL:-}"
EXPECT_NAME=""

if [[ -n "${NP_DATA_DIR:-}" && -n "${NP_DATA:-}" && "$NP_DATA_DIR" != "$NP_DATA" ]]; then
  usage_die "NP_DATA_DIR 与旧变量 NP_DATA 同时存在且不一致；请只保留 NP_DATA_DIR"
fi
if [[ -n "${NP_BACKUP_ROOT:-}" && -n "${NP_BACKUP_DIR:-}" && "$NP_BACKUP_ROOT" != "$NP_BACKUP_DIR" ]]; then
  usage_die "NP_BACKUP_ROOT 与旧变量 NP_BACKUP_DIR 同时存在且不一致；请只保留 NP_BACKUP_ROOT"
fi

while [[ $# -gt 0 ]]; do
  case "$1" in
    -d|--data-dir|--dir)
      [[ $# -ge 2 ]] || usage_die "$1 需要参数"
      DATA_DIR="$2"; shift 2 ;;
    -v|--volume)
      [[ $# -ge 2 ]] || usage_die "$1 需要参数"
      VOLUME="$2"; shift 2 ;;
    -o|--out|--backup-root)
      [[ $# -ge 2 ]] || usage_die "$1 需要参数"
      OUT_ROOT="$2"; shift 2 ;;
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
    -h|--help)
      usage; exit 0 ;;
    --)
      shift
      [[ $# -eq 0 ]] || usage_die "不接受位置参数：$*"
      ;;
    -*)
      usage_die "未知选项: $1" ;;
    *)
      usage_die "不接受位置参数: $1" ;;
  esac
done

[[ -n "$DATA_DIR" || -n "$VOLUME" ]] || usage_die "必须指定数据来源：-d/--data-dir 或 -v/--volume"
if [[ -n "$DATA_DIR" && -n "$VOLUME" ]]; then
  usage_die "不能同时指定数据目录（-d/NP_DATA_DIR）与数据卷（-v/NP_VOLUME）"
fi
[[ -n "$OUT_ROOT" ]] || usage_die "必须通过 -o/--out 或 NP_BACKUP_ROOT 指定备份输出根目录"
[[ "$OUT_ROOT" == /* ]] || usage_die "备份输出根目录必须是绝对路径：$OUT_ROOT"
command -v "$PYTHON_BIN" >/dev/null 2>&1 || die "未找到 Python 解释器：${PYTHON_BIN}（校验 SQLite 必需）"
[[ -f "$CHECK" ]] || die "校验器缺失：$CHECK"

if [[ -n "$DATA_DIR" ]]; then
  MODE="dir"
  [[ "$DATA_DIR" == /* ]] || usage_die "数据目录必须是绝对路径：$DATA_DIR"
  [[ -d "$DATA_DIR" ]] || die "数据目录不存在：$DATA_DIR"
  [[ ! -L "$DATA_DIR" ]] || die "拒绝把符号链接作为数据目录：$DATA_DIR"
else
  MODE="volume"
  [[ "$VOLUME" =~ ^[A-Za-z0-9][A-Za-z0-9_.-]+$ ]] || usage_die "数据卷名不合法：$VOLUME"
  if [[ -n "$IMAGE" ]]; then
    case "$IMAGE" in
      -*) usage_die "镜像名不合法：$IMAGE" ;;
    esac
  fi
fi
if [[ -n "$CONTAINER" && ! "$CONTAINER" =~ ^[A-Za-z0-9][A-Za-z0-9_.-]*$ ]]; then
  usage_die "容器名不合法：${CONTAINER}（只接受字母、数字、点、下划线和连字符）"
fi

# 输出目录不得位于数据目录内（用真实路径判断，覆盖父目录符号链接与不存在的输出目录）；
# 该检查必须先于 mkdir，避免把输出目录创建进数据目录后才拒绝。
if [[ "$MODE" == "dir" ]]; then
  if "$PYTHON_BIN" -c 'import os,sys
a=os.path.realpath(sys.argv[1]); b=os.path.realpath(sys.argv[2])
sys.exit(0 if b == a or b.startswith(a + os.sep) else 1)' "$DATA_DIR" "$OUT_ROOT"; then
    die "备份输出根目录不能等于或位于数据目录内：$OUT_ROOT"
  fi
fi

# 显式输出目录的元数据检查；创建输出根目录仅发生在这些校验之后。
if [[ -e "$OUT_ROOT" || -L "$OUT_ROOT" ]]; then
  [[ -d "$OUT_ROOT" && ! -L "$OUT_ROOT" ]] || die "备份输出根目录必须是真实目录（不能是文件或符号链接）：$OUT_ROOT"
else
  mkdir -p -- "$OUT_ROOT"
fi
[[ -d "$OUT_ROOT" && ! -L "$OUT_ROOT" ]] || die "无法创建备份输出根目录：$OUT_ROOT"

# 早期协议检查：远端数据库配置在停容器或做任何归档动作之前拒绝。
case "$(printf '%s' "$DATABASE_URL" | tr '[:upper:]' '[:lower:]')" in
  mysql://*|mariadb://*|postgres://*|postgresql://*)
    die "DATABASE_URL 指向远端 MySQL/PostgreSQL；本脚本只归档 SQLite 文件，请改用对应原生逻辑备份" ;;
  file:*|sqlite:*|"") ;;
  *://*)
    die "DATABASE_URL 使用了非 SQLite 协议；拒绝猜测备份目标" ;;
esac

# 完整校验 DATABASE_URL 与 --expect-name 的一致性（不依赖 Python 之外的路径假设）。
"$PYTHON_BIN" -B -c 'import sys
sys.path.insert(0, sys.argv[1])
import check_sqlite
try:
    check_sqlite.resolve_expected_database_name(
        sys.argv[2] if sys.argv[2] else None,
        expect_name=sys.argv[3] if sys.argv[3] else None,
    )
except check_sqlite.CheckError as exc:
    print(f"错误：{exc}", file=sys.stderr)
    sys.exit(1)
' "$SCRIPT_DIR" "$DATABASE_URL" "$EXPECT_NAME" || die "数据库身份配置无效（DATABASE_URL / --expect-name）"

np_check() {
  local np_cmd="$1"
  shift
  if [[ -n "$EXPECT_NAME" ]]; then
    "$PYTHON_BIN" -B "$CHECK" "$np_cmd" "$@" "--database-url=$DATABASE_URL" "--expect-name=$EXPECT_NAME"
  else
    "$PYTHON_BIN" -B "$CHECK" "$np_cmd" "$@" "--database-url=$DATABASE_URL"
  fi
}

STAMP="$(date -u +%Y%m%d-%H%M%S)"
BASE_NAME="nectarpush-$STAMP-$$"
FINAL_NAME="$BASE_NAME.tar.gz"
INDEX=1
while [[ -e "$OUT_ROOT/$FINAL_NAME" ]]; do
  FINAL_NAME="$BASE_NAME-$INDEX.tar.gz"
  INDEX=$((INDEX + 1))
done
FINAL_PATH="$OUT_ROOT/$FINAL_NAME"

WORK=""
RESTART_NEEDED=0

docker_restart_container() {
  if ! command -v docker >/dev/null 2>&1; then
    return 1
  fi
  if ! docker start "$CONTAINER" >/dev/null 2>&1; then
    return 1
  fi
  local i state
  i=1
  while [[ "$i" -le 60 ]]; do
    state="$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}' "$CONTAINER" 2>/dev/null || true)"
    case "$state" in
      healthy|running) return 0 ;;
      starting) sleep 1 ;;
      *) return 1 ;;
    esac
    i=$((i + 1))
  done
  return 1
}

cleanup() {
  local rc=$?
  trap - EXIT
  trap '' HUP INT TERM
  if [[ "$RESTART_NEEDED" == "1" ]]; then
    RESTART_NEEDED=0
    if ! docker_restart_container; then
      echo "错误：备份异常退出后容器 $CONTAINER 未能重新启动，请人工检查" >&2
      if [[ $rc == 0 ]]; then rc=1; fi
    fi
  fi
  if [[ -n "$WORK" && -d "$WORK" ]]; then
    rm -rf -- "$WORK"
  fi
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

stop_container_if_needed() {
  if [[ -z "$CONTAINER" ]]; then
    return 0
  fi
  if ! command -v docker >/dev/null 2>&1; then
    die "指定了 --container 但本机未安装/未找到 docker"
  fi
  if ! docker inspect "$CONTAINER" >/dev/null 2>&1; then
    die "容器不存在或无法访问：$CONTAINER"
  fi
  local state
  state="$(docker inspect -f '{{.State.Running}}' "$CONTAINER")"
  case "$state" in
    true)
      RESTART_NEEDED=1
      if ! docker stop -t -1 "$CONTAINER" >/dev/null; then
        die "停止容器失败：${CONTAINER}（请人工确认容器状态）"
      fi
      echo "已停止容器 $CONTAINER 以保证备份一致性" >&2
      ;;
    false)
      echo "容器 $CONTAINER 原本已停止，保持停止状态" >&2
      ;;
    *)
      die "无法确认容器 $CONTAINER 的运行状态：$state"
      ;;
  esac
}

resume_container_if_needed() {
  if [[ "$RESTART_NEEDED" != "1" ]]; then
    return 0
  fi
  if ! docker_restart_container; then
    RESTART_NEEDED=0
    die "容器 $CONTAINER 未能重新启动（请人工检查容器状态）"
  fi
  RESTART_NEEDED=0
  echo "容器 $CONTAINER 已恢复运行" >&2
}

# 创建工作区（与输出根同文件系统，保证发布 rename 原子）；任何失败都由 trap 清理。
WORK="$(mktemp -d "$OUT_ROOT/.np-backup-XXXXXX")"
chmod 700 "$WORK"

if [[ "$MODE" == "dir" ]]; then
  # 停容器前先做一次严格校验：错误数据目录/错误数据库身份不会导致先停错服务。
  if ! np_check dir "$DATA_DIR" --strict-mount --mode dir >/dev/null; then
    die "数据目录未通过严格校验，拒绝备份（未停止任何服务）"
  fi
  stop_container_if_needed
  if ! np_check snapshot "$DATA_DIR" "$WORK/snapshot" --strict-mount --mode dir >"$WORK/snapshot.json"; then
    die "无法从数据目录创建稳定快照，拒绝备份（数据目录可能正在写入，可配合 --container 停写）"
  fi
  resume_container_if_needed
  if ! np_check pack "$WORK/snapshot" "$WORK/archive.tar.gz" >"$WORK/pack.json"; then
    die "快照打包失败，拒绝发布"
  fi
  if ! np_check archive "$WORK/archive.tar.gz" >"$WORK/archive.json"; then
    die "生成的归档未通过严格校验，拒绝发布"
  fi
else
  command -v docker >/dev/null 2>&1 || die "数据卷备份需要 Docker（本机未找到 docker）"
  if [[ -z "$IMAGE" && -n "$CONTAINER" ]]; then
    docker inspect "$CONTAINER" >/dev/null 2>&1 || die "容器不存在或无法访问：$CONTAINER"
    IMAGE="$(docker inspect -f '{{.Config.Image}}' "$CONTAINER")"
  fi
  [[ -n "$IMAGE" ]] || usage_die "数据卷备份需要 --image 或 NP_IMAGE（或通过 --container 推导镜像）"
  case "$IMAGE" in
    -*) usage_die "镜像名不合法：$IMAGE" ;;
  esac
  docker volume inspect "$VOLUME" >/dev/null 2>&1 || die "数据卷不存在：$VOLUME"
  docker image inspect "$IMAGE" >/dev/null 2>&1 || die "辅助镜像不存在：${IMAGE}（请用 --image/NP_IMAGE 指定含 tar 的镜像）"
  stop_container_if_needed
  # 只有这个一次性导出容器以 root 只读旧卷（旧卷可能仍是 root 属主）；
  # tar 写宿主机标准输出，由宿主机 umask 077 接管，不把输出目录交给 root 容器写。
  if ! docker run --rm --user 0:0 --network none --entrypoint tar \
      -v "$VOLUME:/data:ro" "$IMAGE" czf - -C /data . >"$WORK/archive.tar.gz"; then
    die "导出数据卷失败，拒绝发布"
  fi
  resume_container_if_needed
  if ! np_check archive "$WORK/archive.tar.gz" >"$WORK/archive.json"; then
    die "导出的数据卷归档未通过严格校验，拒绝发布"
  fi
fi

[[ -s "$WORK/archive.tar.gz" ]] || die "归档为空，拒绝发布"
mv -- "$WORK/archive.tar.gz" "$FINAL_PATH"
SIZE="$("$PYTHON_BIN" -c 'import os,sys; print(os.path.getsize(sys.argv[1]))' "$FINAL_PATH")"
SHA="$("$PYTHON_BIN" -c 'import hashlib,sys
h=hashlib.sha256()
with open(sys.argv[1],"rb") as f:
    for chunk in iter(lambda: f.read(1024*1024), b""):
        h.update(chunk)
print(h.hexdigest())' "$FINAL_PATH")"
echo "$FINAL_PATH"
echo "备份完成：${FINAL_PATH}（${SIZE} 字节）"
echo "sha256：$SHA"
