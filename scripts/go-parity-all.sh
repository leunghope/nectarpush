#!/usr/bin/env bash
#
# One-command HTTP parity gate: runs every group in scripts/go-parity/cases/
# with the right fixture database and prints pass/diff counts.
#
#   bash scripts/go-parity-all.sh                 # all groups
#   bash scripts/go-parity-all.sh push options    # a subset (debugging)
#   bash scripts/go-parity-all.sh --replay        # explicit Go-only pinned replay (default)
#
# Environment:
#   NP_PARITY_GO_PORT     first Go API port              (default 3200; each
#                         group takes the next free port so the managed run
#                         never registers the same port twice)
#   NP_SEED_PORT          port used while seeding the db (default 3199)
#   NP_PARITY_UPSTREAM_PORT  channels-test fake upstream (default 3279; if that
#                         port is busy the script tries 3280..3290 instead of
#                         killing whatever is listening)
#
# Fixtures are rebuilt from scratch on every run:
#   seed.db                    scripts/go-parity/seed-db.sh
#   push-fixture.db            build-push-fixture.sh (push/push-auth/push-query)
#   webhooks-trigger.db        build-fixture-db.sh on top of push-fixture.db
#   options.db / update.db     build-fixture-db.sh (root gate cleared + admin)
#   me.db                      build-fixture-db.sh (pinned ServerAddress)
#   messages.db                build-fixture-db.sh (fixed messages/deliveries)
#   channels-test.db           channels-test-fixture.cjs
#
# Only the Go API and deterministic fixture helpers are started:
#   python3 fixture-server.py  127.0.0.1:3399  (options OIDC, update release API)
#   node channels-test-upstream.cjs 127.0.0.1:3279 (independent mock upstream fixture)
# Node.js is retained only for independent fixture tooling, never as an API backend.
# The fixture-server port is fixed by the case files (3399 is written into the
# request bodies), so the script refuses to start if it is already in use. The
# channels-test upstream port lives only in the fixture database, which this
# script builds itself, so a busy 3279 falls back to the next free port instead
# of killing an unrelated process.
#
# Exit codes: 0 = every group 0 diff; 1 = at least one diff/failure;
#             2 = setup error (db/fixture/server/port).
set -uo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR" || exit 2

GO_PORT="${NP_PARITY_GO_PORT:-3200}"
SEED_PORT="${NP_SEED_PORT:-3199}"
FIXTURE_PORT=3399
UPSTREAM_PORT="${NP_PARITY_UPSTREAM_PORT:-3279}"
GO_PORT_CURSOR="$GO_PORT"
GROUP_GO_PORT=""

source "$ROOT_DIR/scripts/lifecycle.sh"
np_enter parity "$@"
TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/np-parity-all.XXXXXX")" || exit 2
FIXTURE_PID=""
UPSTREAM_PID=""

cleanup() {
  local rc=$? pid
  trap - EXIT
  for pid in "$FIXTURE_PID" "$UPSTREAM_PID"; do
    [[ -n "$pid" ]] || continue
    np_lifecycle stop "$pid" || { [[ $rc != 0 ]] || rc=73; }
  done
  exit "$rc"
}
trap cleanup EXIT
np_exit_signals

die() {
  echo "[all] ERROR: $*" >&2
  exit 2
}

port_in_use() {
  lsof -nP -iTCP:"$1" -sTCP:LISTEN >/dev/null 2>&1
}

next_go_port() {
  local candidate="$GO_PORT_CURSOR"
  while [ "$candidate" -le 65535 ]; do
    case "$candidate" in
      "$FIXTURE_PORT"|"$UPSTREAM_PORT"|"$SEED_PORT") ;;
      *)
        if ! port_in_use "$candidate"; then
          GO_PORT_CURSOR=$((candidate + 1))
          GROUP_GO_PORT="$candidate"
          return 0
        fi
        ;;
    esac
    candidate=$((candidate + 1))
  done
  return 1
}

wait_http() {
  local url="$1" name="$2" i
  for i in $(seq 1 100); do
    if curl -fsS -o /dev/null --max-time 1 "$url" 2>/dev/null; then
      return 0
    fi
    sleep 0.1
  done
  echo "[all] ERROR: $name did not become ready at $url" >&2
  return 1
}

command -v curl >/dev/null 2>&1 || die "curl not found"
command -v sqlite3 >/dev/null 2>&1 || die "sqlite3 not found"
command -v python3 >/dev/null 2>&1 || die "python3 not found"
command -v node >/dev/null 2>&1 || die "node not found"

mode=replay
baseline=scripts/go-parity/node.sha256
case "${1:-}" in
  --replay)
    [ "$#" -eq 1 ] && [ -s "$baseline" ] || die "replay requires the full fixed baseline"
    shift ;;
  --record)
    die "record mode was removed: the retired Node backend cannot regenerate independent expectations" ;;
esac
[ -s "$baseline" ] || die "fixed baseline is missing or empty: $baseline"
unset npm_package_version NP_API_RUNTIME

if port_in_use "$FIXTURE_PORT"; then
  die "port $FIXTURE_PORT is already in use; cases/options.txt hardcodes it. Free it or stop the other process, then re-run."
fi

# The channels-test upstream URL is baked into the fixture database, so a busy
# default port can fall back without touching the case files.
if port_in_use "$UPSTREAM_PORT"; then
  echoed=0
  for p in $(seq 3280 3290); do
    if ! port_in_use "$p"; then
      UPSTREAM_PORT="$p"
      echo "[all] port 3279 is busy; channels-test upstream will use $p"
      echoed=1
      break
    fi
  done
  [ "$echoed" -eq 1 ] || die "no free port in 3279..3290 for the channels-test upstream"
fi

echo "[all] work dir: $TMP_DIR"
echo "[all] mode=$mode go port base=$GO_PORT seed port=$SEED_PORT"
binary="$TMP_DIR/np-go"
env -u GOROOT go -C apps/api-go build -o "$binary" ./cmd/np || die "Go build failed"
seed_binary="$binary"
awk '{print $1}' "$baseline" | LC_ALL=C sort -u >"$TMP_DIR/groups" || die "cannot read baseline"
for f in scripts/go-parity/cases/*.txt; do basename "$f" .txt; done | LC_ALL=C sort >"$TMP_DIR/current"
cmp -s "$TMP_DIR/groups" "$TMP_DIR/current" || die "case groups differ from baseline"

# ---------------------------------------------------------------- fixtures
echo "[all] seeding database ..."
NP_SEED_PORT="$SEED_PORT" bash scripts/go-parity/seed-db.sh "$TMP_DIR/seed.db" "$seed_binary" \
  >"$TMP_DIR/seed.log" 2>&1 || { tail -20 "$TMP_DIR/seed.log" >&2; die "seed-db.sh failed (log: $TMP_DIR/seed.log)"; }

# Pin the synthetic seed time so created_at response fields stay deterministic.
changed=$(sqlite3 "$TMP_DIR/seed.db" "UPDATE User SET createdAt=1700000000000 WHERE role='root'; SELECT changes();") || die "cannot set seed time"
[ "$changed" = 1 ] || die "expected one seeded root"

echo "[all] building fixtures ..."
bash scripts/go-parity/build-push-fixture.sh "$TMP_DIR/seed.db" "$TMP_DIR/push-fixture.db" \
  >"$TMP_DIR/fixture-push.log" 2>&1 || { tail -20 "$TMP_DIR/fixture-push.log" >&2; die "push fixture failed"; }

for spec in "webhooks-trigger:$TMP_DIR/push-fixture.db:$TMP_DIR/webhooks-trigger.db" \
            "options:$TMP_DIR/seed.db:$TMP_DIR/options.db" \
            "update:$TMP_DIR/seed.db:$TMP_DIR/update.db" \
            "me:$TMP_DIR/seed.db:$TMP_DIR/me.db" \
            "messages:$TMP_DIR/seed.db:$TMP_DIR/messages.db"; do
  kind="${spec%%:*}"
  rest="${spec#*:}"
  base="${rest%%:*}"
  out="${rest#*:}"
  bash scripts/go-parity/build-fixture-db.sh "$kind" "$base" "$out" \
    >"$TMP_DIR/fixture-$kind.log" 2>&1 || { tail -20 "$TMP_DIR/fixture-$kind.log" >&2; die "$kind fixture failed"; }
done

NP_UPSTREAM_BASE="http://127.0.0.1:$UPSTREAM_PORT" \
  node scripts/go-parity/channels-test-fixture.cjs "$TMP_DIR/seed.db" "$TMP_DIR/channels-test.db" \
  >"$TMP_DIR/fixture-channels-test.log" 2>&1 || { tail -20 "$TMP_DIR/fixture-channels-test.log" >&2; die "channels-test fixture failed"; }

# ---------------------------------------------------------------- servers
FIXTURE_INTENT=$(np_lifecycle intent fixture "$FIXTURE_PORT") || exit 73
python3 scripts/go-parity/fixture-server.py "$FIXTURE_PORT" \
  >"$TMP_DIR/fixture-server.log" 2>&1 &
FIXTURE_PID=$!
if ! np_lifecycle track fixture "$FIXTURE_PID" "$FIXTURE_PORT" --intent "$FIXTURE_INTENT"; then
  np_lifecycle intent-close "$FIXTURE_INTENT" --reason start-failed >/dev/null 2>&1 || true
  exit 73
fi

UPSTREAM_INTENT=$(np_lifecycle intent fixture "$UPSTREAM_PORT") || exit 73
NP_UPSTREAM_PORT="$UPSTREAM_PORT" node scripts/go-parity/channels-test-upstream.cjs \
  >"$TMP_DIR/upstream.log" 2>&1 &
UPSTREAM_PID=$!
if ! np_lifecycle track fixture "$UPSTREAM_PID" "$UPSTREAM_PORT" --intent "$UPSTREAM_INTENT"; then
  np_lifecycle intent-close "$UPSTREAM_INTENT" --reason start-failed >/dev/null 2>&1 || true
  exit 73
fi

wait_http "http://127.0.0.1:$FIXTURE_PORT/release.json" "fixture-server" || die "fixture server failed to start"
wait_http "http://127.0.0.1:$UPSTREAM_PORT/hook" "channels-test upstream" || die "upstream failed to start"

# ---------------------------------------------------------------- groups
if [ $# -gt 0 ]; then
  groups=("$@")
else
  groups=()
  for f in scripts/go-parity/cases/*.txt; do
    groups+=("$(basename "$f" .txt)")
  done
fi

db_for_group() {
  case "$1" in
    push|push-auth|push-query) echo "$TMP_DIR/push-fixture.db" ;;
    webhooks-trigger)          echo "$TMP_DIR/webhooks-trigger.db" ;;
    options)                   echo "$TMP_DIR/options.db" ;;
    update)                    echo "$TMP_DIR/update.db" ;;
    me)                        echo "$TMP_DIR/me.db" ;;
    messages)                  echo "$TMP_DIR/messages.db" ;;
    channels-test)             echo "$TMP_DIR/channels-test.db" ;;
    *)                         echo "$TMP_DIR/seed.db" ;;
  esac
}

total_cases=0
total_pass=0
total_diff=0
failed_groups=()
declare -a rows=()

for g in "${groups[@]}"; do
  case_file="scripts/go-parity/cases/$g.txt"
  if [ ! -f "$case_file" ]; then
    echo "[all] ERROR: unknown group '$g' ($case_file not found)" >&2
    failed_groups+=("$g")
    rows+=("$(printf '%-18s %6s %6s %6s %5s' "$g" "-" "-" "-" "NOFILE")")
    continue
  fi

  db="$(db_for_group "$g")"
  log="$TMP_DIR/group-$g.log"
  next_go_port || die "no free Go API port at or above $GO_PORT"
  group_go_port="$GROUP_GO_PORT"
  echo ""
  echo "[all] === $g ($(basename "$db"), go port $group_go_port) ==="

  if [ "$g" = "update" ]; then
    env -u APP_VERSION -u UPDATE_CHECK_URL \
      APP_VERSION=1.2.3 UPDATE_CHECK_URL="http://127.0.0.1:$FIXTURE_PORT/release.json" \
      NP_PARITY_GO_PORT="$group_go_port" \
      bash scripts/go-http-parity.sh "$db" "$g" replay "$binary" >"$log" 2>&1
  else
    env -u APP_VERSION -u UPDATE_CHECK_URL \
      NP_PARITY_GO_PORT="$group_go_port" \
      bash scripts/go-http-parity.sh "$db" "$g" replay "$binary" >"$log" 2>&1
  fi

  rc=$?
  line="$(grep -E '^\[parity\] [0-9]+ case\(s\), [0-9]+ pass, [0-9]+ diff\(s\)' "$log" | tail -1)"
  if [ -z "$line" ]; then
    echo "[all] $g: exit $rc, no summary line (setup failure)"
    tail -20 "$log" >&2
    failed_groups+=("$g")
    rows+=("$(printf '%-18s %6s %6s %6s %5s' "$g" "-" "-" "-" "$rc")")
    continue
  fi

  read -r cases pass diff <<<"$(printf '%s\n' "$line" | sed -E 's/^\[parity\] ([0-9]+) case\(s\), ([0-9]+) pass, ([0-9]+) diff\(s\).*/\1 \2 \3/')"
  total_cases=$((total_cases + cases))
  total_pass=$((total_pass + pass))
  total_diff=$((total_diff + diff))

  status="PASS"
  if [ "$rc" -ne 0 ] || [ "$diff" -ne 0 ]; then
    status="FAIL"
    failed_groups+=("$g")
    echo "[all] $g: $cases case(s), $pass pass, $diff diff, exit $rc  <-- FAIL"
    grep -E 'DIFF|evidence|parity-' "$log" | tail -10 >&2
    tail -15 "$log" >&2
  else
    echo "[all] $g: $cases case(s), $pass pass, $diff diff, exit $rc"
  fi
  rows+=("$(printf '%-18s %6s %6s %6s %5s %s' "$g" "$cases" "$pass" "$diff" "$rc" "$status")")
done

echo ""
echo "[all] ================= summary ================="
printf '%-18s %6s %6s %6s %5s\n' "group" "cases" "pass" "diff" "exit"
for row in "${rows[@]}"; do
  printf '%s\n' "$row"
done
printf '%-18s %6s %6s %6s\n' "TOTAL" "$total_cases" "$total_pass" "$total_diff"
printf '%s\n' "${rows[@]}" > "$NP_RUN_EVIDENCE/parity.txt" || exit 73
echo "[all] evidence: $NP_RUN_EVIDENCE/parity.txt"

if [ "${#failed_groups[@]}" -gt 0 ]; then
  echo "[all] FAILED groups: ${failed_groups[*]}" >&2
  exit 1
fi

echo "[all] all ${#groups[@]} group(s) passed with 0 diff against the pinned baseline"
exit 0
