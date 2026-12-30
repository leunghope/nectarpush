#!/bin/sh
# Candidate-image smoke test.
#
# Container mode (CI / designated host):
#   docker run --rm -i --network none \
#     --tmpfs /data:rw,size=64m,uid=10001,gid=10001,mode=0750 \
#     [--read-only --tmpfs /tmp:rw,noexec,nosuid,size=64m] \
#     --entrypoint /bin/sh -e EXPECTED_VERSION=... -e EXPECTED_COMMIT=... \
#     <candidate-image> -s < deploy/test_go_image.sh
# A bare `--tmpfs /data` inherits the image directory owner/mode (root:root
# 0750) and is intentionally not writable by UID 10001; the explicit
# uid/gid/mode options mirror the image and Compose volume permissions.
#
# Host mode (no Docker available): if /app/np is absent this script prints an explicit SKIP for
# the container checks and runs static Dockerfile/compose contract checks instead. It never
# claims the container smoke test passed. Set NP_REQUIRE_CONTAINER=1 to turn that SKIP into a
# hard failure (for CI gates that must have a real candidate container).
set -eu

static_checks() {
  deploy_dir=$1
  dockerfile="$deploy_dir/Dockerfile.go"
  compose="$deploy_dir/docker-compose.yml"
  contains() {
    grep -Fq -- "$2" "$1" || {
      echo "STATIC-FAIL: $1 缺少必需契约：$2" >&2
      return 1
    }
  }
  contains "$dockerfile" 'USER 10001:10001'
  contains "$dockerfile" 'ENTRYPOINT ["/app/np"]'
  contains "$dockerfile" 'chown 10001:10001 /data'
  contains "$dockerfile" 'chmod 0750 /data'
  contains "$dockerfile" 'COPY --from=build --chown=0:0 /out/np /app/np'
  contains "$dockerfile" 'TARGETOS'
  contains "$dockerfile" 'TARGETARCH'
  contains "$dockerfile" 'BUILDPLATFORM'
  contains "$dockerfile" 'EXPOSE 3000'
  contains "$dockerfile" 'HEALTHCHECK'
  contains "$dockerfile" 'TMPDIR=/tmp'
  contains "$compose" 'user: "10001:10001"'
  contains "$compose" 'read_only: true'
  contains "$compose" '127.0.0.1:${NP_PORT:-${PORT:-3000}}:3000'
  contains "$compose" 'SESSION_SECRET: ${SESSION_SECRET:?'
  contains "$compose" 'NP_DATA_DIR:?'
  contains "$compose" 'create_host_path: false'
  contains "$compose" '/tmp:rw,noexec,nosuid,size=64m'
  contains "$compose" 'no-new-privileges:true'
  if grep -Eq '^[[:space:]]*(container_name|network_mode|privileged):' "$compose"; then
    echo "STATIC-FAIL: $compose 不得硬编码 container_name/network_mode/privileged" >&2
    return 1
  fi
}

if [ ! -x /app/np ] || [ ! -d /data ]; then
  if [ "${NP_REQUIRE_CONTAINER:-0}" = 1 ]; then
    echo "FAIL: 需要在候选镜像容器内执行（缺少可执行 /app/np 或 /data）；本机无容器运行环境，拒绝伪通过。" >&2
    exit 2
  fi
  echo "SKIP: 未在候选 Go 镜像容器内执行（找不到 /app/np 与 /data；本机无 Docker 容器运行时），跳过启动/重启冒烟检查。"
  script_dir=""
  case "$0" in
    */*) script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" 2>/dev/null && pwd) || script_dir="" ;;
    *) script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" 2>/dev/null && pwd) || script_dir="" ;;
  esac
  deploy_dir=""
  for candidate in "$script_dir" "$PWD/deploy" "$PWD" "$(dirname -- "$0")/deploy"; do
    if [ -n "$candidate" ] && [ -f "$candidate/Dockerfile.go" ] && [ -f "$candidate/docker-compose.yml" ]; then
      deploy_dir=$(CDPATH= cd -- "$candidate" && pwd)
      break
    fi
  done
  if [ -z "$deploy_dir" ]; then
    echo "FAIL: 无法定位 deploy/Dockerfile.go 与 docker-compose.yml，未执行静态检查。" >&2
    exit 2
  fi
  static_checks "$deploy_dir"
  echo "STATIC-ONLY: Dockerfile/compose 静态契约检查通过；容器冒烟测试未执行，不计为容器验证通过。"
  exit 0
fi

# ---------- candidate container mode ----------
if [ "${EXPECT_READONLY_ROOT:-0}" = 1 ]; then
  awk '$2 == "/" { if ($4 ~ /(^|,)ro(,|$)/) ok = 1 } END { exit ok ? 0 : 1 }' /proc/mounts || {
    echo "根文件系统未按只读挂载" >&2
    exit 1
  }
fi
test -x /app/np
test "$(id -u)" = 10001
test "$(id -g)" = 10001
test -w /data
test ! -w /app
test ! -w /app/np
test ! -e /data/nectarpush.db
for tool in node npm pnpm prisma; do
  if command -v "$tool" >/dev/null; then
    echo "Unexpected runtime tool: $tool" >&2
    exit 1
  fi
done

SESSION_SECRET=$(head -c 32 /dev/urandom | base64)
ENCRYPTION_KEY=$(head -c 32 /dev/urandom | base64)
export SESSION_SECRET ENCRYPTION_KEY
/app/np >/dev/null 2>&1 &
pid=$!
trap 'kill -TERM "$pid" 2>/dev/null || true' EXIT

base=http://127.0.0.1:3000
tries=0
until wget -q -O /dev/null "$base/api/health"; do
  kill -0 "$pid"
  tries=$((tries + 1))
  test "$tries" -lt 20
  sleep 1
done
test -s /data/nectarpush.db
if [ -n "${EXPECTED_VERSION:-}" ]; then
  wget -q -O - "$base/api/version" | grep -Fq "\"version\":\"$EXPECTED_VERSION\""
fi
if [ -n "${EXPECTED_COMMIT:-}" ]; then
  wget -q -O - "$base/api/version" | grep -Fq "\"commit\":\"$EXPECTED_COMMIT\""
fi
page=$(wget -q -O - "$base/")
asset=$(printf '%s\n' "$page" | sed -n 's/.*src="\(\/assets\/[^"]*\.js\)".*/\1/p' | head -n 1)
test -n "$asset"
for path in / "$asset"; do
  headers=$(wget -S -O /dev/null "$base$path" 2>&1)
  printf '%s\n' "$headers" | grep -qi '^[[:space:]]*etag:'
  printf '%s\n' "$headers" | grep -qi '^[[:space:]]*last-modified:'
done
kill -TERM "$pid"
wait "$pid"
trap - EXIT
before=$(sha256sum /data/nectarpush.db | awk '{print $1}')
/app/np >/dev/null 2>&1 &
pid=$!
trap 'kill -TERM "$pid" 2>/dev/null || true' EXIT
tries=0
until wget -q -O /dev/null "$base/api/health"; do
  kill -0 "$pid"
  tries=$((tries + 1))
  test "$tries" -lt 20
  sleep 1
done
if [ -n "${EXPECTED_VERSION:-}" ]; then
  wget -q -O - "$base/api/version" | grep -Fq "\"version\":\"$EXPECTED_VERSION\""
fi
after=$(sha256sum /data/nectarpush.db | awk '{print $1}')
test "$before" = "$after"
kill -TERM "$pid"
wait "$pid"
trap - EXIT
echo "Go non-root image startup, tmpfs restart, embedded SPA, cache validators and shutdown passed"
