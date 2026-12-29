#!/usr/bin/env bash
# Disposable CI hosts only. Keep both new volumes and the archive for inspection.
set -euo pipefail
umask 077
cd "$(dirname "$0")"
export NP_IMAGE="${1:?请指定本机已构建的 Go 镜像}"
unset NP_CONTAINER
out=$(mktemp -d)
source_volume=$(docker volume create)
restored_volume="np-restore-$source_volume"
echo "备份目录 ${out}，原卷 ${source_volume}，恢复卷 ${restored_volume}"
SESSION_SECRET=$(openssl rand -hex 32)
ENCRYPTION_KEY=$(openssl rand -hex 32)
NP_DRILL_PASSWORD=$(openssl rand -hex 9)
export SESSION_SECRET ENCRYPTION_KEY NP_DRILL_PASSWORD

container=""
trap 'if [[ -n "$container" ]]; then docker stop "$container" >/dev/null; fi' EXIT

check_startup() {
  container=$(docker run -d --network none --cpus 0.5 --memory 512m --pids-limit 128 \
    --health-interval 2s --mount "type=volume,src=$1,dst=/data" \
    -e SESSION_SECRET -e ENCRYPTION_KEY "$NP_IMAGE")
  for _ in {1..30}; do
    state=$(docker inspect -f '{{.State.Status}}/{{.State.Health.Status}}' "$container")
    [[ "$state" == running/starting ]] || break
    sleep 1
  done
  [[ "$state" == running/healthy ]] || { echo "启动失败 $state" >&2; return 1; }
  docker exec "$container" test -s /data/nectarpush.db
  python3 -B check_go_messages.py "$container" "$2" "$out/first-message"
  docker stop -t 15 "$container" >/dev/null
  [[ $(docker inspect -f '{{.State.ExitCode}}' "$container") == 0 ]] || return 1
  container=""
}

checksum() {
  docker run --rm --network none --entrypoint sha256sum \
    --mount "type=volume,src=$1,dst=/data,readonly" "$NP_IMAGE" /data/nectarpush.db
}

check_startup "$source_volume" seed
before=$(checksum "$source_volume")
bash backup.sh -v "$source_volume" -o "$out"
bash restore.sh "$out"/*.tar.gz -v "$restored_volume"
restored=$(checksum "$restored_volume")
[[ -n "$before" && "$before" == "$restored" ]] || { echo "恢复卷校验失败" >&2; exit 1; }
check_startup "$restored_volume" restore
original=$(checksum "$source_volume")
[[ "$before" == "$original" ]] || { echo "原卷发生变化" >&2; exit 1; }
check_startup "$source_volume" rollback
echo "Go 镜像健康检查、停机归档、新卷恢复和原卷回切通过"
