#!/usr/bin/env bash
#
# 生成可登录的临时种子库。默认使用 Node，独立回放由 Go 自行迁移和初始化。
# 把 seed 后的库文件复制到 <out.db>，供登录类对拍使用。
#
#   bash scripts/go-parity/seed-db.sh <out.db>
#
# ⚠️ 基线库 /tmp/np-baseline.db 的 root 口令不是 123456（被人工改过），
#    登录类对拍必须用本脚本产出的库。
#
# 为什么需要它：apps/api/src/prisma/seed.service.ts 的 OnModuleInit 在
# 「库里没有任何 root 用户」时自动创建 root / 123456 且
# mustChangePassword=true。基线库早就被改过口令，只有从空库起一次，
# 才能拿到口令确定的账号。两边对拍时 Node 与 Go 各用这个库的独立副本，
# 于是「同一个账号、同一个口令」在两个后端上都成立。
#
# 流程：
#   1. 在临时目录里 touch 一个空库，用 Prisma CLI 应用全部迁移（Node 启动
#      本身不跑迁移，空库必须先 migrate deploy，否则 seed 写表会失败）。
#   2. 用端口 3199 启动 apps/api/dist/main.js 一次，等 /api/health 200；
#      启动过程中 seedRoot() 建好 root 账号。
#   3. 用 root/123456 调一次 POST /api/auth/login，断言 200 且
#      must_change_password=true——这是「该库确实可用」的唯一权威判据。
#   4. 停掉 Node，把库 checkpoint 成单文件，再连同 -wal/-shm 一起复制到
#      <out.db>（已存在的同名文件会被覆盖）。
#   5. 打印产物路径、大小与 sha256。
#
# 端口用 NP_SEED_PORT 覆盖（默认 3199）。端口被占用则退出 2，绝不 kill
# 别人的进程。无论成功、失败还是被 Ctrl-C，本脚本启动的服务都会被
# kill，临时目录都会被清理。
#
# 退出码：0 = 产物可用；1 = seed/登录断言失败；2 = 用法或环境问题
# （参数错误、缺 dist、迁移失败、端口占用、Node 起不来）。
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

usage() {
	echo "usage: bash scripts/go-parity/seed-db.sh <out.db>" >&2
	exit 2
}

[ $# -eq 1 ] || [ $# -eq 2 ] || usage
# Replay uses the Go binary built by go-parity-all.sh for migration and seed.
GO_BINARY="${2:-}"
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

for tool in node curl jq; do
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

TMP="$(mktemp -d "${TMPDIR:-/tmp}/np-seed.XXXXXX")"
SERVER_PID=""

stop_pid() {
	local pid="$1"
	[ -n "$pid" ] || return 0
	kill "$pid" 2>/dev/null || true
	local i
	for i in $(seq 1 40); do
		kill -0 "$pid" 2>/dev/null || return 0
		sleep 0.25
	done
	kill -9 "$pid" 2>/dev/null || true
}

cleanup() {
	stop_pid "$SERVER_PID"
	if [ "${NP_SEED_KEEP:-0}" = "1" ]; then
		echo "[seed] NP_SEED_KEEP=1 — keeping temp dir: $TMP" >&2
	else
		rm -rf "$TMP"
	fi
}
trap cleanup EXIT INT TERM

DB="$TMP/seed.db"
: >"$DB"

if [ -n "$GO_BINARY" ]; then
	[ -x "$GO_BINARY" ] || exit 2
	server=("$GO_BINARY")
else
	server=(node apps/api/dist/main.js)
	PRISMA="$ROOT/apps/api/node_modules/.bin/prisma"
	[ -x "$PRISMA" ] || {
		echo "[seed] ERROR: prisma CLI not found at $PRISMA (run pnpm install)" >&2
		exit 2
	}
	if [ ! -f "$ROOT/apps/api/dist/main.js" ]; then
		echo "[seed] Node dist missing; building with: pnpm --filter api build"
		(cd "$ROOT" && pnpm --filter api build) || {
			echo "[seed] ERROR: pnpm --filter api build failed" >&2
			exit 2
		}
	fi

	echo "[seed] applying migrations to an empty db"
	if ! (cd "$ROOT" && DATABASE_URL="file:$DB" "$PRISMA" migrate deploy \
		--schema "$ROOT/apps/api/prisma/schema.prisma") >"$TMP/migrate.log" 2>&1; then
		echo "[seed] ERROR: prisma migrate deploy failed; log tail:" >&2
		tail -20 "$TMP/migrate.log" >&2
		exit 2
	fi
	tail -3 "$TMP/migrate.log"
fi

echo "[seed] starting API on port $PORT once to trigger seedRoot()"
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
stop_pid "$SERVER_PID"
SERVER_PID=""

# Checkpoint the WAL into the main file when node:sqlite is available, so the
# artifact is a self-contained .db (sidecars are copied too, when present).
if node --no-warnings -e '
	const { DatabaseSync } = require("node:sqlite");
	const db = new DatabaseSync(process.argv[1]);
	db.exec("PRAGMA wal_checkpoint(TRUNCATE)");
	db.close();
' "$DB" >/dev/null 2>&1; then
	echo "[seed] checkpointed WAL into the main db file"
else
	echo "[seed] WARN: could not checkpoint (node:sqlite unavailable); copying sidecars as well"
fi

rm -f "$OUT" "$OUT-wal" "$OUT-shm"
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
