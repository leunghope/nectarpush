#!/usr/bin/env bash
# NectarPush 恢复脚本：把 backup.sh 产出的 tar.gz 解回数据目录或数据卷。
#
# 目录模式先在同一文件系统验证副本，保留旧目录。命名卷只恢复到新卷，切换挂载由运维人员完成。
#
# 用法：
#   deploy/restore.sh backups/xxx.tar.gz -v nectarpush-restore-01
#   deploy/restore.sh backups/xxx.tar.gz -d /path/to/data -c nectarpush --force
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
VOLUME="${NP_VOLUME:-}"
DATA_DIR="${NP_DATA:-$REPO_ROOT/deploy/data}"
MODE=""            # volume | dir，解析参数后确定
CONTAINER="${NP_CONTAINER:-}"
IMAGE="${NP_IMAGE:-deploy-nectarpush:latest}"
FORCE=0
ARCHIVE=""

usage() {
  cat <<'EOF'
用法: deploy/restore.sh <归档.tar.gz> [选项]

  -d, --dir <目录>        恢复目标宿主机目录（默认 <repo>/deploy/data）
  -v, --volume <名字>     新 Docker 卷名（拒绝复用已有卷）
  -c, --container <名字>  仅目录模式，恢复前后停止/启动的容器
      --force             仅目录模式，允许替换非空目录并保留原副本
  -h, --help              显示帮助

默认行为：给定 -d 或存在 <repo>/deploy/data 时按目录恢复，否则需用 -v 或 NP_VOLUME 指定新卷名。
环境变量：NP_DATA / NP_VOLUME / NP_CONTAINER / NP_IMAGE
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    -d|--dir|-v|--volume)
      [[ -z "$MODE" ]] || { echo "错误：只能指定一个恢复目标" >&2; exit 2; }
      case "$1" in
        -d|--dir) DATA_DIR="${2:?}"; MODE=dir; shift 2 ;;
        -v|--volume) VOLUME="${2:?}"; MODE=volume; shift 2 ;;
      esac ;;
    -c|--container) CONTAINER="${2:?}"; shift 2 ;;
    --force) FORCE=1; shift ;;
    -h|--help) usage; exit 0 ;;
    -*) echo "未知参数: $1" >&2; usage >&2; exit 2 ;;
    *)
      [[ -z "$ARCHIVE" ]] || { echo "错误：只能指定一个归档" >&2; exit 2; }
      ARCHIVE="$1"; shift ;;
  esac
done

if [[ -z "$MODE" ]]; then
  if [[ -d "$DATA_DIR" ]]; then MODE=dir; else MODE=volume; fi
fi

[[ -n "$ARCHIVE" ]] || { echo "错误：缺少归档路径" >&2; usage >&2; exit 2; }
[[ -f "$ARCHIVE" ]] || { echo "错误：归档不存在：$ARCHIVE" >&2; exit 1; }

if [[ "$MODE" == dir ]]; then
  options=("$ARCHIVE" "$DATA_DIR")
  if [[ -n "$CONTAINER" ]]; then options+=(--container "$CONTAINER"); fi
  if [[ "$FORCE" == 1 ]]; then options+=(--force); fi
  exec python3 -B "$REPO_ROOT/deploy/restore_directory.py" "${options[@]}"
fi

if [[ "$FORCE" == 1 || -n "$CONTAINER" ]]; then
  echo "错误：命名卷恢复不允许 --force 或 -c，请取消 NP_CONTAINER 并在验收后手动切换挂载" >&2
  exit 2
fi
exec python3 -B "$REPO_ROOT/deploy/restore_directory.py" "$ARCHIVE" --volume "$VOLUME" --image "$IMAGE"
