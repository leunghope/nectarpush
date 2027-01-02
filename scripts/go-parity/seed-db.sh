#!/usr/bin/env bash
#
# Create a deterministic SQLite seed database with the Go backend only.
#   bash scripts/go-parity/seed-db.sh <out.db> <go-binary>
#
# The binary is required: migration, root account creation, initial login and
# must_change_password=true assertion all run against Go. No Node API/Prisma
# runtime is used. Temporary files and the short-lived Go server are cleaned up.
#
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

usage() {
	echo "usage: bash scripts/go-parity/seed-db.sh <out.db>" >&2
	exit 2
}

[ $# -eq 2 ] || usage
GO_BINARY="$2"
[ -x "$GO_BINARY" ] || { echo "[seed] ERROR: executable Go binary required: $GO_BINARY" >&2; exit 2; }
OUT_ARG="$1"
case "$OUT_ARG" in
-*)
	echo "[seed] ERROR: output path must not start with '-': $OUT_ARG" >&2
	exit 2
	;;
esac

OUT_DIR="$(cd "$(dirname "$OUT_ARG")" 2>/dev/null && pwd)" || {
	echo "[seed] ERROR: output directory does not exist: $(dirname "$OUT_ARG")" >&2
	exit 2
}
OUT="$OUT_DIR/$(basename "$OUT_ARG")"

PORT="${NP_SEED_PORT:-3199}"
BASE="http://127.0.0.1:$PORT"

for tool in curl jq; do
	command -v "$tool" >/dev/null 2>&1 || {
		echo "[seed] ERROR: $tool is required" >&2
		exit 2
	}
done

if lsof -nP -iTCP:"$PORT" -sTCP:LISTEN >/dev/null 2>&1; then
	echo "[seed] ERROR: port $PORT is already in use; refusing to touch it" >&2
	echo "[seed]        override with NP_SEED_PORT=<free port>" >&2
	exit 2
fi

source "$ROOT/scripts/lifecycle.sh"
np_enter parity "$@"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/np-seed.XXXXXX")"
SERVER_PID=""

cleanup() {
  local rc=$?
  trap - EXIT
  if [[ -n "$SERVER_PID" ]]; then
    np_lifecycle stop "$SERVER_PID" || { [[ $rc != 0 ]] || rc=73; }
  fi
  exit "$rc"
}
trap cleanup EXIT
np_exit_signals

DB="$TMP/seed.db"
: >"$DB"

server=("$GO_BINARY")

echo "[seed] starting API on port $PORT once to trigger seedRoot()"
SEED_INTENT=$(np_lifecycle intent api "$PORT") || exit 73
(
	cd "$ROOT" || exit 1
	exec env NODE_ENV=production PORT="$PORT" \
		DATABASE_URL="file:$DB" \
		SESSION_SECRET="np-parity-fixed-session-secret" \
		ENCRYPTION_KEY="np-parity-fixed-encryption-key" \
		TZ=Asia/Shanghai \
		"${server[@]}"
) >"$TMP/server.log" 2>&1 &
SERVER_PID=$!
if ! np_lifecycle track api "$SERVER_PID" "$PORT" --intent "$SEED_INTENT"; then
	np_lifecycle intent-close "$SEED_INTENT" --reason start-failed >/dev/null 2>&1 || true
	exit 73
fi

code=""
for _ in $(seq 1 120); do
	if ! kill -0 "$SERVER_PID" 2>/dev/null; then
		echo "[seed] ERROR: API exited during startup; log tail:" >&2
		tail -20 "$TMP/server.log" >&2
		exit 1
	fi
	code="$(curl -s --max-time 2 -o /dev/null -w '%{http_code}' "$BASE/api/health" || true)"
	[ "$code" = "200" ] && break
	sleep 0.5
done
if [ "$code" != "200" ]; then
	echo "[seed] ERROR: API did not answer 200 on /api/health within 60s; log tail:" >&2
	tail -20 "$TMP/server.log" >&2
	exit 1
fi
echo "[seed] API healthy"

# 权威断言：这个库真的能用 root/123456 登录，且首登强制改密标记为 true。
LOGIN_BODY="$TMP/login.body"
LOGIN_STATUS="$(curl -sS --max-time 15 -X POST "$BASE/api/auth/login" \
	-H 'Accept: application/json' -H 'Content-Type: application/json' \
	--data-raw '{"username":"root","password":"123456"}' \
	-o "$LOGIN_BODY" -w '%{http_code}' 2>>"$TMP/curl.err" || true)"

if [ "$LOGIN_STATUS" != "200" ]; then
	echo "[seed] ERROR: initial login returned $LOGIN_STATUS (expected 200)" >&2
	exit 1
fi
if ! jq -e '.data.must_change_password == true' "$LOGIN_BODY" >/dev/null 2>&1; then
	echo "[seed] ERROR: login succeeded but data.must_change_password != true" >&2
	exit 1
fi
echo "[seed] verified: POST /api/auth/login root/123456 -> 200, must_change_password=true"

echo "[seed] stopping API"
np_lifecycle stop "$SERVER_PID" || exit 73
SERVER_PID=""

# Checkpoint the WAL into a self-contained database when sqlite3 is available.
if command -v sqlite3 >/dev/null 2>&1 && sqlite3 "$DB" "PRAGMA wal_checkpoint(TRUNCATE)" >/dev/null 2>&1; then
	echo "[seed] checkpointed WAL into the main db file"
else
	echo "[seed] WARN: could not checkpoint (sqlite3 unavailable); copying sidecars as well"
fi

for dest in "$OUT" "$OUT-wal" "$OUT-shm"; do
  [[ ! -e "$dest" && ! -L "$dest" ]] || { echo "[seed] output already exists" >&2; exit 2; }
done
cp "$DB" "$OUT" || {
	echo "[seed] ERROR: could not write $OUT" >&2
	exit 1
}
for suffix in "-wal" "-shm"; do
	[ -f "$DB$suffix" ] && cp "$DB$suffix" "$OUT$suffix"
done

echo "[seed] wrote $OUT ($(wc -c <"$OUT" | tr -d ' ') bytes)"
if command -v shasum >/dev/null 2>&1; then
	echo "[seed] sha256 $(shasum -a 256 "$OUT" | awk '{print $1}')"
else
	echo "[seed] sha256 $(sha256sum "$OUT" | awk '{print $1}')"
fi
echo "[seed] done"
exit 0
