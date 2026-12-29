#!/usr/bin/env bash
#
# Build the remaining parity fixtures that cannot run against a clean seed
# database:
#
#   bash scripts/go-parity/build-fixture-db.sh <kind> <base.db> <out.db>
#
# kinds:
#   options          seed + root password gate cleared + admin user "parity-admin"
#   update           same as options (the update cases log in as parity-admin)
#   me               seed + pinned ServerAddress (otherwise /api/me/push falls
#                    back to each backend's own port and differs by design)
#   messages         seed + root may save messages + fixed channels/messages/
#                    deliveries so every render mode and error branch is exercised
#   webhooks-trigger push fixture + soft-deleted owner + target channel + the five
#                    webhook rows (one per trigger state)
#
# <base.db> is normally the output of scripts/go-parity/seed-db.sh, except for
# webhooks-trigger which takes the output of build-push-fixture.sh.
#
# Recipes: docs/qa-evidence/go-migration/t3.9-t3.10-run.txt §7 (options/update),
# t3.3-run.txt §2 (messages), t3.8-run.txt §0 (webhooks-trigger).
# The messages and webhooks rows are inserted with explicit ids, so the script
# first clears the tables it owns; that keeps it reproducible even if it is
# re-run over its own output. <base.db> is never modified.
#
# Exit 0 = fixture ready; 2 = usage or environment error.
set -uo pipefail

FIXED_TS=1764000000000

usage() {
  sed -n '2,22p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
}

die() {
  echo "[fixture-db] ERROR: $*" >&2
  exit 2
}

if [ "${1:-}" = "-h" ] || [ "${1:-}" = "--help" ]; then
  usage
  exit 0
fi
[ $# -eq 3 ] || { usage; exit 2; }

KIND="$1"
BASE="$2"
OUT="$3"

[ -f "$BASE" ] || die "base database not found: $BASE"
command -v sqlite3 >/dev/null 2>&1 || die "sqlite3 not found"
command -v node >/dev/null 2>&1 || die "node not found"

mkdir -p "$(dirname "$OUT")" || die "cannot create output directory for $OUT"
BASE_ABS="$(cd "$(dirname "$BASE")" && pwd)/$(basename "$BASE")"
OUT_DIR="$(cd "$(dirname "$OUT")" && pwd)"
OUT_ABS="$OUT_DIR/$(basename "$OUT")"
[ "$BASE_ABS" != "$OUT_ABS" ] || die "base and output are the same file: $OUT"

rm -f "$OUT_ABS-wal" "$OUT_ABS-shm"
cp "$BASE_ABS" "$OUT_ABS" || die "cannot copy $BASE_ABS to $OUT_ABS"
[ -f "$BASE_ABS-wal" ] && cp "$BASE_ABS-wal" "$OUT_ABS-wal"
[ -f "$BASE_ABS-shm" ] && cp "$BASE_ABS-shm" "$OUT_ABS-shm"

# A single timestamp keeps the fixtures deterministic and independent of the
# wall clock (parity masks created_at anyway, but explicit values keep diffs
# readable).
apply_sql() {
  sqlite3 "$OUT_ABS" || die "sqlite3 failed on $OUT_ABS"
}

case "$KIND" in
  options|update)
    apply_sql <<SQL
PRAGMA foreign_keys = OFF;

-- A real instance where root already changed the seeded password.
UPDATE "User" SET mustChangePassword = 0 WHERE username = 'root';

-- Second admin so the options/update cases can log in without the password gate.
INSERT INTO "User" (username, displayName, passwordHash, role, status,
                    mustChangePassword, allowSaveMessage, createdAt)
SELECT 'parity-admin', 'Parity Admin', passwordHash, 'admin', 'active', 0, 1, $FIXED_TS
  FROM "User" WHERE username = 'root'
   AND NOT EXISTS (SELECT 1 FROM "User" WHERE username = 'parity-admin');
SQL
    ;;

  me)
    apply_sql <<SQL
PRAGMA foreign_keys = OFF;

-- cases/me.txt pins ServerAddress so /api/me/push does not fall back to each
-- backend's own 127.0.0.1:PORT; the trailing slash also exercises the trim.
INSERT OR REPLACE INTO "Option" (key, value)
  VALUES ('ServerAddress', 'https://push.example.com/');
SQL
    ;;

  messages)
    apply_sql <<SQL
PRAGMA foreign_keys = OFF;

UPDATE "User" SET mustChangePassword = 0, allowSaveMessage = 1 WHERE username = 'root';

-- Fixed channels 1..4: enabled none, disabled none, group, custom.
DELETE FROM "MessageDelivery";
DELETE FROM "Message";
DELETE FROM "Channel";
INSERT INTO "Channel" (id, ownerId, name, type, description, enabled, config, accessToken, createdAt) VALUES
  (1, 1, 'parity-none',   'none',   NULL, 1, '{}',             NULL, $FIXED_TS),
  (2, 1, 'parity-off',    'none',   NULL, 0, '{}',             NULL, $FIXED_TS),
  (3, 1, 'parity-group',  'group',  NULL, 1, '{"other":"1"}',   NULL, $FIXED_TS),
  (4, 1, 'parity-custom', 'custom', NULL, 1, '{}',             NULL, $FIXED_TS);

-- Seven messages covering markdown/code/raw, pending/success/failed, a channel
-- that no longer exists, a group channel and a direct e-mail target.
INSERT INTO "Message" (id, ownerId, uuid, title, description, content, url,
                       channelName, channelType, "to", renderMode, status,
                       channelId, createdAt) VALUES
  (1, 1, '11111111111111111111111111111111', '固定消息一', NULL, '# 第一条', 'https://example.com/one',
       'parity-none', 'none', 'parity-none', 'markdown', 'pending', 1, $FIXED_TS),
  (2, 1, '22222222222222222222222222222222', '固定消息二', NULL, '第二条', NULL,
       'parity-none', 'none', NULL, 'code', 'failed', 1, $FIXED_TS + 1000),
  (3, 1, '33333333333333333333333333333333', '固定消息三', NULL, '第三条', NULL,
       'parity-none', 'none', NULL, 'raw', 'success', 1, $FIXED_TS + 2000),
  (4, 1, '44444444444444444444444444444444', '指定邮箱', NULL, '第四条', NULL,
       'parity-mail', 'email', 'someone@example.com', 'markdown', 'failed', NULL, $FIXED_TS + 3000),
  (5, 1, '55555555555555555555555555555555', '群组', NULL, '第五条', NULL,
       'parity-group', 'group', NULL, 'markdown', 'failed', 3, $FIXED_TS + 4000),
  (6, 1, '66666666666666666666666666666666', '渠道已禁用', NULL, '第六条', NULL,
       'parity-off', 'none', NULL, 'markdown', 'failed', 2, $FIXED_TS + 5000),
  (7, 1, '77777777777777777777777777777777', '原通道已删除', NULL, '第七条', NULL,
       'gone', 'none', NULL, 'markdown', 'failed', NULL, $FIXED_TS + 6000);

-- One delivery per message 2..7; message 1 stays pending with no delivery.
INSERT INTO "MessageDelivery" (id, messageId, channelId, channelName, status, latencyMs, error, createdAt) VALUES
  (1, 2, 1,    'parity-none',  'failed',  5,    'boom', $FIXED_TS + 1000),
  (2, 3, 1,    'parity-none',  'success', 3,    NULL,   $FIXED_TS + 2000),
  (3, 4, NULL, 'parity-mail',  'failed',  NULL, 'boom', $FIXED_TS + 3000),
  (4, 5, 3,    'parity-group', 'failed',  NULL, 'boom', $FIXED_TS + 4000),
  (5, 6, 2,    'parity-off',   'failed',  NULL, 'boom', $FIXED_TS + 5000),
  (6, 7, NULL, 'gone',         'failed',  4,    '原通道已删除，无法重试', $FIXED_TS + 6000);
SQL
    ;;

  webhooks-trigger)
    apply_sql <<SQL
PRAGMA foreign_keys = OFF;

-- Soft-deleted owner: deletedAt is set but the channel and webhook remain.
INSERT INTO "User" (id, username, displayName, passwordHash, role, status, email,
                    defaultChannel, accessToken, mustChangePassword,
                    allowSendEmailToOthers, allowSaveMessage, sessionsRevokedAt,
                    deletedAt, createdAt)
SELECT 4, 'gone', 'Gone', NULL, 'user', 'active', NULL, NULL, NULL, 0, 0, 1, NULL,
       $FIXED_TS, $FIXED_TS
 WHERE NOT EXISTS (SELECT 1 FROM "User" WHERE username = 'gone');

INSERT INTO "Channel" (id, ownerId, name, type, description, enabled, config, accessToken, createdAt)
SELECT 10, 4, 'gone-none', 'none', NULL, 1, '{}', NULL, $FIXED_TS
 WHERE NOT EXISTS (SELECT 1 FROM "Channel" WHERE id = 10);

DELETE FROM "Webhook";
INSERT INTO "Webhook" (id, ownerId, name, link, targetChannel, enabled,
                       extractRule, constructRule, createdAt) VALUES
  (1, 1, 'trig-ok',         '11111111111111111111111111111111', 'np-none',   1,
      '{"repo":"repository.full_name","who":"sender.login"}',
      '{"title":"CI: \$repo","description":"by \$who"}', $FIXED_TS),
  (2, 1, 'trig-disabled',   '22222222222222222222222222222222', 'np-none',   0, '{}', '{"title":"never"}', $FIXED_TS),
  (3, 1, 'trig-chan-off',   '33333333333333333333333333333333', 'off',       1, '{}', '{"title":"x"}',     $FIXED_TS),
  (4, 1, 'trig-chan-gone',  '44444444444444444444444444444444', 'ghost',     1, '{}', '{"title":"x"}',     $FIXED_TS),
  (5, 4, 'trig-owner-gone', '55555555555555555555555555555555', 'gone-none', 1, '{}', '{"title":"x"}',     $FIXED_TS);
SQL
    ;;

  *)
    die "unknown fixture kind: $KIND (want options, update, messages or webhooks-trigger)"
    ;;
esac

# Verify what we built, then fold the WAL back so the file can be copied alone.
fail=0
check() {
  local label="$1" want="$2" got="$3"
  if [ "$want" != "$got" ]; then
    echo "[fixture-db] CHECK FAILED ($KIND): $label want=$want got=$got" >&2
    fail=1
  fi
}

case "$KIND" in
  options|update|me)
    if [ "$KIND" = "me" ]; then
      # The me group drives the forced-password-change loop, so root must still
      # be flagged; only ServerAddress is pinned.
      check "users" "1" "$(sqlite3 "$OUT_ABS" "SELECT count(*) FROM User;")"
      check "root password gate" "1" "$(sqlite3 "$OUT_ABS" "SELECT mustChangePassword FROM User WHERE username='root';")"
      check "ServerAddress" "https://push.example.com/" "$(sqlite3 "$OUT_ABS" "SELECT value FROM Option WHERE key='ServerAddress';")"
    else
      check "users" "2" "$(sqlite3 "$OUT_ABS" "SELECT count(*) FROM User;")"
      check "parity-admin role" "admin" "$(sqlite3 "$OUT_ABS" "SELECT role FROM User WHERE username='parity-admin';")"
      check "parity-admin password gate" "0" "$(sqlite3 "$OUT_ABS" "SELECT mustChangePassword FROM User WHERE username='parity-admin';")"
      check "root password gate" "0" "$(sqlite3 "$OUT_ABS" "SELECT mustChangePassword FROM User WHERE username='root';")"
    fi
    ;;
  messages)
    check "channels" "4" "$(sqlite3 "$OUT_ABS" "SELECT count(*) FROM Channel;")"
    check "messages" "7" "$(sqlite3 "$OUT_ABS" "SELECT count(*) FROM Message;")"
    check "deliveries" "6" "$(sqlite3 "$OUT_ABS" "SELECT count(*) FROM MessageDelivery;")"
    check "root allowSaveMessage" "1" "$(sqlite3 "$OUT_ABS" "SELECT allowSaveMessage FROM User WHERE username='root';")"
    check "root password gate" "0" "$(sqlite3 "$OUT_ABS" "SELECT mustChangePassword FROM User WHERE username='root';")"
    ;;
  webhooks-trigger)
    check "webhooks" "5" "$(sqlite3 "$OUT_ABS" "SELECT count(*) FROM Webhook;")"
    check "gone user" "1" "$(sqlite3 "$OUT_ABS" "SELECT count(*) FROM User WHERE username='gone' AND deletedAt IS NOT NULL;")"
    check "gone-none channel" "1" "$(sqlite3 "$OUT_ABS" "SELECT count(*) FROM Channel WHERE id=10 AND ownerId=4 AND name='gone-none';")"
    check "np-none channel" "1" "$(sqlite3 "$OUT_ABS" "SELECT count(*) FROM Channel WHERE name='np-none';")"
    check "off channel" "1" "$(sqlite3 "$OUT_ABS" "SELECT count(*) FROM Channel WHERE name='off';")"
    ;;
esac

if [ "$fail" -ne 0 ]; then
  echo "[fixture-db] fixture verification failed: $OUT_ABS" >&2
  exit 2
fi

if node --no-warnings -e '
const { DatabaseSync } = require("node:sqlite");
const db = new DatabaseSync(process.argv[1]);
db.exec("PRAGMA wal_checkpoint(TRUNCATE);");
db.close();
' "$OUT_ABS" >/dev/null 2>&1; then
  rm -f "$OUT_ABS-wal" "$OUT_ABS-shm"
else
  echo "[fixture-db] NOTE: WAL checkpoint skipped; keeping sidecars if present" >&2
fi

case "$KIND" in
  messages)
    echo "[fixture-db] wrote $OUT_ABS (kind=$KIND messages=7 deliveries=6 channels=4)"
    ;;
  webhooks-trigger)
    echo "[fixture-db] wrote $OUT_ABS (kind=$KIND webhooks=5, soft-deleted owner + gone-none channel)"
    ;;
  me)
    echo "[fixture-db] wrote $OUT_ABS (kind=$KIND ServerAddress pinned, forced password change intact)"
    ;;
  *)
    echo "[fixture-db] wrote $OUT_ABS (kind=$KIND users=2, parity-admin ready)"
    ;;
esac
exit 0