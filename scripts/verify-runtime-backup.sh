#!/usr/bin/env bash
# Independent R-04.2 evidence: logical backup with the least-privilege runtime
# account, then restore into brand-new empty target databases with the fixture
# migration/admin identity, reconciling every one of the eight business tables.
#
# The verifier:
#   * builds a fresh np CLI from the current worktree (no stale binary reused);
#   * sources the fixture and TLS/runtime env files without printing their values;
#   * verifies loopback-only endpoints, runtime DML-only privileges and DDL denial;
#   * seeds representative rows through the runtime account's INSERT privilege
#     (source data itself is never mutated by the backup/restore path);
#   * runs `np backup --db <runtime URL>` and checks the source is unchanged;
#   * independently parses the gzip/JSONL v2 archive (header, 8 tables, rows,
#     footer SHA-256) and compares per-table counts and canonical row digests;
#   * creates NEW target databases on the fixture loopback server and runs
#     `np restore --in <archive> --db <new target>`, then reconciles counts and
#     digests for all eight tables against both source and archive;
#   * writes structured JSON + Markdown evidence under <out-root>/runs/<run-id>/.
#
# Target databases are intentionally retained for audit (no cleanup is done by
# this script). This script never touches production systems; it refuses
# non-loopback database URLs. It never prints full DSNs or credentials.
#
# Usage:
#   bash scripts/verify-runtime-backup.sh \
#     --fixture-env "$NP_RUN_WORK/fixture.env" \
#     --tls-env "$NP_RUN_WORK/tls.env" \
#     --out-root "$NP_RUN_EVIDENCE/runtime-backup" \
#     [--require-empty-source] [--mysql-bin PATH] [--psql-bin PATH]
#
# Optional environment:
#   NP_MYSQL_BIN / NP_PG_PSQL   client binaries (default: /tmp/np-* if present)
#   NP_RUNTIME_BACKUP_FIXTURE_ENV / NP_RUNTIME_BACKUP_TLS_ENV / NP_RUNTIME_BACKUP_OUT_ROOT
#   --skip-build --np-bin PATH  development-only reuse of an existing binary;
#                               final evidence should always use a fresh build.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

source "$ROOT_DIR/scripts/lifecycle.sh"
np_enter drill "$@"

usage() {
  sed -n '2,45p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
}

FIXTURE_ENV="${NP_RUNTIME_BACKUP_FIXTURE_ENV:-$NP_RUN_WORK/fixture.env}"
TLS_ENV="${NP_RUNTIME_BACKUP_TLS_ENV:-$NP_RUN_WORK/tls.env}"
OUT_ROOT="${NP_RUNTIME_BACKUP_OUT_ROOT:-$NP_RUN_EVIDENCE/runtime-backup}"
MYSQL_BIN="${NP_MYSQL_BIN:-}"
PSQL_BIN="${NP_PG_PSQL:-}"
NP_BIN=""
SKIP_BUILD=0
REQUIRE_EMPTY=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --fixture-env)
      [[ $# -ge 2 ]] || { echo "ERROR: --fixture-env requires a path" >&2; exit 2; }
      FIXTURE_ENV="$2"; shift 2 ;;
    --fixture-env=*) FIXTURE_ENV="${1#*=}"; shift ;;
    --tls-env)
      [[ $# -ge 2 ]] || { echo "ERROR: --tls-env requires a path" >&2; exit 2; }
      TLS_ENV="$2"; shift 2 ;;
    --tls-env=*) TLS_ENV="${1#*=}"; shift ;;
    --out-root)
      [[ $# -ge 2 ]] || { echo "ERROR: --out-root requires a directory" >&2; exit 2; }
      OUT_ROOT="$2"; shift 2 ;;
    --out-root=*) OUT_ROOT="${1#*=}"; shift ;;
    --mysql-bin)
      [[ $# -ge 2 ]] || { echo "ERROR: --mysql-bin requires a path" >&2; exit 2; }
      MYSQL_BIN="$2"; shift 2 ;;
    --psql-bin)
      [[ $# -ge 2 ]] || { echo "ERROR: --psql-bin requires a path" >&2; exit 2; }
      PSQL_BIN="$2"; shift 2 ;;
    --np-bin)
      [[ $# -ge 2 ]] || { echo "ERROR: --np-bin requires a path" >&2; exit 2; }
      NP_BIN="$2"; shift 2 ;;
    --skip-build) SKIP_BUILD=1; shift ;;
    --require-empty-source) REQUIRE_EMPTY=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *)
      echo "ERROR: unknown argument: $1" >&2
      echo "Run: bash scripts/verify-runtime-backup.sh --help" >&2
      exit 2 ;;
  esac
done

if ! command -v node >/dev/null 2>&1; then
  echo "ERROR: node is required (not found on PATH)" >&2
  exit 2
fi
if [[ ! -f "$FIXTURE_ENV" ]]; then
  echo "ERROR: fixture env file not found: $FIXTURE_ENV" >&2
  echo "       (provision it with scripts/verify-db-fixture.sh first)" >&2
  exit 2
fi
if [[ ! -f "$TLS_ENV" ]]; then
  echo "ERROR: TLS/runtime env file not found: $TLS_ENV" >&2
  echo "       (wait for scripts/test-db-tls.sh --runtime to finish; do not substitute stale fixtures for final evidence)" >&2
  exit 2
fi
if [[ "$SKIP_BUILD" == 1 ]]; then
  if [[ -z "$NP_BIN" || ! -x "$NP_BIN" ]]; then
    echo "ERROR: --skip-build requires --np-bin <executable>" >&2
    exit 2
  fi
fi

# Export only the fixture variables into this process; values are never echoed.
set -a
# shellcheck disable=SC1090
. "$FIXTURE_ENV"
# shellcheck disable=SC1090
. "$TLS_ENV"
set +a

NODE_ARGS=(
  --fixture-env "$FIXTURE_ENV"
  --tls-env "$TLS_ENV"
  --out-root "$OUT_ROOT"
)
[[ -n "$MYSQL_BIN" ]] && NODE_ARGS+=(--mysql-bin "$MYSQL_BIN")
[[ -n "$PSQL_BIN" ]] && NODE_ARGS+=(--psql-bin "$PSQL_BIN")
[[ "$SKIP_BUILD" == 1 ]] && NODE_ARGS+=(--skip-build --np-bin "$NP_BIN")
[[ "$REQUIRE_EMPTY" == 1 ]] && NODE_ARGS+=(--require-empty-source)

exec node "$ROOT_DIR/scripts/verify-runtime-backup.mjs" "${NODE_ARGS[@]}"
