#!/usr/bin/env bash
#
# Build the push parity fixture used by cases/push.txt, push-auth.txt and
# push-query.txt.
#
#   bash scripts/go-parity/build-push-fixture.sh <base.db> <out.db>
#
# <base.db> is normally the output of scripts/go-parity/seed-db.sh. <out.db> is
# a copy of it with the recipe from
# docs/qa-evidence/go-migration/t3.1-wiring-run.txt §1 applied:
#
#   * root.accessToken = ENC("tok-abc-123") under the fixed parity
#     ENCRYPTION_KEY, so Bearer/token cases resolve to root
#   * demo is disabled; "nopersist" exists with allowSaveMessage=0
#   * root owns channel "np-none" (none, enabled) and "off" (none, disabled)
#   * root owns the "邮箱" email channel and defaultChannel=邮箱, so the
#     default-channel case fails deterministically with "邮件服务未配置"
#   * Option SMTPServer/SMTPAccount/SMTPToken are removed, so no case can
#     reach the network or deliver a real e-mail
#
# The original recipe was applied to a baseline database that already had the
# demo user and the email channel. seed-db.sh produces a clean database, so
# those two rows are recreated here (same fields as the recorded baseline
# fixture) instead of relying on UPDATE statements that would silently no-op.
#
# The script never modifies <base.db>. It is safe to re-run: every INSERT is
# guarded by NOT EXISTS, so running it over an already-built fixture is a
# no-op. Exit 0 = fixture ready; 2 = usage or environment error.
set -uo pipefail

ENCRYPTION_KEY="np-parity-fixed-encryption-key"
PUSH_TOKEN="tok-abc-123"
FIXED_CREATED_AT=1764000000000

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"

usage() {
  sed -n '2,10p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
}

die() {
  echo "[push-fixture] ERROR: $*" >&2
  exit 2
}

if [ "${1:-}" = "-h" ] || [ "${1:-}" = "--help" ]; then
  usage
  exit 0
fi
[ $# -eq 2 ] || { usage; exit 2; }

BASE="$1"
OUT="$2"

[ -f "$BASE" ] || die "base database not found: $BASE"
command -v sqlite3 >/dev/null 2>&1 || die "sqlite3 not found"
command -v node >/dev/null 2>&1 || die "node not found"

mkdir -p "$(dirname "$OUT")" || die "cannot create output directory for $OUT"
BASE_ABS="$(cd "$(dirname "$BASE")" && pwd)/$(basename "$BASE")"
OUT_DIR="$(cd "$(dirname "$OUT")" && pwd)"
OUT_ABS="$OUT_DIR/$(basename "$OUT")"
[ "$BASE_ABS" != "$OUT_ABS" ] || die "base and output are the same file: $OUT"

# Fresh copy: drop stale sidecars first so a previous run cannot leak into this
# one, then copy the base and its WAL/SHM sidecars if present.
rm -f "$OUT_ABS-wal" "$OUT_ABS-shm"
cp "$BASE_ABS" "$OUT_ABS" || die "cannot copy $BASE_ABS to $OUT_ABS"
[ -f "$BASE_ABS-wal" ] && cp "$BASE_ABS-wal" "$OUT_ABS-wal"
[ -f "$BASE_ABS-shm" ] && cp "$BASE_ABS-shm" "$OUT_ABS-shm"

# ENC("tok-abc-123") — scrypt(password, "nectarpush-encryption-salt", 32) +
# aes-256-gcm with a fresh 12-byte IV; format iv.tag.ct, all base64.
ENC="$(
  ENCRYPTION_KEY="$ENCRYPTION_KEY" node -e '
const c = require("crypto");
const k = c.scryptSync(process.env.ENCRYPTION_KEY, "nectarpush-encryption-salt", 32);
const iv = c.randomBytes(12);
const e = c.createCipheriv("aes-256-gcm", k, iv);
const ct = Buffer.concat([e.update("tok-abc-123"), e.final()]);
console.log([iv.toString("base64"), e.getAuthTag().toString("base64"), ct.toString("base64")].join("."));
'
)" || die "failed to mint root access token"
[ -n "$ENC" ] || die "empty root access token"

sqlite3 "$OUT_ABS" <<SQL || die "failed to apply push fixture rows"
PRAGMA foreign_keys = OFF;

-- demo: disabled account, used by the 403 branch of push.txt
INSERT INTO "User" (username, displayName, passwordHash, role, status, accessToken,
                    mustChangePassword, allowSendEmailToOthers, allowSaveMessage, createdAt)
SELECT 'demo', 'demo', passwordHash, 'admin', 'disabled', NULL, 0, 0, 1, $FIXED_CREATED_AT
  FROM "User" WHERE username = 'root'
   AND NOT EXISTS (SELECT 1 FROM "User" WHERE username = 'demo');

-- nopersist: active but not allowed to persist messages, used by the async case
INSERT INTO "User" (username, displayName, role, status, accessToken,
                    mustChangePassword, allowSendEmailToOthers, allowSaveMessage, createdAt)
SELECT 'nopersist', 'nopersist', 'user', 'active', NULL, 0, 0, 0, $FIXED_CREATED_AT
 WHERE NOT EXISTS (SELECT 1 FROM "User" WHERE username = 'nopersist');

-- root authenticates with the fixed parity token
UPDATE "User" SET accessToken = '$ENC', defaultChannel = '邮箱' WHERE username = 'root';

-- email channel: present but SMTP options are gone, so delivery fails locally
INSERT INTO "Channel" (ownerId, name, type, description, enabled, config, createdAt)
SELECT id, '邮箱', 'email', '', 1, '{}', $FIXED_CREATED_AT
  FROM "User" WHERE username = 'root'
   AND NOT EXISTS (SELECT 1 FROM "Channel"
                    WHERE name = '邮箱'
                      AND ownerId = (SELECT id FROM "User" WHERE username = 'root'));

INSERT INTO "Channel" (ownerId, name, type, description, enabled, config, createdAt)
SELECT id, 'np-none', 'none', NULL, 1, '{}', $FIXED_CREATED_AT
  FROM "User" WHERE username = 'root'
   AND NOT EXISTS (SELECT 1 FROM "Channel"
                    WHERE name = 'np-none'
                      AND ownerId = (SELECT id FROM "User" WHERE username = 'root'));

INSERT INTO "Channel" (ownerId, name, type, description, enabled, config, createdAt)
SELECT id, 'off', 'none', NULL, 0, '{}', $FIXED_CREATED_AT
  FROM "User" WHERE username = 'root'
   AND NOT EXISTS (SELECT 1 FROM "Channel"
                    WHERE name = 'off'
                      AND ownerId = (SELECT id FROM "User" WHERE username = 'root'));

-- no SMTP credentials: the email channel must fail before touching the network
DELETE FROM "Option" WHERE key IN ('SMTPServer', 'SMTPAccount', 'SMTPToken');
SQL

# Verify the fixture instead of trusting the SQL above.
fail=0
check() {
  local label="$1" want="$2" got="$3"
  if [ "$want" != "$got" ]; then
    echo "[push-fixture] CHECK FAILED: $label want=$want got=$got" >&2
    fail=1
  fi
}

root_tok="$(sqlite3 "$OUT_ABS" "SELECT accessToken FROM User WHERE username='root';")"
demo_status="$(sqlite3 "$OUT_ABS" "SELECT status FROM User WHERE username='demo';")"
nopersist_save="$(sqlite3 "$OUT_ABS" "SELECT allowSaveMessage FROM User WHERE username='nopersist';")"
np_none="$(sqlite3 "$OUT_ABS" "SELECT count(*) FROM Channel WHERE name='np-none' AND enabled=1;")"
off="$(sqlite3 "$OUT_ABS" "SELECT count(*) FROM Channel WHERE name='off' AND enabled=0;")"
email_chan="$(sqlite3 "$OUT_ABS" "SELECT count(*) FROM Channel WHERE name='邮箱' AND type='email';")"
default_chan="$(sqlite3 "$OUT_ABS" "SELECT defaultChannel FROM User WHERE username='root';")"
smtp_opts="$(sqlite3 "$OUT_ABS" "SELECT count(*) FROM Option WHERE key IN ('SMTPServer','SMTPAccount','SMTPToken');")"

check "root.accessToken" "$ENC" "$root_tok"
check "demo.status" "disabled" "$demo_status"
check "nopersist.allowSaveMessage" "0" "$nopersist_save"
check "channel np-none" "1" "$np_none"
check "channel off" "1" "$off"
check "channel 邮箱" "1" "$email_chan"
check "root.defaultChannel" "邮箱" "$default_chan"
check "SMTP options removed" "0" "$smtp_opts"
if [ -z "$root_tok" ]; then
  echo "[push-fixture] CHECK FAILED: root.accessToken is empty" >&2
  fail=1
fi

# The token must decrypt back to tok-abc-123 with the parity key.
if [ -n "$root_tok" ]; then
  ENCRYPTION_KEY="$ENCRYPTION_KEY" node -e '
const c = require("crypto");
const k = c.scryptSync(process.env.ENCRYPTION_KEY, "nectarpush-encryption-salt", 32);
const [iv, tag, ct] = process.argv[1].split(".").map((s) => Buffer.from(s, "base64"));
const d = c.createDecipheriv("aes-256-gcm", k, iv);
d.setAuthTag(tag);
const out = Buffer.concat([d.update(ct), d.final()]).toString("utf8");
if (out !== "tok-abc-123") {
  console.error("[push-fixture] CHECK FAILED: token decrypts to " + JSON.stringify(out));
  process.exit(1);
}
' "$root_tok" || fail=1
fi

if [ "$fail" -ne 0 ]; then
  echo "[push-fixture] fixture verification failed: $OUT_ABS" >&2
  exit 2
fi

# Fold the WAL back into the main file so <out.db> can be copied by itself,
# then drop the sidecars. Mirrors scripts/go-parity/seed-db.sh.
if node --no-warnings -e '
const { DatabaseSync } = require("node:sqlite");
const db = new DatabaseSync(process.argv[1]);
db.exec("PRAGMA wal_checkpoint(TRUNCATE);");
db.close();
' "$OUT_ABS" >/dev/null 2>&1; then
  rm -f "$OUT_ABS-wal" "$OUT_ABS-shm"
else
  echo "[push-fixture] NOTE: WAL checkpoint skipped; keeping sidecars if present" >&2
fi

users="$(sqlite3 "$OUT_ABS" "SELECT count(*) FROM User;")"
channels="$(sqlite3 "$OUT_ABS" "SELECT count(*) FROM Channel;")"
echo "[push-fixture] wrote $OUT_ABS (users=$users channels=$channels)"
echo "[push-fixture] root.accessToken length=${#root_tok}, demo=disabled, nopersist.allowSaveMessage=0, SMTP options removed"
exit 0