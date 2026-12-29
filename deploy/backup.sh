#!/usr/bin/env bash
# NectarPush 备份脚本：把 SQLite 数据打成 tar.gz。
#
# 支持两种数据落盘方式：
#   1. 宿主机目录（compose 默认，./data 绑定挂载）——直接在宿主机 tar，无需辅助镜像；
#   2. Docker 命名卷（旧部署）——用辅助镜像 tar。
# 脚本按「显式 -v / -d」→「deploy/data 是否存在」的顺序自动判断。
#
# 镜像里没有 sqlite3 CLI，无法在线执行 `.backup`；因此这里采用
# 「短暂停机 + 归档」的方式，确保备份是崩溃一致的。默认不停容器，
# 只有在传入 -c/--container 或 NP_CONTAINER 时才停服。
#
# 用法：
#   deploy/backup.sh -c nectarpush
#   deploy/backup.sh -d /path/to/data -o /var/backups
#   deploy/backup.sh -v deploy_nectarpush-data -o /var/backups
set -euo pipefail
umask 077

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

VOLUME="${NP_VOLUME:-deploy_nectarpush-data}"
DATA_DIR="${NP_DATA:-$REPO_ROOT/deploy/data}"
MODE=""            # volume | dir，解析参数后确定
OUT="${NP_BACKUP_DIR:-$REPO_ROOT/backups}"
CONTAINER="${NP_CONTAINER:-}"
IMAGE="${NP_IMAGE:-deploy-nectarpush:latest}"

usage() {
  cat <<'EOF'
用法: deploy/backup.sh [选项]

  -d, --dir <目录>        要备份的宿主机数据目录（默认 <repo>/deploy/data）
  -v, --volume <名字>     要备份的 Docker 数据卷（旧的卷部署方式）
  -o, --out <目录>        归档输出目录（默认 <repo>/backups）
  -c, --container <名字>  先停止该容器再归档，结束后自动启动（推荐）
      --no-stop           不停容器（仅在实例已停止时使用）
  -h, --help              显示帮助

默认行为：给定 -d 或存在 <repo>/deploy/data 时按目录备份，否则按数据卷备份。
环境变量：NP_DATA / NP_VOLUME / NP_BACKUP_DIR / NP_CONTAINER / NP_IMAGE
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    -d|--dir) DATA_DIR="${2:?}"; MODE=dir; shift 2 ;;
    -v|--volume) VOLUME="${2:?}"; MODE=volume; shift 2 ;;
    -o|--out) OUT="${2:?}"; shift 2 ;;
    -c|--container) CONTAINER="${2:?}"; shift 2 ;;
    --no-stop) CONTAINER=""; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "未知参数: $1" >&2; usage >&2; exit 2 ;;
  esac
done

if [[ -z "$MODE" ]]; then
  if [[ -d "$DATA_DIR" ]]; then MODE=dir; else MODE=volume; fi
fi

if [[ "$MODE" == volume ]]; then
  docker volume inspect "$VOLUME" >/dev/null 2>&1 || {
    echo "错误：数据卷 $VOLUME 不存在" >&2
    exit 1
  }
  docker image inspect "$IMAGE" >/dev/null 2>&1 || {
    echo "错误：辅助镜像 $IMAGE 不存在（用 NP_IMAGE 指定一个含 tar 的镜像）" >&2
    exit 1
  }
else
  [[ -d "$DATA_DIR" ]] || {
    echo "错误：数据目录 $DATA_DIR 不存在" >&2
    exit 1
  }
  command -v tar >/dev/null 2>&1 || {
    echo "错误：宿主机没有 tar 命令" >&2
    exit 1
  }
fi

if [[ "$MODE" == dir ]]; then
  DATA_DIR="$(cd "$DATA_DIR" && pwd -P)"
  [[ "$DATA_DIR" != / ]] || { echo "拒绝备份根目录" >&2; exit 1; }
fi
mkdir -p "$OUT"
OUT="$(cd "$OUT" && pwd -P)"
if [[ "$MODE" == dir && "$OUT/" == "$DATA_DIR/"* ]]; then
  echo "归档目录不能位于数据目录内" >&2
  exit 1
fi
STAMP="$(date +%Y%m%d-%H%M%S)"
NAME="nectarpush-$STAMP-$$.tar.gz"
ARCHIVE="$OUT/$NAME"
PARTIAL="$ARCHIVE.partial"
[[ ! -e "$ARCHIVE" && ! -e "$PARTIAL" ]] || exit 1

restart_container() {
  local code=$?
  trap - EXIT
  if ! docker start "$CONTAINER" >/dev/null; then
    echo "启动容器失败，请手动检查 $CONTAINER" >&2
    exit 1
  fi
  local state
  for _ in {1..60}; do
    state="$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}' "$CONTAINER")"
    case "$state" in
      healthy|running) echo "容器已启动 $CONTAINER"; return "$code" ;;
      starting) sleep 1 ;;
      *) break ;;
    esac
  done
  echo "容器未通过启动检查 $CONTAINER" >&2
  exit 1
}

if [[ -n "$CONTAINER" ]]; then
  state="$(docker inspect -f '{{.State.Running}}' "$CONTAINER")"
  case "$state" in
    true)
      docker stop "$CONTAINER" >/dev/null
      trap restart_container EXIT
      ;;
    false) echo "容器原已停止，保持停止状态" ;;
    *) echo "容器状态未知" >&2; exit 1 ;;
  esac
fi

if [[ "$MODE" == dir ]]; then
  echo "归档数据目录 $DATA_DIR -> $ARCHIVE ..."
  COPYFILE_DISABLE=1 tar czf "$PARTIAL" -C "$DATA_DIR" .
else
  echo "归档数据卷 $VOLUME -> $ARCHIVE ..."
  # 必须覆盖 ENTRYPOINT：应用镜像的入口脚本会先跑迁移再启动 API，
  # 否则 tar 命令会被忽略、辅助容器变成第二个 API 实例。
  docker run --rm --entrypoint tar \
    -v "$VOLUME":/data:ro \
    -v "$OUT":/backup \
    "$IMAGE" \
    czf "/backup/$NAME.partial" -C /data .
fi

tar tzf "$PARTIAL" >/dev/null
mv "$PARTIAL" "$ARCHIVE"
SIZE="$(du -h "$ARCHIVE" | awk '{print $1}')"
if command -v sha256sum >/dev/null 2>&1; then
  SHA="$(sha256sum "$ARCHIVE" | awk '{print $1}')"
else
  SHA="$(shasum -a 256 "$ARCHIVE" | awk '{print $1}')"
fi

echo "归档已就绪：${ARCHIVE}（${SIZE}）"
echo "sha256：$SHA"