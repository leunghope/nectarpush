#!/bin/sh
# Run as the test container's entrypoint with an empty, disposable /data tmpfs.
set -eu
test -x /app/np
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
echo "Go image startup, embedded SPA, cache validators and shutdown passed"
