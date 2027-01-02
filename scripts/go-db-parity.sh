#!/usr/bin/env bash
#
# Node ↔ Go SQLite data-layer parity harness (Stage 1 / T1.5).
#
#   bash scripts/go-db-parity.sh <db-file>
#
# Proves that the same .db file reads identically through the two stacks that
# will coexist during the migration:
#   * Node side: node:sqlite (the runtime Prisma uses), script embedded below;
#   * Go side:   apps/api-go/cmd/dbdump (modernc.org/sqlite, read-only).
#
# Both sides dump the SAME byte-identical copy of the database:
#   - the copy (and -wal/-shm sidecars) is made in a temp dir;
#   - the copy's journal is normalized to DELETE so the read-only Go open needs
#     no write access to -shm (the original file is never touched);
#   - node:sqlite writes the reference JSON, cmd/dbdump writes the Go JSON;
#   - both are canonicalized with `jq -S` (key order, formatting, number
#     spelling) and diffed.
#
# What "same" means (keep in sync with cmd/dbdump/main.go):
#   * tables come from sqlite_master (`type='table' AND name NOT LIKE 'sqlite_%'`),
#     so a table missing on the Go side is a diff, not a silent skip;
#   * columns follow PRAGMA table_info order; rows are ordered by the full
#     primary key ascending, or by rowid when the table has no explicit PK;
#   * INTEGER values stay JSON numbers (int64 digits; Prisma DateTime columns
#     are INTEGER milliseconds and are NOT reformatted or quoted), REAL stays a
#     number, NULL stays null, TEXT stays UTF-8 (Chinese/emoji unescaped);
#   * BLOB becomes {"$blob":"<base64>"} on both sides (JSON has no bytes);
#   * DATE/DATETIME/TIMESTAMP-declared columns keep their storage class on both
#     sides (the Go driver would otherwise coerce parseable TEXT to time.Time).
#
# Exit codes: 0 = empty diff; 1 = diff (only line count + SHA-256 written to
# docs/qa-evidence/go-migration/db-parity-<timestamp>.txt; raw diff is withheld);
# 2 = usage/setup/tool failure (missing db, missing node/jq/go, dump or
# normalization error).
#
# NP_DB_PARITY_KEEP=1 is an opt-in private debug copy. It is refused in CI and
# requires NP_DB_PARITY_DEBUG_DIR to name an existing absolute mode-0700
# directory owned by this user, outside the repository and evidence directory.
# The caller owns deletion of the kept copy; the default temp copy is removed
# with the managed run's work directory. Raw diff output additionally requires
# NP_DB_PARITY_SHOW_DIFF=1 outside CI.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
EVIDENCE_DIR="$ROOT/docs/qa-evidence/go-migration"

usage() {
	echo "usage: bash scripts/go-db-parity.sh <db-file>" >&2
	exit 2
}

[ $# -eq 1 ] || usage
DB_ARG="$1"

if [ ! -f "$DB_ARG" ]; then
	echo "[db-parity] ERROR: db file not found: $DB_ARG" >&2
	exit 2
fi
DB="$(cd "$(dirname "$DB_ARG")" && pwd)/$(basename "$DB_ARG")"

for tool in node jq; do
	if ! command -v "$tool" >/dev/null 2>&1; then
		echo "[db-parity] ERROR: $tool is required" >&2
		exit 2
	fi
done
if ! command -v go >/dev/null 2>&1; then
	echo "[db-parity] ERROR: go is required" >&2
	exit 2
fi

source "$ROOT/scripts/lifecycle.sh"
np_enter parity "$@"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/np-db-parity.XXXXXX")"
KEEP="${NP_DB_PARITY_KEEP:-0}"
SHOW_DIFF="${NP_DB_PARITY_SHOW_DIFF:-0}"

if [[ "$KEEP" != 0 && "$KEEP" != 1 ]]; then
	echo "[db-parity] ERROR: NP_DB_PARITY_KEEP must be 0 or 1" >&2
	exit 2
fi
if [[ "$KEEP" == 1 ]]; then
  if [[ "${NP_ENVIRONMENT:-local}" == "ci" || -n "${CI:-}" ]]; then
    echo "[db-parity] ERROR: NP_DB_PARITY_KEEP=1 is refused in CI" >&2
    exit 2
  fi
  DEBUG_DIR="${NP_DB_PARITY_DEBUG_DIR:-}"
  if [[ -z "$DEBUG_DIR" || "$DEBUG_DIR" != /* || ! -d "$DEBUG_DIR" || -L "$DEBUG_DIR" ]]; then
    echo "[db-parity] ERROR: NP_DB_PARITY_KEEP=1 requires an existing absolute NP_DB_PARITY_DEBUG_DIR" >&2
    exit 2
  fi
  debug_real="$(cd "$DEBUG_DIR" && pwd -P)" || exit 2
  case "$debug_real/" in
    "$ROOT/"*|"${NP_RUN_EVIDENCE%/}/"*)
      echo "[db-parity] ERROR: NP_DB_PARITY_DEBUG_DIR must be outside the repository and evidence directory" >&2
      exit 2
      ;;
  esac
  if ! python3 -B - "$debug_real" <<'PY'
import os, stat, sys
st = os.stat(sys.argv[1])
if not stat.S_ISDIR(st.st_mode) or st.st_uid != os.getuid() or st.st_mode & 0o077:
    raise SystemExit(1)
PY
  then
    echo "[db-parity] ERROR: NP_DB_PARITY_DEBUG_DIR must be mode 0700 and owned by the current user" >&2
    exit 2
  fi
  rm -rf -- "$TMP"
  TMP="$(mktemp -d "$debug_real/np-db-parity.XXXXXX")" || exit 2
  chmod 700 "$TMP"
  echo "[db-parity] WARNING: retaining private debug copy (db copy + raw JSON); you own its deletion: $TMP" >&2
fi
np_exit_signals

# node:sqlite is behind --experimental-sqlite on Node 22.5–23.3 and unflagged
# from 23.4 on. Probe instead of assuming, and keep the flag in a string rather
# than an array so the script also runs under macOS /bin/bash 3.2 with `set -u`.
NODE_SQLITE_FLAG=""
if node --experimental-sqlite -e 'require("node:sqlite")' >/dev/null 2>&1; then
	NODE_SQLITE_FLAG="--experimental-sqlite"
elif ! node -e 'require("node:sqlite")' >/dev/null 2>&1; then
	echo "[db-parity] ERROR: this Node has no usable node:sqlite (need >= 22.5)" >&2
	node --version >&2 || true
	exit 2
fi

# Copy the database plus any WAL sidecars. The source file is never opened.
for suffix in "" "-wal" "-shm"; do
	if [ -f "$DB$suffix" ]; then
		cp "$DB$suffix" "$TMP/parity.db$suffix"
	fi
done

# ---------------------------------------------------------------------------
# Normalize the copy: fold a WAL into the main file and switch to rollback
# journal so a read-only open cannot need to create -shm/-wal.
# ---------------------------------------------------------------------------
cat >"$TMP/prepare.mjs" <<'NODE'
import { DatabaseSync } from 'node:sqlite';

const db = new DatabaseSync(process.argv[2]);
try {
	db.exec('PRAGMA wal_checkpoint(TRUNCATE)');
	db.exec('PRAGMA journal_mode=DELETE');
} finally {
	db.close();
}
NODE

if ! node $NODE_SQLITE_FLAG "$TMP/prepare.mjs" "$TMP/parity.db" >"$TMP/prepare.log" 2>&1; then
	echo "[db-parity] ERROR: could not prepare the temp database copy:" >&2
	cat "$TMP/prepare.log" >&2
	exit 2
fi
rm -f "$TMP/parity.db-wal" "$TMP/parity.db-shm"

# ---------------------------------------------------------------------------
# Node reference dump (node:sqlite). Mirrors cmd/dbdump/main.go exactly:
# same table discovery, same column order, same ORDER BY, same value mapping.
# ---------------------------------------------------------------------------
cat >"$TMP/nodedump.mjs" <<'NODE'
import { DatabaseSync } from 'node:sqlite';

const dbPath = process.argv[2];
if (!dbPath) {
	console.error('nodedump: usage: nodedump.mjs <db-file>');
	process.exit(1);
}

const quoteIdent = (name) => '"' + String(name).replaceAll('"', '""') + '"';
const isDateTimeDecl = (declType) =>
	['DATE', 'DATETIME', 'TIMESTAMP'].includes(String(declType || '').trim().toUpperCase());

// JSON has no byte type: emit the same {"$blob":"<base64>"} marker as the Go
// side instead of JSON.stringify's {"0":..} array-like output.
class BlobValue {
	constructor(base64) {
		this.base64 = base64;
	}
}

function normalizeValue(columnName, value) {
	if (value === null || value === undefined) return null;
	if (typeof value === 'bigint') return value; // serializer emits raw digits
	if (typeof value === 'number') {
		if (!Number.isFinite(value)) {
			throw new Error(`column ${columnName}: REAL value ${value} cannot be represented in JSON`);
		}
		return value;
	}
	if (typeof value === 'string') return value;
	if (value instanceof Uint8Array) return new BlobValue(Buffer.from(value).toString('base64'));
	throw new Error(`column ${columnName}: unsupported value type ${Object.prototype.toString.call(value)}`);
}

// Custom serializer so BIGINT is written as an unquoted JSON number with all
// digits (JSON.stringify would either throw or round it), while strings/keys
// keep JSON.stringify's correct escaping.
function stringify(value) {
	if (value === null || value === undefined) return 'null';
	const t = typeof value;
	if (t === 'bigint') return value.toString();
	if (t === 'string' || t === 'number' || t === 'boolean') return JSON.stringify(value);
	if (value instanceof BlobValue) return '{"$blob":' + JSON.stringify(value.base64) + '}';
	if (Array.isArray(value)) return '[' + value.map(stringify).join(',') + ']';
	if (t === 'object') {
		const keys = Object.keys(value);
		return '{' + keys.map((k) => JSON.stringify(k) + ':' + stringify(value[k])).join(',') + '}';
	}
	throw new Error(`unsupported JSON value type: ${t}`);
}

function dump(dbPath) {
	const db = new DatabaseSync(dbPath, { readOnly: true });
	try {
		const tableNames = db
			.prepare("SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
			.all()
			.map((row) => row.name);

		const tables = {};
		for (const table of tableNames) {
			const cols = db
				.prepare('SELECT name, type, pk FROM pragma_table_info(?) ORDER BY cid')
				.all(table);
			if (cols.length === 0) throw new Error(`table ${table} reported no columns`);

			const pkNames = cols
				.filter((c) => Number(c.pk) > 0)
				.sort((a, b) => Number(a.pk) - Number(b.pk))
				.map((c) => c.name);

			const exprs = cols.map((c) => {
				const q = quoteIdent(c.name);
				if (isDateTimeDecl(c.type)) {
					return `CASE WHEN typeof(${q}) = 'text' THEN CAST(${q} AS TEXT) ELSE ${q} END AS ${q}`;
				}
				return q;
			});

			let sql = `SELECT ${exprs.join(', ')} FROM ${quoteIdent(table)}`;
			sql += pkNames.length > 0
				? ` ORDER BY ${pkNames.map(quoteIdent).join(', ')}`
				: ' ORDER BY rowid';

			const stmt = db.prepare(sql);
			// Read integers as BigInt: it never throws for values beyond
			// Number.MAX_SAFE_INTEGER and the serializer keeps every digit.
			stmt.setReadBigInts(true);

			tables[table] = stmt.all().map((src) => {
				const row = {};
				for (const c of cols) row[c.name] = normalizeValue(c.name, src[c.name]);
				return row;
			});
		}
		return { tables };
	} finally {
		db.close();
	}
}

try {
	process.stdout.write(stringify(dump(dbPath)) + '\n');
} catch (err) {
	console.error(`nodedump: ${err && err.message ? err.message : err}`);
	process.exit(1);
}
NODE

echo "[db-parity] db=$DB"
echo "[db-parity] node=$(node --version) go=$(env -u GOROOT go version | awk '{print $3}')"

if ! node $NODE_SQLITE_FLAG "$TMP/nodedump.mjs" "$TMP/parity.db" >"$TMP/node.json" 2>"$TMP/node.err"; then
	echo "[db-parity] ERROR: node:sqlite dump failed:" >&2
	cat "$TMP/node.err" >&2
	exit 2
fi

# ---------------------------------------------------------------------------
# Go dump. `go run ./cmd/dbdump` compiles only this command and its deps, so
# unrelated in-flight packages cannot make the parity run flaky.
# ---------------------------------------------------------------------------
if ! (cd "$ROOT/apps/api-go" && env -u GOROOT go run ./cmd/dbdump --db "$TMP/parity.db" \
	>"$TMP/go.json" 2>"$TMP/go.err"); then
	echo "[db-parity] ERROR: go run ./cmd/dbdump failed:" >&2
	cat "$TMP/go.err" >&2
	exit 2
fi

# Validate both dumps before diffing: "jq failed" must be exit 2, not a diff.
if ! jq -e '.tables | type == "object"' "$TMP/node.json" >/dev/null 2>&1; then
	echo "[db-parity] ERROR: Node dump is not valid dump JSON" >&2
	exit 2
fi
if ! jq -e '.tables | type == "object"' "$TMP/go.json" >/dev/null 2>&1; then
	echo "[db-parity] ERROR: Go dump is not valid dump JSON" >&2
	exit 2
fi

jq -S . "$TMP/node.json" >"$TMP/node.norm"
jq -S . "$TMP/go.json" >"$TMP/go.norm"

TABLE_SUMMARY="$(jq -r '.tables | to_entries | map("\(.key)=\(.value | length)") | join(" ")' "$TMP/node.norm")"
TOTALS="$(jq -r '[ (.tables | length), ([.tables[] | length] | add // 0) ] | @tsv' "$TMP/node.norm")"
TABLE_COUNT="${TOTALS%%	*}"
ROW_TOTAL="${TOTALS##*	}"

echo "[db-parity] tables: $TABLE_SUMMARY"
echo "[db-parity] $TABLE_COUNT table(s), $ROW_TOTAL row(s)"

set +e
diff -u "$TMP/node.norm" "$TMP/go.norm" >"$TMP/diff.txt"
DIFF_STATUS=$?
set -e
if [ "$DIFF_STATUS" -gt 1 ]; then
	echo "[db-parity] ERROR: diff failed with status $DIFF_STATUS" >&2
	exit 2
fi

if [ ! -s "$TMP/diff.txt" ]; then
	echo "[db-parity] diff: 0 lines"
	echo "[db-parity] PASS — Node and Go read the same data"
	exit 0
fi

DIFF_LINES="$(wc -l <"$TMP/diff.txt" | tr -d ' ')"
DIFF_SHA="$(python3 -B -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' "$TMP/diff.txt")"
if [[ "$SHOW_DIFF" == 1 && "${NP_ENVIRONMENT:-local}" != "ci" && -z "${CI:-}" ]]; then
	echo "[db-parity] diff: $DIFF_LINES line(s), first 200 below (may contain sensitive values)"
	sed -n '1,200p' "$TMP/diff.txt"
else
	echo "[db-parity] diff: $DIFF_LINES line(s); raw diff withheld (set NP_DB_PARITY_SHOW_DIFF=1 outside CI to print)"
fi

mkdir -p "$EVIDENCE_DIR"
TS="$(date +%Y%m%d-%H%M%S)"
EVIDENCE="$EVIDENCE_DIR/db-parity-$TS.txt"
{
	echo "# NectarPush Node↔Go SQLite parity evidence (T1.5)"
	echo "# result: DIFF"
	echo "# command: bash scripts/go-db-parity.sh $DB_ARG"
	echo "# db: $DB"
	echo "# temp copy: $TMP/parity.db (journal normalized to DELETE; original untouched)"
	if [ "$KEEP" = "1" ]; then
		echo "# raw dumps retained only in the caller-owned private debug directory"
	fi
	echo "# node: $(node --version)"
	echo "# go: $(env -u GOROOT go version)"
	echo "# started: $(date '+%Y-%m-%d %H:%M:%S%z')"
	echo "# normalization: sqlite_master table discovery; PRAGMA table_info column order;"
	echo "#   ORDER BY full primary key (rowid when no PK); INTEGER→JSON number (int64 digits),"
	echo "#   REAL→number, NULL→null, TEXT→UTF-8, BLOB→{\"\$blob\":\"<base64>\"};"
	echo "#   DATE/DATETIME/TIMESTAMP text storage kept raw on both sides;"
	echo "#   both dumps canonicalized with jq -S before diff."
	echo "# tables: $TABLE_SUMMARY"
	echo "# totals: $TABLE_COUNT table(s), $ROW_TOTAL row(s)"
	echo "# diff lines: $DIFF_LINES (showing first 200)"
	echo "# diff sha256: $DIFF_SHA"
	echo "# raw diff: withheld from evidence (may contain credentials or personal data)"
	echo
	echo "===== diff metadata only; raw diff not archived ====="
} >"$EVIDENCE"

echo "[db-parity] FAIL — evidence: $EVIDENCE"
exit 1
