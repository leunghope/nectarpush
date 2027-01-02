#!/usr/bin/env bash
# Disposable fixtures only. The lifecycle manager releases both volumes after the drill.
# Usage: test_go_volume.sh <go-image>
# Verifies named-volume backup/restore and restart persistence with the Go image only.
# The restart phase must serve the same version and account, keep exactly one original message
# (UUID + successful status), and never write/seed a second message. ``rollback`` is not a phase.
set -euo pipefail
umask 077
source "$(dirname "$0")/../scripts/lifecycle.sh"
np_enter drill "$@"
np_lifecycle docker-plan volume
cd "$(dirname "$0")"
export NP_IMAGE="${1:?请指定本机已构建的 Go 镜像}"
unset NP_CONTAINER
# Never inherit operator paths/volume names from the provisioning scripts: this drill only touches
# its own freshly-created disposable volumes and archive directory.
unset NP_DATA_DIR NP_DATA NP_VOLUME NP_BACKUP_SOURCE NP_BACKUP_ROOT NP_BACKUP_DIR DATABASE_URL
if [[ -z "${NP_EXPECTED_VERSION:-}" ]]; then
  NP_EXPECTED_VERSION=$(python3 -c 'import json, pathlib; print(json.loads(pathlib.Path("../package.json").read_text(encoding="utf-8"))["version"])')
fi
[[ -n "$NP_EXPECTED_VERSION" ]] || { echo "无法确定期望镜像版本（设置 NP_EXPECTED_VERSION）" >&2; exit 1; }
export NP_EXPECTED_VERSION
out=$(mktemp -d)
source_volume="np-$NP_RUN_ID-source"
restored_volume="np-$NP_RUN_ID-restored"
docker volume create --label "np.run=$NP_RUN_ID" "$source_volume" >/dev/null
[[ $(docker volume inspect -f '{{index .Labels "np.run"}}' "$source_volume") == "$NP_RUN_ID" ]] || exit 73
echo "备份目录 ${out}，原卷 ${source_volume}，恢复卷 ${restored_volume}，期望版本 ${NP_EXPECTED_VERSION}"
SESSION_SECRET=$(openssl rand -hex 32)
ENCRYPTION_KEY=$(openssl rand -hex 32)
NP_DRILL_PASSWORD=$(openssl rand -hex 9)
export SESSION_SECRET ENCRYPTION_KEY NP_DRILL_PASSWORD

prepare_volume() {
  # Fresh disposable volumes start empty and root-owned. Only this test setup
  # helper assigns the new runtime owner; application containers never run as root.
  docker run --rm --user 0:0 --network none --entrypoint sh \
    --mount "type=volume,src=$1,dst=/data,volume-nocopy" "$NP_IMAGE" -ec \
    'test -z "$(ls -A /data)" && chown 10001:10001 /data && chmod 0750 /data'
}

check_startup() {
  docker volume inspect "$1" >/dev/null
  container=$(docker run -d --label "np.run=$NP_RUN_ID" --name "np-$NP_RUN_ID-$2" --network none --cpus 0.5 --memory 512m --pids-limit 128 \
    --health-interval 2s --mount "type=volume,src=$1,dst=/data" \
    -e SESSION_SECRET -e ENCRYPTION_KEY "$NP_IMAGE")
  for _ in {1..30}; do
    state=$(docker inspect -f '{{.State.Status}}/{{.State.Health.Status}}' "$container")
    [[ "$state" == running/starting ]] || break
    sleep 1
  done
  [[ "$state" == running/healthy ]] || { echo "启动失败 $state" >&2; return 1; }
  [[ "$(docker inspect -f '{{.Config.User}}' "$container")" == 10001:10001 ]] || return 1
  docker exec "$container" sh -ec \
    'test "$(id -u)" = 10001 && test "$(id -g)" = 10001 && test -w /data && test ! -w /app'
  docker exec "$container" test -s /data/nectarpush.db
  python3 -B check_go_messages.py "$container" "$2" "$out/first-message"
  docker stop -t -1 "$container" >/dev/null
  [[ $(docker inspect -f '{{.State.ExitCode}}' "$container") == 0 ]] || return 1
  container=""
}

checksum() {
  docker run --rm --network none --entrypoint sha256sum \
    --mount "type=volume,src=$1,dst=/data,readonly" "$NP_IMAGE" /data/nectarpush.db
}

prepare_volume "$source_volume"
check_startup "$source_volume" seed
before=$(checksum "$source_volume")
bash backup.sh -v "$source_volume" -o "$out"
bash restore.sh "$out"/*.tar.gz -v "$restored_volume" --image "$NP_IMAGE"
restored=$(checksum "$restored_volume")
[[ -n "$before" && "$before" == "$restored" ]] || { echo "恢复卷校验失败" >&2; exit 1; }
check_startup "$restored_volume" restore
original=$(checksum "$source_volume")
[[ "$before" == "$original" ]] || { echo "原卷发生变化" >&2; exit 1; }
# Same version, same account, one surviving message; restart is read-only by contract.
check_startup "$source_volume" restart
echo "Go 镜像非 root 健康检查、停机归档、新卷恢复、原卷保留与同版本重启持久化通过（version ${NP_EXPECTED_VERSION}）"
