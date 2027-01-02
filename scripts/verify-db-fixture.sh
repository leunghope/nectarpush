#!/usr/bin/env bash
# Provision fresh EMPTY databases for verify.sh's real-database gate and for
# three per-engine E2E rounds. See scripts/verify-db-fixture.mjs for details.
#
# Required admin URLs (provisioning-only credentials; the account needs
# CREATE DATABASE and CREATE USER/ROLE plus GRANT on the target
# server, and the server must be loopback unless NP_FIXTURE_ALLOW_REMOTE=1):
#   NP_DB_ADMIN_MYSQL_URL, NP_DB_ADMIN_POSTGRES_URL
#   (fallback aliases: NP_INTEGRATION_MYSQL_URL, NP_INTEGRATION_POSTGRES_URL)
# Optional:
#   NP_MYSQL_BIN / NP_PG_PSQL   client binaries (default: mysql / psql on PATH)
#   NP_FIXTURE_ALLOW_REMOTE=1   permit non-loopback admin URLs (never use prod)
#
# Usage:
#   bash scripts/verify-db-fixture.sh --env-out /tmp/np-verify-db.env \
#     [--identity-out /tmp/np-verify-db.identity.json] \
#     [--e2e-rounds 3] [--engines mysql,postgres] [--prefix np_verify]
#
# The output env file (mode 0600) exports:
#   NP_INTEGRATION_MYSQL_URL, NP_INTEGRATION_POSTGRES_URL,
#   NP_TEST_MYSQL_URL, NP_TEST_POSTGRES_URL,
#   NP_E2E_MYSQL_URL_R1..R<N>, NP_E2E_POSTGRES_URL_R1..R<N>
# The E2E round databases (default 3 per engine) are each created with a
# dedicated login and a fresh random password granted only on that database.
# The four harness databases (NP_INTEGRATION_* / NP_TEST_*) keep the existing
# provisioning admin identity because the Go real-database tests create and drop
# isolated databases inside them; no new privileges are granted. The optional
# identity file records non-secret account/credential fingerprints, per-URL
# credential mode and database scope for evidence; plaintext credentials exist
# only in the mode-0600 env file and are not printed by the script.
# Do not print or commit the file: it contains test credentials.
# NP_RUNTIME_* and NP_TLS_* (8 TLS variables) are produced separately by:
#   Within a managed job: NP_TLS_KEEP=1 bash scripts/test-db-tls.sh --runtime --env-out "$NP_RUN_WORK/tls.env"
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
source "$ROOT_DIR/scripts/lifecycle.sh"
np_enter test "$@"
if ! command -v node >/dev/null 2>&1; then
  echo "[db-fixture] FAIL: node is required (not found on PATH)" >&2
  exit 1
fi
exec node "$ROOT_DIR/scripts/verify-db-fixture.mjs" "$@"
