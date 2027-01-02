#!/usr/bin/env bash
# Real MySQL/PostgreSQL TLS and runtime least-privilege integration fixture.
#
# No Docker is required: isolated MySQL 8.4 and PostgreSQL 17 instances are
# created from the locally installed distributions under a per-run directory.
# A private CA and a 127.0.0.1-only server certificate are generated with
# openssl. The script:
#
#   1. starts MySQL/PostgreSQL TLS instances (require_secure_transport / ssl=on)
#      and separate PLAIN instances with TLS disabled (--tls-version= / ssl=off);
#   2. proves GOOD TLS connectivity with the mysql and psql CLIs and proves the
#      PLAIN instances reject TLS before any Go test runs;
#   3. runs TestTLSVerificationIntegration with the 8 NP_TLS_* variables;
#   4. with --runtime, also creates/grants low-privilege runtime accounts
#      (DML only, no DDL/owner/CREATE), applies migrations as an admin account,
#      runs TestRuntimeLeastPrivilege with 4 NP_RUNTIME_* variables, and proves
#      the boundary against the real servers.
#
# Usage: scripts/test-db-tls.sh [--runtime | --verify-local] [--env-out FILE]
#   --verify-local   run all three engines inside this disposable fixture.
#   --runtime      also create runtime databases/users and run runtime tests.
#   --env-out FILE write a sourceable export file (mode 600) once the fixtures
#                  are ready and before go test runs. It contains
#                  NP_REQUIRE_TLS_INTEGRATION=1, the 8 NP_TLS_* variables and,
#                  with --runtime, the 4 NP_RUNTIME_* variables. Fixture values
#                  are never printed to stdout. Equivalent env:
#                  NP_TLS_ENV_OUT=FILE (--env-out takes precedence).
#                  Intended for `source FILE` together with NP_TLS_KEEP=1, for
#                  example to feed NP_VERIFY_REAL_DB=1 scripts/verify.sh.
#   -h, --help     show this help.
#
# Private keys and instance data live only inside the managed task. Redacted
# evidence is archived in NP_DB_TLS_LOG_DIR or NP_RUN_EVIDENCE. The run
# directory is created with mode 700 and umask 077; logs are mode 600.
#
# Requirements: go, openssl, local MySQL 8.4 at NP_MYSQL_BASE (default
# /private/tmp/np-mysql), local PostgreSQL 17 at NP_PG_BASE (default
# /private/tmp/np-pg). Only loopback 127.0.0.1 is bound.
#
# Exit codes: 0 tests passed; 1 setup or test failure; 2 missing prerequisite,
# invalid usage, or fixture port already in use.
#
# NP_TLS_KEEP=1 hands successful fixtures to an enclosing managed task only.
# Failure and cancellation always request graceful shutdown.
#
# Credentials: each run generates fresh random passwords for np_tls, np_admin
# and np_runtime with `openssl rand -hex 24`; nothing is hard-coded. Passwords
# live only in shell memory, the mode-600 --env-out file and the database
# servers. SQL templates written under the run directory contain placeholders,
# never real passwords. All transcript output and log files pass through a
# redaction filter that strips fixture passwords and URL userinfo; setup SQL is
# never printed. Only prefix/name/count evidence belongs in reports.
#
# Regression-test hooks (must stay unset for normal runs):
#   NP_TLS_FIXTURE_TLS_PASSWORD / _ADMIN_PASSWORD / _RUNTIME_PASSWORD
#       synthetic 16+ char [A-Za-z0-9._-] markers; used only to prove marker
#       redaction in deploy/test_tls_fixture_logs.py.
#   NP_TLS_TEST_FAIL_STAGE=mysql-setup|migrate-mysql
#       injects a simulated tool failure whose diagnostic output contains the
#       run's credentials, to prove failure-path redaction; exits 1.
#   NP_TLS_TEST_REDACTION_SELFTEST=1
#       emits synthetic credential probes through stdout/stderr and a log file
#       to prove both redaction layers; lines start with [selftest].

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
source "$ROOT/scripts/lifecycle.sh"
if [[ "${1:-}" != "--help" && "${1:-}" != "-h" ]]; then
  if [[ "${NP_TLS_KEEP:-0}" == 1 && -z "${NP_RUN_ID:-}" ]]; then
    echo "NP_TLS_KEEP=1 requires an enclosing lifecycle.py run or CI job" >&2
    exit 2
  fi
  np_enter tls "$@"
fi
MODE="tls"
VERIFY_LOCAL=0
ENV_OUT="${NP_TLS_ENV_OUT:-}"
while [[ $# -gt 0 ]]; do
  case "$1" in
    --verify-local)
      MODE="runtime"
      VERIFY_LOCAL=1
      ;;
    --runtime)
      MODE="runtime"
      ;;
    --env-out)
      if [[ $# -lt 2 || -z "$2" ]]; then
        echo "ERROR: --env-out requires a non-empty file path" >&2
        exit 2
      fi
      ENV_OUT="$2"
      shift
      ;;
    --env-out=*)
      ENV_OUT="${1#--env-out=}"
      if [[ -z "$ENV_OUT" ]]; then
        echo "ERROR: --env-out requires a non-empty file path" >&2
        exit 2
      fi
      ;;
    -h|--help)
      awk 'NR > 1 && /^set -euo pipefail$/{exit} NR > 1{print}' "${BASH_SOURCE[0]}"
      exit 0
      ;;
    *)
      echo "ERROR: unknown argument: $1 (supported: --runtime, --verify-local, --env-out FILE, --help)" >&2
      exit 2
      ;;
  esac
  shift
done

if [[ "$VERIFY_LOCAL" == 1 && ( -n "$ENV_OUT" || "${NP_TLS_KEEP:-0}" != 0 ) ]]; then
  echo "--verify-local owns all credentials and instances; omit --env-out and NP_TLS_KEEP" >&2
  exit 2
fi
ENV_OUT_PATH=""
if [[ -n "$ENV_OUT" ]]; then
  case "$ENV_OUT" in
    *[![:space:]]*) ;;
    *)
      echo "ERROR: --env-out / NP_TLS_ENV_OUT must not be empty or whitespace" >&2
      exit 2
      ;;
  esac
  if [[ "$ENV_OUT" == */ || -d "$ENV_OUT" ]]; then
    echo "ERROR: --env-out / NP_TLS_ENV_OUT must be a file path, not a directory: $ENV_OUT" >&2
    exit 2
  fi
  ENV_OUT_DIR_RAW="$(dirname "$ENV_OUT")"
  ENV_OUT_BASE="$(basename "$ENV_OUT")"
  case "$ENV_OUT_BASE" in
    ""|"."|"..")
      echo "ERROR: --env-out / NP_TLS_ENV_OUT must name a file: $ENV_OUT" >&2
      exit 2
      ;;
  esac
  if ! mkdir -p "$ENV_OUT_DIR_RAW"; then
    echo "ERROR: cannot create --env-out directory: $ENV_OUT_DIR_RAW" >&2
    exit 2
  fi
  ENV_OUT_DIR="$(cd "$ENV_OUT_DIR_RAW" && pwd)"
  ENV_OUT_PATH="$ENV_OUT_DIR/$ENV_OUT_BASE"
  if [[ -e "$ENV_OUT_PATH" || -L "$ENV_OUT_PATH" ]]; then
    echo "ERROR: --env-out / NP_TLS_ENV_OUT already exists: $ENV_OUT_PATH" >&2
    exit 2
  fi
  if [[ ! -w "$ENV_OUT_DIR" ]]; then
    echo "ERROR: --env-out directory is not writable: $ENV_OUT_DIR" >&2
    exit 2
  fi
fi

# A stale external GOROOT (e.g. a different Go minor than the active go
# binary) makes the toolchain look for the wrong standard library. The go
# binary resolves its own root when GOROOT is unset.
unset GOROOT

# Fixture artifacts (run logs, env-out, key material) are private to the user.
umask 077

TLS_USER="np_tls"
ADMIN_USER="np_admin"
RUNTIME_USER="np_runtime"
TLS_PASSWORD="${NP_TLS_FIXTURE_TLS_PASSWORD:-}"
ADMIN_PASSWORD="${NP_TLS_FIXTURE_ADMIN_PASSWORD:-}"
RUNTIME_PASSWORD="${NP_TLS_FIXTURE_RUNTIME_PASSWORD:-}"

MYSQL_BASE="${NP_MYSQL_BASE:-/private/tmp/np-mysql}"
PG_BASE="${NP_PG_BASE:-/private/tmp/np-pg}"
MYSQLD="$MYSQL_BASE/bin/mysqld"
MYSQL="$MYSQL_BASE/bin/mysql"
MYSQLADMIN="$MYSQL_BASE/bin/mysqladmin"
PG_CTL="$PG_BASE/bin/pg_ctl"
PG_INITDB="$PG_BASE/bin/initdb"
PSQL="$PG_BASE/bin/psql"
PG_ISREADY="$PG_BASE/bin/pg_isready"

LOG_ROOT="${NP_DB_TLS_LOG_DIR:-$NP_RUN_EVIDENCE}"
mkdir -p "$LOG_ROOT"
RUN_DIR="$(mktemp -d "$NP_RUN_WORK/tls-XXXXXX")"
CERTS="$RUN_DIR/certs"
mkdir -p "$CERTS"
export GOCACHE="${GOCACHE:-$(go env GOCACHE)}"
export NP_TLS_WORKDIR="$RUN_DIR"
KEEP="${NP_TLS_KEEP:-0}"

read -r mt mp pt pp mr pr <<< "$(python3 -B -c '
import socket
sockets = [socket.socket() for _ in range(6)]
for sock in sockets:
    sock.bind(("127.0.0.1", 0))
print(*(sock.getsockname()[1] for sock in sockets))
')"
MYSQL_TLS_PORT="${NP_TLS_MYSQL_PORT:-$mt}"
MYSQL_PLAIN_PORT="${NP_TLS_MYSQL_PLAIN_PORT:-$mp}"
PG_TLS_PORT="${NP_TLS_PG_PORT:-$pt}"
PG_PLAIN_PORT="${NP_TLS_PG_PLAIN_PORT:-$pp}"
RUNTIME_MYSQL_PORT="${NP_RUNTIME_MYSQL_PORT:-$mr}"
RUNTIME_PG_PORT="${NP_RUNTIME_POSTGRES_PORT:-$pr}"

MYSQL_TLS_DIR="$RUN_DIR/mysql-tls"
MYSQL_PLAIN_DIR="$RUN_DIR/mysql-plain"
MYSQL_RUNTIME_DIR="$RUN_DIR/mysql-runtime"
PG_TLS_DIR="$RUN_DIR/pg-tls"
PG_PLAIN_DIR="$RUN_DIR/pg-plain"
PG_RUNTIME_DIR="$RUN_DIR/pg-runtime"

SERVERS=()
TEE_PID=""
archive_tls() {
  local dest="$LOG_ROOT/${RUN_DIR##*/}" file
  [[ "$dest" != "$RUN_DIR" ]] || return 0
  mkdir -m 700 "$dest" || return 1
  for file in "$RUN_DIR"/*.sql "$RUN_DIR"/*.log "$RUN_DIR"/*/setup.log; do
    [[ -f "$file" && ! -L "$file" ]] || continue
    local rel="${file#"$RUN_DIR"/}"
    mkdir -p "$dest/$(dirname "$rel")" || return 1
    redact_stream < "$file" > "$dest/$rel" || return 1
  done
}

cleanup() {
  local rc=$? pid failed=0
  trap - EXIT
  trap '' HUP INT TERM
  if [[ -n "$TEE_PID" ]]; then
    exec 1>&3 2>&3 3>&-
    wait "$TEE_PID" || failed=1
    archive_tls || failed=1
  fi
  if [[ "$KEEP" == 1 && $rc == 0 && $failed == 0 ]]; then
    echo "[cleanup] handing instances to run $NP_RUN_ID"
  else
    if [[ ${#SERVERS[@]} -gt 0 ]]; then
      for pid in "${SERVERS[@]}"; do
        np_lifecycle stop "$pid" || failed=1
      done
    fi
    if [[ $failed == 0 ]]; then echo "[cleanup] instances stopped"; fi
  fi
  if [[ $rc == 0 && $failed != 0 ]]; then rc=73; fi
  exit "$rc"
}
trap cleanup EXIT
np_exit_signals

write_env_file() {
  local out="$1"
  local tmp=""
  local name=""
  if ! tmp="$(mktemp "${out}.tmp.XXXXXX")"; then
    echo "ERROR: cannot create a temporary file next to env-out: $out" >&2
    return 1
  fi
  if ! chmod 600 "$tmp"; then
    echo "ERROR: cannot set mode 600 on temporary env file: $tmp" >&2
    rm -f "$tmp"
    return 1
  fi
  {
    printf '# Generated by scripts/test-db-tls.sh from local synthetic test fixtures; mode 600.\n'
    printf '# Source this file (bash: source FILE) to export TLS/runtime fixture variables.\n'
    printf 'export NP_REQUIRE_TLS_INTEGRATION=1\n'
    for name in "${ENV_NAMES[@]}"; do
      printf 'export %s=%q\n' "$name" "${!name}"
    done
  } > "$tmp" || {
    echo "ERROR: cannot write env-out file: $out" >&2
    rm -f "$tmp"
    return 1
  }
  if ! chmod 600 "$tmp"; then
    echo "ERROR: cannot set mode 600 on env-out file: $tmp" >&2
    rm -f "$tmp"
    return 1
  fi
  if ! mv -f "$tmp" "$out"; then
    echo "ERROR: cannot move env-out file into place: $out" >&2
    rm -f "$tmp"
    return 1
  fi
}

# Generate a fresh per-run password unless the regression harness supplied a
# synthetic marker. Overrides are validated so they can be searched for in
# evidence and cannot break URL/SQL quoting.
init_fixture_password() {
  local varname="$1"
  local override_name="$2"
  local current="${!varname:-}"
  if [[ -n "$current" ]]; then
    if [[ ! "$current" =~ ^[A-Za-z0-9._-]{16,}$ ]]; then
      echo "ERROR: $override_name must be at least 16 characters from [A-Za-z0-9._-]" >&2
      exit 2
    fi
    return 0
  fi
  local generated=""
  generated="$(openssl rand -hex 24)"
  if [[ ! "$generated" =~ ^[0-9a-f]{48}$ ]]; then
    echo "ERROR: failed to generate a random fixture password via openssl rand -hex 24" >&2
    exit 2
  fi
  printf -v "$varname" '%s' "$generated"
}

# Redact every fixture password and any URL userinfo before a line is shown or
# written to a log file. Credential values are used only in shell parameter
# expansion so they never appear in a child process argument list; the sed
# expression itself is static and only rewrites mysql:// / postgres:// userinfo.
redact_stream() {
  local line=""
  local secret=""
  while IFS= read -r line || [[ -n "$line" ]]; do
    for secret in "$TLS_PASSWORD" "$ADMIN_PASSWORD" "$RUNTIME_PASSWORD"; do
      if [[ -n "$secret" ]]; then
        line="${line//"$secret"/[REDACTED]}"
      fi
    done
    printf '%s\n' "$line"
  done | sed -E 's#(mysql|postgres(ql)?)://[^/@[:space:]]+@#\1://[REDACTED]@#g'
}

# Replace credential placeholders in a SQL template and feed the result to the
# database client on stdin. Template files on disk never contain real secrets.
render_sql_template() {
  local sqlfile="$1"
  local sql=""
  sql="$(<"$sqlfile")"
  sql="${sql//__NP_TLS_PASSWORD__/$TLS_PASSWORD}"
  sql="${sql//__NP_ADMIN_PASSWORD__/$ADMIN_PASSWORD}"
  sql="${sql//__NP_RUNTIME_PASSWORD__/$RUNTIME_PASSWORD}"
  case "$sql" in
    *__NP_TLS_PASSWORD__*|*__NP_ADMIN_PASSWORD__*|*__NP_RUNTIME_PASSWORD__*)
      echo "ERROR: unresolved credential placeholder in SQL template: $sqlfile" >&2
      exit 1
      ;;
  esac
  printf '%s\n' "$sql"
}

# Prerequisite tools and per-run credentials must be ready before the redaction
# subscriber starts. The subscriber runs in a forked subshell and keeps the
# variable values it inherited at fork time, so generated passwords must exist
# by then or the literal secret replacement would see empty strings.
for tool in go openssl; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "ERROR: required tool not found in PATH: $tool" >&2
    exit 2
  fi
done
init_fixture_password TLS_PASSWORD NP_TLS_FIXTURE_TLS_PASSWORD
init_fixture_password ADMIN_PASSWORD NP_TLS_FIXTURE_ADMIN_PASSWORD
init_fixture_password RUNTIME_PASSWORD NP_TLS_FIXTURE_RUNTIME_PASSWORD

# A named pipe is used instead of process substitution so the script also runs
# in sandboxes that do not expose /dev/fd. The redaction filter reads the pipe
# and tee inherits the original stdout, so the transcript is redacted, shown and
# saved to $RUN_DIR/run.log at the same time.
LOG_PIPE="$RUN_DIR/run.pipe"
mkfifo "$LOG_PIPE"
redact_stream < "$LOG_PIPE" | tee "$RUN_DIR/run.log" &
TEE_PID=$!
exec 3>&1 > "$LOG_PIPE" 2>&1

echo "== NectarPush DB TLS / runtime least-privilege fixture =="
echo "date: $(date -u '+%Y-%m-%dT%H:%M:%SZ')"
echo "mode: $MODE"
echo "run dir: $RUN_DIR"
if [[ -n "$ENV_OUT_PATH" ]]; then
  echo "env out: $ENV_OUT_PATH (mode 600; values not printed)"
fi
echo "node: $(uname -a)"
echo "go: $(go version)"
echo "openssl: $(openssl version)"
"$MYSQLD" --version
"$PG_CTL" --version

echo
echo "== [1/7] prerequisites and ports =="
if [[ -n "${NP_TLS_FIXTURE_TLS_PASSWORD:-}${NP_TLS_FIXTURE_ADMIN_PASSWORD:-}${NP_TLS_FIXTURE_RUNTIME_PASSWORD:-}" ]]; then
  echo "credentials: synthetic regression markers (validated overrides; values redacted from all output)"
else
  echo "credentials: fresh random per-run passwords via openssl rand -hex 24 (values never printed; redaction active)"
fi
for bin in "$MYSQLD" "$MYSQL" "$MYSQLADMIN"; do
  if [[ ! -x "$bin" ]]; then
    echo "ERROR: MySQL binary not found: $bin (set NP_MYSQL_BASE to the MySQL base directory)" >&2
    exit 2
  fi
done
for bin in "$PG_CTL" "$PG_INITDB" "$PSQL" "$PG_ISREADY"; do
  if [[ ! -x "$bin" ]]; then
    echo "ERROR: PostgreSQL binary not found: $bin (set NP_PG_BASE to the PostgreSQL installation directory)" >&2
    exit 2
  fi
done
echo "mysql base: $MYSQL_BASE"
echo "postgres base: $PG_BASE"

validate_port() {
  case "$1" in
    ''|*[!0-9]*) return 1 ;;
  esac
  [[ "$1" -ge 1 && "$1" -le 65535 ]]
}
check_port_value() {
  if ! validate_port "$2"; then
    echo "ERROR: $1 must be a TCP port between 1 and 65535 (got '$2')" >&2
    exit 2
  fi
}
check_port_value NP_TLS_MYSQL_PORT "$MYSQL_TLS_PORT"
check_port_value NP_TLS_MYSQL_PLAIN_PORT "$MYSQL_PLAIN_PORT"
check_port_value NP_TLS_PG_PORT "$PG_TLS_PORT"
check_port_value NP_TLS_PG_PLAIN_PORT "$PG_PLAIN_PORT"
check_port_value NP_RUNTIME_MYSQL_PORT "$RUNTIME_MYSQL_PORT"
check_port_value NP_RUNTIME_POSTGRES_PORT "$RUNTIME_PG_PORT"

ALL_PORTS="$MYSQL_TLS_PORT $MYSQL_PLAIN_PORT $PG_TLS_PORT $PG_PLAIN_PORT"
if [[ "$MODE" == "runtime" ]]; then
  ALL_PORTS="$ALL_PORTS $RUNTIME_MYSQL_PORT $RUNTIME_PG_PORT"
fi
SEEN_PORTS=" "
for p in $ALL_PORTS; do
  case "$SEEN_PORTS" in
    *" $p "*)
      echo "ERROR: fixture port $p is assigned more than once" >&2
      exit 2
      ;;
  esac
  SEEN_PORTS="$SEEN_PORTS$p "
done

port_in_use() {
  local port="$1"
  if command -v lsof >/dev/null 2>&1; then
    if lsof -nP -iTCP:"$port" -sTCP:LISTEN >/dev/null 2>&1; then
      return 0
    fi
    return 1
  fi
  if command -v nc >/dev/null 2>&1; then
    if nc -z 127.0.0.1 "$port" >/dev/null 2>&1; then
      return 0
    fi
    return 1
  fi
  return 1
}
PORT_CONFLICT=0
for p in $ALL_PORTS; do
  if port_in_use "$p"; then
    echo "ERROR: port $p is already in use; set the corresponding NP_TLS_*/NP_RUNTIME_* port variable" >&2
    PORT_CONFLICT=1
  fi
done
if [[ "$PORT_CONFLICT" -ne 0 ]]; then
  exit 2
fi
echo "ports free: $ALL_PORTS"

echo
echo "== [2/7] generate private CA, wrong CA, and 127.0.0.1 server certificate =="
openssl req -x509 -newkey rsa:2048 -sha256 -days 2 -nodes \
  -keyout "$CERTS/ca.key" -out "$CERTS/ca.pem" \
  -subj "/CN=NectarPush TLS Test CA" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign" \
  > "$RUN_DIR/openssl-ca.log" 2>&1
openssl req -x509 -newkey rsa:2048 -sha256 -days 2 -nodes \
  -keyout "$CERTS/wrong-ca.key" -out "$CERTS/wrong-ca.pem" \
  -subj "/CN=NectarPush Wrong Test CA" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign" \
  > "$RUN_DIR/openssl-wrong-ca.log" 2>&1
cat > "$CERTS/server.ext" <<'EOF'
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=IP:127.0.0.1
EOF
openssl req -newkey rsa:2048 -sha256 -nodes \
  -keyout "$CERTS/server.key" -out "$CERTS/server.csr" \
  -subj "/CN=127.0.0.1" \
  > "$RUN_DIR/openssl-csr.log" 2>&1
openssl x509 -req -in "$CERTS/server.csr" \
  -CA "$CERTS/ca.pem" -CAkey "$CERTS/ca.key" -set_serial 1001 \
  -days 2 -sha256 -extfile "$CERTS/server.ext" \
  -out "$CERTS/server.pem" \
  > "$RUN_DIR/openssl-sign.log" 2>&1
chmod 600 "$CERTS/ca.key" "$CERTS/wrong-ca.key" "$CERTS/server.key"
openssl verify -CAfile "$CERTS/ca.pem" "$CERTS/server.pem" > "$RUN_DIR/openssl-verify.log" 2>&1
if openssl verify -CAfile "$CERTS/wrong-ca.pem" "$CERTS/server.pem" >/dev/null 2>&1; then
  echo "ERROR: server certificate unexpectedly verifies under the wrong CA" >&2
  exit 1
fi
echo "trusted CA:  $CERTS/ca.pem"
echo "untrusted CA: $CERTS/wrong-ca.pem"
echo "server cert: $CERTS/server.pem (CN=127.0.0.1, SAN=IP:127.0.0.1 only)"
openssl x509 -in "$CERTS/server.pem" -noout -subject -ext subjectAltName >> "$RUN_DIR/openssl-verify.log" 2>&1 || true

wait_mysql_ready() {
  local name="$1"
  local dir="$2"
  local i
  local pid
  for i in $(seq 1 120); do
    if "$MYSQLADMIN" --no-defaults -uroot --socket="$dir/mysql.sock" ping >/dev/null 2>&1; then
      return 0
    fi
    if [[ -f "$dir/mysqld.pid" ]]; then
      pid="$(cat "$dir/mysqld.pid" 2>/dev/null || true)"
      if [[ -n "$pid" ]] && ! kill -0 "$pid" 2>/dev/null; then
        echo "ERROR: [$name] mysqld exited during startup" >&2
        tail -30 "$dir/error.log" 2>/dev/null | redact_stream >&2 || true
        exit 1
      fi
    fi
    sleep 0.5
  done
  echo "ERROR: [$name] timed out waiting for MySQL" >&2
  tail -30 "$dir/error.log" 2>/dev/null | redact_stream >&2 || true
  exit 1
}

start_mysql() {
  local name="$1"
  local dir="$2"
  local port="$3"
  local mode="$4"
  # The data directory must be empty for --initialize-insecure; logs, socket
  # and pid file live in the parent run directory, never inside the datadir.
  local datadir="$dir/data"
  echo "[$name] initializing MySQL datadir: $dir"
  mkdir -p "$dir" "$datadir"
  if ! "$MYSQLD" --no-defaults --initialize-insecure --basedir="$MYSQL_BASE" --datadir="$datadir" > "$dir/init.log" 2>&1; then
    echo "ERROR: [$name] mysqld --initialize-insecure failed" >&2
    tail -30 "$dir/init.log" 2>/dev/null | redact_stream >&2 || true
    exit 1
  fi
  local intent
  intent=$(np_lifecycle intent mysql "$port") || exit 73
  if [[ "$mode" == "tls" ]]; then
    nohup "$MYSQLD" --no-defaults --basedir="$MYSQL_BASE" --datadir="$datadir" \
      --port="$port" --socket="$dir/mysql.sock" --bind-address=127.0.0.1 \
      --mysqlx=0 --pid-file="$dir/mysqld.pid" --log-error="$dir/error.log" \
      --ssl-ca="$CERTS/ca.pem" --ssl-cert="$CERTS/server.pem" --ssl-key="$CERTS/server.key" \
      --require-secure-transport=ON > "$dir/stdout.log" 2>&1 &
  else
    # --tls-version= (empty) disables TLS entirely on MySQL 8.4; it is the
    # fixture that proves a `tls=true` client never falls back to plaintext.
    nohup "$MYSQLD" --no-defaults --basedir="$MYSQL_BASE" --datadir="$datadir" \
      --port="$port" --socket="$dir/mysql.sock" --bind-address=127.0.0.1 \
      --mysqlx=0 --pid-file="$dir/mysqld.pid" --log-error="$dir/error.log" \
      --tls-version= > "$dir/stdout.log" 2>&1 &
  fi
  local pid=$!
  SERVERS+=("$pid")
  if ! np_lifecycle track mysql "$pid" "$port" --intent "$intent"; then
    np_lifecycle intent-close "$intent" --reason start-failed >/dev/null 2>&1 || true
    echo "ERROR: [$name] lifecycle track failed for MySQL pid $pid" >&2
    exit 73
  fi
  wait_mysql_ready "$name" "$dir"
  echo "[$name] READY 127.0.0.1:$port socket=$dir/mysql.sock mode=$mode"
}

mysql_root() {
  local dir="$1"
  shift
  "$MYSQL" --no-defaults -uroot --socket="$dir/mysql.sock" "$@"
}

run_mysql_sql_file() {
  local name="$1"
  local dir="$2"
  local sqlfile="$3"
  local log="$dir/setup.log"
  echo "--- [$name] setup SQL ($sqlfile; credentials substituted at execution, never printed) ---"
  if [[ "${NP_TLS_TEST_FAIL_STAGE:-}" == "mysql-setup" && "$name" == "mysql-tls" ]]; then
    {
      printf 'simulated setup failure (injected via NP_TLS_TEST_FAIL_STAGE=mysql-setup)\n'
      printf 'connection mysql://%s:%s@127.0.0.1:%s/np_tls?tls=true&sslrootcert=%s\n' "$TLS_USER" "$TLS_PASSWORD" "$MYSQL_TLS_PORT" "$CERTS/ca.pem"
      printf 'MYSQL_PWD=%s\n' "$TLS_PASSWORD"
    } 2>&1 | redact_stream > "$log"
    echo "ERROR: [$name] setup SQL failed" >&2
    tail -20 "$log" >&2 || true
    exit 1
  fi
  if ! render_sql_template "$sqlfile" | mysql_root "$dir" 2>&1 | redact_stream > "$log"; then
    echo "ERROR: [$name] setup SQL failed" >&2
    tail -20 "$log" >&2 || true
    exit 1
  fi
  echo "[$name] setup SQL OK"
}

start_pg() {
  local name="$1"
  local dir="$2"
  local port="$3"
  local mode="$4"
  local datadir="$dir/data"
  echo "[$name] initializing PostgreSQL cluster: $dir"
  mkdir -p "$dir" "$datadir"
  if ! "$PG_INITDB" -D "$datadir" -U np_admin --auth=trust --encoding=UTF8 --locale=C > "$dir/initdb.log" 2>&1; then
    echo "ERROR: [$name] initdb failed" >&2
    tail -30 "$dir/initdb.log" >&2 || true
    exit 1
  fi
  {
    echo ""
    echo "# NectarPush TLS test overrides"
    echo "listen_addresses = '127.0.0.1'"
    echo "port = $port"
    echo "unix_socket_directories = '$dir'"
    if [[ "$mode" == "tls" ]]; then
      echo "ssl = on"
      echo "ssl_cert_file = '$CERTS/server.pem'"
      echo "ssl_key_file = '$CERTS/server.key'"
    else
      echo "ssl = off"
    fi
  } >> "$datadir/postgresql.conf"
  if [[ "$mode" == "tls" ]]; then
    cat > "$datadir/pg_hba.conf" <<'EOF'
# TYPE  DATABASE  USER  ADDRESS       METHOD
local   all       all                 trust
hostssl all       all   127.0.0.1/32  scram-sha-256
EOF
  else
    cat > "$datadir/pg_hba.conf" <<'EOF'
# TYPE  DATABASE  USER  ADDRESS       METHOD
local   all       all                 trust
host    all       all   127.0.0.1/32  scram-sha-256
EOF
  fi
  local intent
  intent=$(np_lifecycle intent postgres "$port") || exit 73
  if ! "$PG_CTL" -D "$datadir" -l "$dir/postgres.log" -o "-p $port" start > "$dir/pgctl.log" 2>&1; then
    echo "ERROR: [$name] pg_ctl start failed" >&2
    redact_stream < "$dir/pgctl.log" >&2 || true
    tail -30 "$dir/postgres.log" 2>/dev/null | redact_stream >&2 || true
    np_lifecycle intent-close "$intent" --reason start-failed >/dev/null 2>&1 || true
    exit 1
  fi
  local pid
  pid="$(head -n 1 "$datadir/postmaster.pid")"
  SERVERS+=("$pid")
  if ! np_lifecycle track postgres "$pid" "$port" --intent "$intent"; then
    np_lifecycle intent-close "$intent" --reason start-failed >/dev/null 2>&1 || true
    echo "ERROR: [$name] lifecycle track failed for PostgreSQL pid $pid" >&2
    exit 73
  fi
  local i
  for i in $(seq 1 120); do
    if "$PG_ISREADY" -h 127.0.0.1 -p "$port" -U np_admin -d postgres >/dev/null 2>&1; then
      echo "[$name] READY 127.0.0.1:$port socket_dir=$dir mode=$mode"
      return 0
    fi
    sleep 0.5
  done
  echo "ERROR: [$name] timed out waiting for PostgreSQL" >&2
  tail -30 "$dir/postgres.log" 2>/dev/null | redact_stream >&2 || true
  exit 1
}

run_pg_sql_file() {
  local name="$1"
  local dir="$2"
  local port="$3"
  local db="$4"
  local sqlfile="$5"
  local log="$dir/setup-$db.log"
  echo "--- [$name] setup SQL ($sqlfile on database $db; credentials substituted at execution, never printed) ---"
  if ! render_sql_template "$sqlfile" | "$PSQL" -X -h "$dir" -p "$port" -U "$ADMIN_USER" -d "$db" -v ON_ERROR_STOP=1 2>&1 | redact_stream > "$log"; then
    echo "ERROR: [$name] setup SQL failed for database $db" >&2
    tail -20 "$log" >&2 || true
    exit 1
  fi
  echo "[$name] setup SQL OK ($db)"
}

precheck_mysql_good() {
  local name="$1"
  local port="$2"
  local outfile="$3"
  local output=""
  echo "[$name] GOOD precheck: mysql CLI --ssl-mode=VERIFY_IDENTITY --ssl-ca=ca.pem ..."
  if ! output="$(MYSQL_PWD="$TLS_PASSWORD" "$MYSQL" --no-defaults -h127.0.0.1 -P"$port" -u"$TLS_USER" --ssl-mode=VERIFY_IDENTITY --ssl-ca="$CERTS/ca.pem" -N -B -e "SELECT 1; SHOW SESSION STATUS LIKE 'Ssl_cipher';" 2>&1)"; then
    printf '%s\n' "$output" | redact_stream | sed 's/^/    /' >&2
    echo "ERROR: [$name] GOOD mysql CLI TLS precheck failed" >&2
    exit 1
  fi
  printf '%s\n' "$output" | redact_stream | tee "$outfile"
  if ! printf '%s\n' "$output" | grep -qE 'Ssl_cipher[[:space:]]+[A-Za-z0-9_-]+'; then
    echo "ERROR: [$name] GOOD mysql CLI connection is not encrypted (no Ssl_cipher)" >&2
    exit 1
  fi
  echo "[$name] GOOD mysql CLI TLS query OK"
}

precheck_mysql_tls_settings() {
  local name="$1"
  local dir="$2"
  local values=""
  if ! values="$(mysql_root "$dir" -N -B -e "SELECT @@tls_version, @@require_secure_transport;" 2>&1)"; then
    echo "ERROR: [$name] cannot read MySQL TLS settings: $values" >&2
    exit 1
  fi
  echo "[$name] tls_version/require_secure_transport: $values"
  case "$values" in
    ""|$'\t'*)
      echo "ERROR: [$name] TLS instance has no active tls_version" >&2
      exit 1
      ;;
    *$'\t'1)
      ;;
    *)
      echo "ERROR: [$name] TLS instance does not enforce require_secure_transport=ON" >&2
      exit 1
      ;;
  esac
}

precheck_mysql_plain() {
  local name="$1"
  local dir="$2"
  local port="$3"
  local values=""
  local output=""
  if ! values="$(mysql_root "$dir" -N -B -e "SELECT @@tls_version, @@require_secure_transport;" 2>&1)"; then
    echo "ERROR: [$name] cannot read MySQL TLS settings: $values" >&2
    exit 1
  fi
  echo "[$name] tls_version/require_secure_transport (expected empty/0): $values"
  case "$values" in
    $'\t'0)
      ;;
    *)
      echo "ERROR: [$name] PLAIN MySQL fixture unexpectedly has TLS enabled ($values)" >&2
      exit 1
      ;;
  esac
  echo "[$name] PLAIN check: mysql CLI --ssl-mode=REQUIRED must be rejected ..."
  if output="$(MYSQL_PWD="$TLS_PASSWORD" "$MYSQL" --no-defaults -h127.0.0.1 -P"$port" -u"$TLS_USER" --ssl-mode=REQUIRED -e "SELECT 1" 2>&1)"; then
    echo "ERROR: [$name] PLAIN MySQL fixture unexpectedly accepted a TLS connection" >&2
    exit 1
  fi
  echo "[$name] TLS rejected as expected: $(printf '%s' "$output" | head -n 1 | redact_stream)"
}

precheck_pg_good() {
  local name="$1"
  local port="$2"
  local outfile="$3"
  local output=""
  echo "[$name] GOOD precheck: psql sslmode=verify-full sslrootcert=ca.pem ..."
  if ! output="$(PGPASSWORD="$TLS_PASSWORD" "$PSQL" -X "host=127.0.0.1 port=$port user=$TLS_USER dbname=np_tls sslmode=verify-full sslrootcert=$CERTS/ca.pem" -tA -c "SELECT ssl, cipher FROM pg_stat_ssl WHERE pid = pg_backend_pid()" 2>&1)"; then
    printf '%s\n' "$output" | redact_stream | sed 's/^/    /' >&2
    echo "ERROR: [$name] GOOD psql TLS precheck failed" >&2
    exit 1
  fi
  printf '%s\n' "$output" | redact_stream | tee "$outfile"
  if ! printf '%s\n' "$output" | grep -qE '^t\|[A-Za-z0-9_-]+'; then
    echo "ERROR: [$name] GOOD psql connection is not encrypted (ssl!=t or no cipher)" >&2
    exit 1
  fi
  echo "[$name] GOOD psql TLS query OK"
}

precheck_pg_plain() {
  local name="$1"
  local dir="$2"
  local port="$3"
  local ssl_mode=""
  local output=""
  if ! ssl_mode="$("$PSQL" -X -h "$dir" -p "$port" -U np_admin -d postgres -tA -c "SHOW ssl" 2>&1)"; then
    echo "ERROR: [$name] cannot read PostgreSQL ssl setting: $ssl_mode" >&2
    exit 1
  fi
  echo "[$name] SHOW ssl (expected off): $ssl_mode"
  if [[ "$ssl_mode" != "off" ]]; then
    echo "ERROR: [$name] PLAIN PostgreSQL fixture unexpectedly has ssl=$ssl_mode" >&2
    exit 1
  fi
  echo "[$name] PLAIN check: psql sslmode=require must be rejected ..."
  if output="$(PGPASSWORD="$TLS_PASSWORD" "$PSQL" -X "host=127.0.0.1 port=$port user=$TLS_USER dbname=np_tls sslmode=require" -tA -c "SELECT 1" 2>&1)"; then
    echo "ERROR: [$name] PLAIN PostgreSQL fixture unexpectedly accepted TLS" >&2
    exit 1
  fi
  echo "[$name] TLS rejected as expected: $(printf '%s' "$output" | head -n 1 | redact_stream)"
}

precheck_pg_tls_setting() {
  local name="$1"
  local dir="$2"
  local port="$3"
  local ssl_mode=""
  if ! ssl_mode="$("$PSQL" -X -h "$dir" -p "$port" -U np_admin -d postgres -tA -c "SHOW ssl" 2>&1)"; then
    echo "ERROR: [$name] cannot read PostgreSQL ssl setting: $ssl_mode" >&2
    exit 1
  fi
  if [[ "$ssl_mode" != "on" ]]; then
    echo "ERROR: [$name] TLS PostgreSQL fixture has ssl=$ssl_mode, want on" >&2
    exit 1
  fi
  echo "[$name] SHOW ssl=on"
}

mysql_setup_sql() {
  local file="$1"
  cat > "$file" <<'EOF'
CREATE DATABASE np_tls CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;
CREATE USER 'np_tls'@'%' IDENTIFIED BY '__NP_TLS_PASSWORD__';
GRANT ALL PRIVILEGES ON np_tls.* TO 'np_tls'@'%';
FLUSH PRIVILEGES;
EOF
}

pg_setup_sql() {
  local file="$1"
  cat > "$file" <<'EOF'
ALTER ROLE np_admin PASSWORD '__NP_ADMIN_PASSWORD__';
CREATE ROLE np_tls LOGIN PASSWORD '__NP_TLS_PASSWORD__';
CREATE DATABASE np_tls OWNER np_admin;
GRANT CONNECT ON DATABASE np_tls TO np_tls;
EOF
}

echo
echo "== [3/7] start isolated MySQL/PostgreSQL instances =="
start_mysql mysql-tls "$MYSQL_TLS_DIR" "$MYSQL_TLS_PORT" tls
start_mysql mysql-plain "$MYSQL_PLAIN_DIR" "$MYSQL_PLAIN_PORT" plain
if [[ "$MODE" == "runtime" ]]; then
  start_mysql mysql-runtime "$MYSQL_RUNTIME_DIR" "$RUNTIME_MYSQL_PORT" plain
fi
start_pg pg-tls "$PG_TLS_DIR" "$PG_TLS_PORT" tls
start_pg pg-plain "$PG_PLAIN_DIR" "$PG_PLAIN_PORT" plain
if [[ "$MODE" == "runtime" ]]; then
  start_pg pg-runtime "$PG_RUNTIME_DIR" "$RUNTIME_PG_PORT" plain
fi

echo
echo "== [4/7] create TLS and (optionally) runtime accounts =="
mysql_setup_sql "$RUN_DIR/mysql-tls-setup.sql"
run_mysql_sql_file mysql-tls "$MYSQL_TLS_DIR" "$RUN_DIR/mysql-tls-setup.sql"
mysql_setup_sql "$RUN_DIR/mysql-plain-setup.sql"
run_mysql_sql_file mysql-plain "$MYSQL_PLAIN_DIR" "$RUN_DIR/mysql-plain-setup.sql"
pg_setup_sql "$RUN_DIR/pg-tls-setup.sql"
run_pg_sql_file pg-tls "$PG_TLS_DIR" "$PG_TLS_PORT" postgres "$RUN_DIR/pg-tls-setup.sql"
pg_setup_sql "$RUN_DIR/pg-plain-setup.sql"
run_pg_sql_file pg-plain "$PG_PLAIN_DIR" "$PG_PLAIN_PORT" postgres "$RUN_DIR/pg-plain-setup.sql"

if [[ "$MODE" == "runtime" ]]; then
  cat > "$RUN_DIR/mysql-runtime-setup.sql" <<'EOF'
CREATE DATABASE np_runtime_ready CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;
CREATE DATABASE np_runtime_empty CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci;
CREATE USER 'np_admin'@'%' IDENTIFIED BY '__NP_ADMIN_PASSWORD__';
GRANT ALL PRIVILEGES ON np_runtime_ready.* TO 'np_admin'@'%';
CREATE USER 'np_runtime'@'%' IDENTIFIED BY '__NP_RUNTIME_PASSWORD__';
GRANT SELECT, INSERT, UPDATE, DELETE ON np_runtime_ready.* TO 'np_runtime'@'%';
-- MySQL does not persist or honor database-level USAGE (it is a no-op), so a
-- user with only global USAGE is denied the handshake database (ERROR 1044).
-- SELECT on the empty database lets the test account connect and read (no
-- tables exist) while still denying every DDL statement.
GRANT SELECT ON np_runtime_empty.* TO 'np_runtime'@'%';
FLUSH PRIVILEGES;
EOF
  run_mysql_sql_file mysql-runtime "$MYSQL_RUNTIME_DIR" "$RUN_DIR/mysql-runtime-setup.sql"

  cat > "$RUN_DIR/pg-runtime-setup.sql" <<'EOF'
ALTER ROLE np_admin PASSWORD '__NP_ADMIN_PASSWORD__';
CREATE ROLE np_runtime LOGIN PASSWORD '__NP_RUNTIME_PASSWORD__';
CREATE DATABASE np_runtime_ready OWNER np_admin;
CREATE DATABASE np_runtime_empty OWNER np_admin;
EOF
  run_pg_sql_file pg-runtime "$PG_RUNTIME_DIR" "$RUNTIME_PG_PORT" postgres "$RUN_DIR/pg-runtime-setup.sql"

  cat > "$RUN_DIR/pg-runtime-ready-policy.sql" <<'EOF'
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
GRANT USAGE ON SCHEMA public TO np_runtime;
GRANT CONNECT ON DATABASE np_runtime_ready TO np_runtime;
EOF
  run_pg_sql_file pg-runtime-ready-policy "$PG_RUNTIME_DIR" "$RUNTIME_PG_PORT" np_runtime_ready "$RUN_DIR/pg-runtime-ready-policy.sql"

  cat > "$RUN_DIR/pg-runtime-empty-policy.sql" <<'EOF'
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
GRANT USAGE ON SCHEMA public TO np_runtime;
GRANT CONNECT ON DATABASE np_runtime_empty TO np_runtime;
EOF
  run_pg_sql_file pg-runtime-empty-policy "$PG_RUNTIME_DIR" "$RUNTIME_PG_PORT" np_runtime_empty "$RUN_DIR/pg-runtime-empty-policy.sql"
fi

echo
echo "== [5/7] verify fixtures: GOOD TLS succeeds, PLAIN rejects TLS =="
precheck_mysql_tls_settings mysql-tls "$MYSQL_TLS_DIR"
precheck_mysql_good mysql-tls "$MYSQL_TLS_PORT" "$RUN_DIR/good-mysql-cli.log"
precheck_mysql_plain mysql-plain "$MYSQL_PLAIN_DIR" "$MYSQL_PLAIN_PORT"
precheck_pg_tls_setting pg-tls "$PG_TLS_DIR" "$PG_TLS_PORT"
precheck_pg_good pg-tls "$PG_TLS_PORT" "$RUN_DIR/good-pg-cli.log"
precheck_pg_plain pg-plain "$PG_PLAIN_DIR" "$PG_PLAIN_PORT"

echo
echo "== [6/7] prepare runtime schema (only with --runtime) =="
if [[ "$MODE" == "runtime" ]]; then
  echo "[runtime] building np CLI ..."
  if ! ( cd "$ROOT/apps/api-go" && go build -o "$RUN_DIR/np" ./cmd/np ) > "$RUN_DIR/build-np.log" 2>&1; then
    echo "ERROR: go build ./cmd/np failed" >&2
    tail -40 "$RUN_DIR/build-np.log" 2>/dev/null | redact_stream >&2 || true
    exit 1
  fi
  echo "[runtime] built $RUN_DIR/np"
  MYSQL_ADMIN_URL="mysql://$ADMIN_USER:$ADMIN_PASSWORD@127.0.0.1:$RUNTIME_MYSQL_PORT/np_runtime_ready?tls=false"
  PG_ADMIN_URL="postgres://$ADMIN_USER:$ADMIN_PASSWORD@127.0.0.1:$RUNTIME_PG_PORT/np_runtime_ready?sslmode=disable"
  echo "[runtime] applying migrations as admin to MySQL np_runtime_ready ..."
  if [[ "${NP_TLS_TEST_FAIL_STAGE:-}" == "migrate-mysql" ]]; then
    {
      printf 'simulated migration failure (injected via NP_TLS_TEST_FAIL_STAGE=migrate-mysql)\n'
      printf 'database: mysql://%s:%s@127.0.0.1:%s/np_runtime_ready?tls=false\n' "$ADMIN_USER" "$ADMIN_PASSWORD" "$RUNTIME_MYSQL_PORT"
      printf 'password=%s\n' "$ADMIN_PASSWORD"
    } 2>&1 | redact_stream > "$RUN_DIR/migrate-mysql.log"
    echo "ERROR: np migrate --apply failed for MySQL runtime database" >&2
    tail -20 "$RUN_DIR/migrate-mysql.log" >&2 || true
    exit 1
  fi
  # Admin credentials travel via DATABASE_URL in the environment, never in argv;
  # the CLI emits only safe status text and its output is redacted as well.
  if ! DATABASE_URL="$MYSQL_ADMIN_URL" "$RUN_DIR/np" migrate --apply 2>&1 | redact_stream > "$RUN_DIR/migrate-mysql.log"; then
    echo "ERROR: np migrate --apply failed for MySQL runtime database" >&2
    tail -20 "$RUN_DIR/migrate-mysql.log" >&2 || true
    exit 1
  fi
  redact_stream < "$RUN_DIR/migrate-mysql.log"
  echo "[runtime] applying migrations as admin to PostgreSQL np_runtime_ready ..."
  if ! DATABASE_URL="$PG_ADMIN_URL" "$RUN_DIR/np" migrate --apply 2>&1 | redact_stream > "$RUN_DIR/migrate-pg.log"; then
    echo "ERROR: np migrate --apply failed for PostgreSQL runtime database" >&2
    tail -20 "$RUN_DIR/migrate-pg.log" >&2 || true
    exit 1
  fi
  redact_stream < "$RUN_DIR/migrate-pg.log"
  cat > "$RUN_DIR/pg-runtime-ready-grants.sql" <<'EOF'
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO np_runtime;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO np_runtime;
EOF
  run_pg_sql_file pg-runtime-ready-grants "$PG_RUNTIME_DIR" "$RUNTIME_PG_PORT" np_runtime_ready "$RUN_DIR/pg-runtime-ready-grants.sql"
else
  echo "skipped (pass --runtime to create runtime databases/users and run TestRuntimeLeastPrivilege)"
fi

echo
echo "== [7/7] run Go integration tests =="
export NP_REQUIRE_TLS_INTEGRATION=1
export NP_TLS_MYSQL_GOOD_URL="mysql://$TLS_USER:$TLS_PASSWORD@127.0.0.1:$MYSQL_TLS_PORT/np_tls?tls=true&sslrootcert=$CERTS/ca.pem"
export NP_TLS_MYSQL_BAD_CA_URL="mysql://$TLS_USER:$TLS_PASSWORD@127.0.0.1:$MYSQL_TLS_PORT/np_tls?tls=true&sslrootcert=$CERTS/wrong-ca.pem"
export NP_TLS_MYSQL_BAD_HOST_URL="mysql://$TLS_USER:$TLS_PASSWORD@localhost:$MYSQL_TLS_PORT/np_tls?tls=true&sslrootcert=$CERTS/ca.pem"
export NP_TLS_MYSQL_PLAIN_URL="mysql://$TLS_USER:$TLS_PASSWORD@127.0.0.1:$MYSQL_PLAIN_PORT/np_tls?tls=true&sslrootcert=$CERTS/ca.pem"
export NP_TLS_POSTGRES_GOOD_URL="postgres://$TLS_USER:$TLS_PASSWORD@127.0.0.1:$PG_TLS_PORT/np_tls?sslmode=verify-full&sslrootcert=$CERTS/ca.pem"
export NP_TLS_POSTGRES_BAD_CA_URL="postgres://$TLS_USER:$TLS_PASSWORD@127.0.0.1:$PG_TLS_PORT/np_tls?sslmode=verify-full&sslrootcert=$CERTS/wrong-ca.pem"
export NP_TLS_POSTGRES_BAD_HOST_URL="postgres://$TLS_USER:$TLS_PASSWORD@localhost:$PG_TLS_PORT/np_tls?sslmode=verify-full&sslrootcert=$CERTS/ca.pem"
export NP_TLS_POSTGRES_PLAIN_URL="postgres://$TLS_USER:$TLS_PASSWORD@127.0.0.1:$PG_PLAIN_PORT/np_tls?sslmode=verify-full&sslrootcert=$CERTS/ca.pem"
ENV_NAMES=(
  NP_TLS_MYSQL_GOOD_URL
  NP_TLS_MYSQL_BAD_CA_URL
  NP_TLS_MYSQL_BAD_HOST_URL
  NP_TLS_MYSQL_PLAIN_URL
  NP_TLS_POSTGRES_GOOD_URL
  NP_TLS_POSTGRES_BAD_CA_URL
  NP_TLS_POSTGRES_BAD_HOST_URL
  NP_TLS_POSTGRES_PLAIN_URL
)

TEST_REGEX='^TestTLSVerificationIntegration$'
if [[ "$MODE" == "runtime" ]]; then
  export NP_REQUIRE_DB_INTEGRATION=1
  export NP_RUNTIME_MYSQL_URL="mysql://$RUNTIME_USER:$RUNTIME_PASSWORD@127.0.0.1:$RUNTIME_MYSQL_PORT/np_runtime_ready?tls=false"
  export NP_RUNTIME_MYSQL_EMPTY_URL="mysql://$RUNTIME_USER:$RUNTIME_PASSWORD@127.0.0.1:$RUNTIME_MYSQL_PORT/np_runtime_empty?tls=false"
  export NP_RUNTIME_POSTGRES_URL="postgres://$RUNTIME_USER:$RUNTIME_PASSWORD@127.0.0.1:$RUNTIME_PG_PORT/np_runtime_ready?sslmode=disable"
  export NP_RUNTIME_POSTGRES_EMPTY_URL="postgres://$RUNTIME_USER:$RUNTIME_PASSWORD@127.0.0.1:$RUNTIME_PG_PORT/np_runtime_empty?sslmode=disable"
  ENV_NAMES+=(
    NP_RUNTIME_MYSQL_URL
    NP_RUNTIME_MYSQL_EMPTY_URL
    NP_RUNTIME_POSTGRES_URL
    NP_RUNTIME_POSTGRES_EMPTY_URL
  )
  TEST_REGEX='^(TestTLSVerificationIntegration|TestRuntimeLeastPrivilege)$'
fi

if [[ "${NP_TLS_TEST_REDACTION_SELFTEST:-}" == "1" ]]; then
  # Synthetic probes only: the raw stdout/stderr lines prove the transcript
  # filter, and the file below proves the inner log filter. Both must contain
  # only [REDACTED] markers in saved evidence.
  echo "[selftest] redaction probe: raw stdout/stderr and log-file markers must be redacted"
  printf '[selftest] raw stdout password=%s\n' "$TLS_PASSWORD"
  printf '[selftest] raw stdout url=mysql://%s:%s@127.0.0.1:%s/np_tls?tls=true\n' "$TLS_USER" "$TLS_PASSWORD" "$MYSQL_TLS_PORT"
  printf '[selftest] raw stderr url=postgres://%s:%s@127.0.0.1:%s/np_runtime_ready?sslmode=disable\n' "$RUNTIME_USER" "$RUNTIME_PASSWORD" "$RUNTIME_PG_PORT" >&2
  {
    printf '[selftest] log-file password=%s\n' "$ADMIN_PASSWORD"
    printf '[selftest] log-file url=mysql://%s:%s@127.0.0.1:%s/np_runtime_ready?tls=false\n' "$ADMIN_USER" "$ADMIN_PASSWORD" "$RUNTIME_MYSQL_PORT"
  } 2>&1 | redact_stream | tee "$RUN_DIR/redaction-selftest.log"
fi

if [[ -n "$ENV_OUT_PATH" ]]; then
  if ! write_env_file "$ENV_OUT_PATH"; then
    echo "ERROR: failed to write env-out file; refusing to run Go tests: $ENV_OUT_PATH" >&2
    exit 1
  fi
  echo "[env] wrote sourceable env file (mode 600; values not printed): $ENV_OUT_PATH"
fi

echo "[go test] NS=internal/db -run '$TEST_REGEX' (GOCACHE=$GOCACHE)"
set +e
( cd "$ROOT/apps/api-go" && go test -count=1 -v -run "$TEST_REGEX" ./internal/db ) 2>&1 | redact_stream | tee "$RUN_DIR/go-test.log"
TEST_STATUS=${PIPESTATUS[0]}
set -e
if [[ "$TEST_STATUS" -ne 0 ]]; then
  echo "FAIL: go test exited with status $TEST_STATUS" >&2
  echo "run dir: $RUN_DIR"
  exit 1
fi

echo
echo "PASS: TLS integration tests passed (mode=$MODE)"
if [[ "$MODE" == "runtime" ]]; then
  echo "PASS: runtime least-privilege integration tests passed"
fi
echo "evidence: $LOG_ROOT/${RUN_DIR##*/}"
if [[ -n "$ENV_OUT_PATH" ]]; then
  echo "env file: $ENV_OUT_PATH (mode 600; source it with NP_TLS_KEEP=1 to reuse these instances)"
fi

if [[ "$VERIFY_LOCAL" == 1 ]]; then
  # 仅使用本轮刚建的两个 PLAIN 实例，TLS 验证和运行账号使用各自的独立库。
  printf '%s\n' "ALTER USER 'root'@'localhost' IDENTIFIED BY '__NP_ADMIN_PASSWORD__';" > "$RUN_DIR/local-admin.sql"
  render_sql_template "$RUN_DIR/local-admin.sql" | mysql_root "$MYSQL_PLAIN_DIR"
  fixture="$NP_RUN_WORK/fixture.env"
  NP_DB_ADMIN_MYSQL_URL="mysql://root:$ADMIN_PASSWORD@127.0.0.1:$MYSQL_PLAIN_PORT/mysql?tls=false" \
    NP_DB_ADMIN_POSTGRES_URL="postgres://np_admin:$ADMIN_PASSWORD@127.0.0.1:$PG_PLAIN_PORT/postgres?sslmode=disable" \
    NP_MYSQL_BIN="$MYSQL" NP_PG_PSQL="$PSQL" NP_LOCAL_MYSQL_PUBLIC_KEY="$MYSQL_PLAIN_DIR/data/public_key.pem" NP_FIXTURE_ALLOW_REMOTE=0 \
    bash "$ROOT/scripts/verify-db-fixture.sh" --env-out "$fixture" --prefix "np_${NP_RUN_ID:0:12}" \
      --identity-out "$NP_RUN_EVIDENCE/databases.json" --e2e-rounds 3
  # shellcheck disable=SC1090
  source "$fixture"
  NP_REQUIRE_DB_INTEGRATION=1 NP_VERIFY_REAL_DB=1 NP_VERIFY_REAL_DB_SCOPE=all \
    NP_VERIFY_BUILD_ROUNDS=3 NP_VERIFY_E2E_ROUNDS=3 NP_VERIFY_E2E_ENGINES=sqlite,mysql,postgres \
    bash "$ROOT/scripts/verify.sh"
fi
