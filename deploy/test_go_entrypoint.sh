#!/usr/bin/env bash
# Verify the candidate image's DEFAULT entrypoint (no --entrypoint override):
# the Go binary must be PID 1 and run as 10001:10001 with a read-only root filesystem,
# writable /data (explicit-runtime tmpfs) and /tmp (noexec/nosuid tmpfs).
# The disposable container is removed on exit; no volumes, networks or host paths are created.
# Usage: [EXPECTED_VERSION=...] [EXPECTED_COMMIT=...] bash deploy/test_go_entrypoint.sh <go-image>
set -euo pipefail
image="${1:?请指定候选 Go 镜像}"
if ! command -v docker >/dev/null 2>&1 || ! docker info >/dev/null 2>&1; then
  echo "FAIL: 需要可用的 Docker 运行时执行默认入口 PID 1 检查（不会在无 Docker 的主机伪通过）" >&2
  exit 2
fi
if [[ -z "${EXPECTED_VERSION:-}" ]]; then
  EXPECTED_VERSION=$(python3 -c 'import json, pathlib; print(json.loads(pathlib.Path("package.json").read_text(encoding="utf-8"))["version"])')
fi
expected_commit="${EXPECTED_COMMIT:-}"
name="np-entrypoint-$$-$(od -An -N4 -tx4 /dev/urandom | tr -d ' \n')"
SESSION_SECRET=$(openssl rand -hex 32)
ENCRYPTION_KEY=$(openssl rand -hex 32)
export SESSION_SECRET ENCRYPTION_KEY

cleanup() {
  docker rm -f "$name" >/dev/null 2>&1 || true
}
trap cleanup EXIT

# No --entrypoint override: this uses ENTRYPOINT ["/app/np"] from Dockerfile.go.
docker run -d --name "$name" --network none --read-only \
  --tmpfs /tmp:rw,noexec,nosuid,size=64m \
  --tmpfs /data:rw,size=64m,uid=10001,gid=10001,mode=0750 \
  --health-interval=2s --health-timeout=2s --health-retries=20 --health-start-period=1s \
  -e SESSION_SECRET -e ENCRYPTION_KEY "$image" >/dev/null

tries=0
until docker exec "$name" wget -q -O /dev/null http://127.0.0.1:3000/api/health >/dev/null 2>&1; do
  if [[ "$(docker inspect -f '{{.State.Running}}' "$name")" != "true" ]]; then
    echo "默认入口容器提前退出: $(docker inspect -f '{{.State.Status}}/{{.State.ExitCode}}' "$name")" >&2
    docker logs "$name" >&2 || true
    exit 1
  fi
  tries=$((tries + 1))
  [[ "$tries" -lt 30 ]] || { echo "默认入口容器 30 秒内未通过 HTTP 健康检查" >&2; exit 1; }
  sleep 1
done

state=""
for _ in {1..20}; do
  state=$(docker inspect -f '{{.State.Status}}/{{.State.Health.Status}}' "$name")
  [[ "$state" == "running/healthy" ]] && break
  sleep 1
done
[[ "$state" == "running/healthy" ]] || { echo "默认入口容器未达到 healthy: $state" >&2; exit 1; }

[[ "$(docker inspect -f '{{.Config.User}}' "$name")" == "10001:10001" ]] || {
  echo "镜像默认运行身份不是 10001:10001" >&2
  exit 1
}
[[ "$(docker inspect -f '{{.Config.Entrypoint}}' "$name")" == "[/app/np]" ]] || {
  echo "镜像默认入口不是 /app/np" >&2
  exit 1
}

# Check PID 1, UID/GID, read-only root, writable /data and noexec/nosuid /tmp from inside.
docker exec "$name" sh -ec '
  test "$(id -u)" = 10001
  test "$(id -g)" = 10001
  test -x /app/np
  test -w /data
  test -w /tmp
  test ! -w /app
  test ! -w /app/np
  test "$(cat /proc/1/comm)" = "np"
  test "$(readlink /proc/1/exe)" = "/app/np"
  awk '\''BEGIN{u=0;g=0} /^Uid:/{u=$2} /^Gid:/{g=$2} END{exit (u==10001 && g==10001)?0:1}'\'' /proc/1/status
  awk '\''$2=="/"{if($4 !~ /(^|,)ro(,|$)/) exit 1; found=1} END{exit found?0:1}'\'' /proc/mounts
  awk '\''$2=="/data"{if($4 !~ /(^|,)rw(,|$)/) exit 1; found=1} END{exit found?0:1}'\'' /proc/mounts
  awk '\''$2=="/tmp"{if($4 !~ /(^|,)noexec(,|$)/ || $4 !~ /(^|,)nosuid(,|$)/) exit 1; found=1} END{exit found?0:1}'\'' /proc/mounts
  test -s /data/nectarpush.db
'
version_json=$(docker exec "$name" wget -q -O - http://127.0.0.1:3000/api/version)
printf '%s\n' "$version_json" | grep -Fq "\"version\":\"$EXPECTED_VERSION\""
if [[ -n "$expected_commit" ]]; then
  printf '%s\n' "$version_json" | grep -Fq "\"commit\":\"$expected_commit\""
fi
docker exec "$name" wget -q -O /dev/null http://127.0.0.1:3000/

docker stop -t 15 "$name" >/dev/null
[[ "$(docker inspect -f '{{.State.Status}}/{{.State.ExitCode}}' "$name")" == "exited/0" ]] || {
  echo "默认入口 PID 1 未在 SIGTERM 后以 0 退出" >&2
  exit 1
}
echo "Go 镜像默认入口 PID 1、10001:10001、只读根、/data 与 /tmp 边界、版本/提交与优雅停机通过（version ${EXPECTED_VERSION}）"
