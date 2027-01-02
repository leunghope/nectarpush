#!/usr/bin/env bash
#
# Go-only HTTP fixed-baseline replay harness.
#
#   bash scripts/go-http-parity.sh <db-file> <group> [replay] [go-binary]
#
# Starts only the Go API (apps/api-go/cmd/np) against a temporary copy of
# <db-file>, then replays scripts/go-parity/cases/<group>.txt and compares each
# normalized response digest with the pinned independent baseline
# scripts/go-parity/node.sha256. Expected values are never regenerated from Go.
#
# Port: 127.0.0.1:3200 (NP_PARITY_GO_PORT). The script refuses an occupied port.
#
# Case format (one case per line):
#   METHOD PATH [JSON body] [#directive ...]
# Lines starting with # are comments. Directives sit at the END of the line,
# after the body, in any order and any number of times:
#
#   #cookies:<jar>        Send and receive cookies through jar <jar> in the
#                         temporary Go replay workspace. Jars are removed on
#                         exit through the managed run.
#   #login:<user>:<pass>  Before the case runs, POST /api/auth/login to the Go
#                         backend and store the resulting Set-Cookie in that
#                         jar, then send the case. Implies
#                         #cookies:login when no #cookies is given; the two can
#                         be combined (#login:root:123456 #cookies:admin logs
#                         in as root into jar "admin"). The login status of
#                         each side is added to the normalized output as
#                         "login-status=<code>", and any non-200 login fails
#                         the case even if the two sides agree: a case whose
#                         precondition failed must never look green.
#   #mask:<key1>,<key2>   (existing) Mask object values by KEY NAME, at any
#                         depth, with "<MASK>". Appends to the default rules
#                         for that case only.
#   #maskJson:<path>      Mask every value at a jq-style path with "<MASKED>".
#                         Path syntax: dot-separated object keys; "[]" matches
#                         every element of an array; "[<n>]" matches one index;
#                         a leading "$" or "." is optional. Examples:
#                           #maskJson:.data.created_at
#                           #maskJson:.data.items[].id
#                           #maskJson:$.data.items[].uuid
#                         A path that matches nothing is a no-op. Several
#                         #maskJson directives may be given.
#   #header:<Name>:<Value>
#                         (T3.12) Send an extra request header. Repeatable; the
#                         value runs to the end of the line, so it may contain
#                         spaces. Examples:
#                           #header:Authorization:Bearer tok-abc-123
#                           #header:Content-Type:application/xml
#                         A #header:Content-Type replaces the harness default
#                         "application/json" instead of being sent alongside it,
#                         which is how the 415 cases are expressed. Header names
#                         are matched case-insensitively for that rule.
#   #bodyPad:<n>          (T3.12) Append <n> bytes of "x" to the case body and
#                         send the result from a temp file (curl --data-binary)
#                         instead of argv, because the body may exceed the
#                         platform ARG_MAX. Used to reach Fastify's 1 MiB body
#                         limit in the 413 cases.
#
# Normalization rules (applied to BOTH sides before diffing):
#   1. set-cookie header values are replaced with "<COOKIE>" (count preserved).
#   2. content-type loses its charset/parameters and is lowercased
#      ("application/json; charset=utf-8" == "application/json").
#   3. JSON object keys matching
#      createdAt|updatedAt|expiresAt|startedAt|finishedAt|lastSeenAt|onlineAt|lastSyncAt
#      whose value is an integer > 1e11 become "<TS>".
#   4. Per-case #mask keys become "<MASK>", per-case #maskJson paths become
#      "<MASKED>".
#   5. JSON is canonicalized with `jq -S`, so key order is ignored; non-JSON
#      (or empty) bodies are compared raw.
#   Escaping whole responses is forbidden: only the listed rules above apply.
#
# Login-capable databases: the baseline /tmp/np-baseline.db has a root password
# that is NOT 123456 (it was changed by hand). Cases that log in must run
# against a database produced by
#   bash scripts/go-parity/seed-db.sh /tmp/np-seed.db
#
# Exit codes: 0 = every case empty diff; 1 = at least one diff (the group log
# records only counts; raw response bodies are not retained);
# 2 = usage/setup failure (bad args, occupied port, invalid #maskJson path,
# build or startup failure).
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

usage() {
	echo "usage: bash scripts/go-http-parity.sh <db-file> <group>" >&2
	exit 2
}

[ $# -eq 2 ] || [ $# -eq 4 ] || usage
MODE="${3:-replay}"
BINARY="${4:-}"
case "$MODE" in
	replay) ;;
	*) echo "[parity] ERROR: only fixed-baseline replay is supported (the Node backend is retired)" >&2; exit 2 ;;
esac
DB_ARG="$1"
GROUP="$2"

if [ ! -f "$DB_ARG" ]; then
	echo "[parity] ERROR: db file not found: $DB_ARG" >&2
	exit 2
fi
DB="$(cd "$(dirname "$DB_ARG")" && pwd)/$(basename "$DB_ARG")"

CASES="$ROOT/scripts/go-parity/cases/$GROUP.txt"
if [ ! -f "$CASES" ]; then
	echo "[parity] ERROR: case file not found: $CASES" >&2
	exit 2
fi

GO_PORT="${NP_PARITY_GO_PORT:-3200}"
GO_BASE="http://127.0.0.1:$GO_PORT"

# One fixed pair for both sides: later session/credential tasks need the two
# processes to agree on these secrets in order to be mutually readable.
SESSION_SECRET_VALUE="np-parity-fixed-session-secret"
ENCRYPTION_KEY_VALUE="np-parity-fixed-encryption-key"
TS_KEY_RE='^(createdAt|updatedAt|expiresAt|startedAt|finishedAt|lastSeenAt|onlineAt|lastSyncAt)$'

# The normalization program is kept in one place (between the JQ markers) so
# scripts/go-parity/tests/normalize-fixtures.sh can run the exact same text on
# fixtures instead of a copy that could drift.
JQ_NORMALIZE="$(cat <<'JQ'
def masklist: ($masks | split(",") | map(select(length > 0)));

def seg_match($segs; $p):
	(($p | length) == ($segs | length))
	and ([range(0; ($segs | length)) as $i
		| (($segs[$i] == "*") and (($p[$i] | type) == "number"))
		  or ((($segs[$i] | type) == "number") and ($p[$i] == $segs[$i]))
		  or ((($segs[$i] | type) == "string") and ($p[$i] == $segs[$i]))]
		 | all);

# Collect every matching path first, then set them deepest-first: replacing a
# container before its children would break setpath().
# NOTE: the parameter must NOT be named $paths — inside the body a bare
# `paths` then resolves to the parameter value instead of the builtin filter,
# which silently yields zero hits. Same reason the caller passes $want.
def mask_paths($want):
	[paths | . as $p | select(any($want[]; seg_match(.; $p)))] as $hits
	| reduce ($hits | sort_by(length) | reverse)[] as $p
		(. ; setpath($p; $masked));

def mask_keys($masks; $tsre):
	walk(
		if type == "object" then
			with_entries(
				.key as $k |
				if (($k | test($tsre)) and ((.value | type) == "number") and (.value > 100000000000))
				then .value = "<TS>"
				elif ((masklist | index($k)) != null)
				then .value = "<MASK>"
				else . end
			)
		else . end
	);

mask_paths($want) | mask_keys($masks; $tsre)
JQ
)"

command -v jq >/dev/null 2>&1 || {
	echo "[parity] ERROR: jq is required for response normalization" >&2
	exit 2
}

# Refuse to clobber anything we did not start ourselves.
for port in "$GO_PORT"; do
	if lsof -nP -iTCP:"$port" -sTCP:LISTEN >/dev/null 2>&1; then
		echo "[parity] ERROR: port $port is already in use; refusing to touch it" >&2
		exit 2
	fi
done

source "$ROOT/scripts/lifecycle.sh"
np_enter parity "$@"
TMP="$(mktemp -d "${TMPDIR:-/tmp}/np-parity.XXXXXX")"
GO_PID=""
GO_TRACKED=0

cleanup() {
  local rc=$? i
  trap - EXIT
  if [[ -n "$GO_PID" ]]; then
    if [[ "$GO_TRACKED" == "1" ]]; then
      np_lifecycle stop "$GO_PID" || { [[ $rc != 0 ]] || rc=73; }
    else
      # Registration failed after spawn: the process is not in the run ledger,
      # so terminate the child we started normally before exiting.
      kill -TERM "$GO_PID" 2>/dev/null || true
      for i in $(seq 1 150); do
        kill -0 "$GO_PID" 2>/dev/null || break
        sleep 0.2
      done
      if kill -0 "$GO_PID" 2>/dev/null; then
        echo "[parity] ERROR: unregistered Go API pid $GO_PID did not exit after TERM" >&2
        [[ $rc != 0 ]] || rc=73
      fi
    fi
  fi
  exit "$rc"
}
trap cleanup EXIT
np_exit_signals

mkdir -p "$TMP/jars"

# Independent DB copies (plus WAL/SHM sidecars when the baseline uses WAL).
for suffix in "" "-wal" "-shm"; do
	if [ -f "$DB$suffix" ]; then
		cp "$DB$suffix" "$TMP/go.db$suffix" || exit 2
	fi
done

echo "[parity] mode=$MODE group=$GROUP go=$GO_BASE"
if [ -z "$BINARY" ]; then
	BINARY="$TMP/np-go"
	echo "[parity] building Go binary"
	(cd "$ROOT/apps/api-go" && env -u GOROOT go build -o "$BINARY" ./cmd/np) || {
		echo "[parity] ERROR: go build ./cmd/np failed" >&2
		exit 2
	}
fi
echo "[parity] starting Go API"
API_INTENT=$(np_lifecycle intent api "$GO_PORT") || exit 73
(
	cd "$ROOT/apps/api-go" || exit 1
	exec env -u GOROOT PORT="$GO_PORT" \
		DATABASE_URL="file:$TMP/go.db" \
		SESSION_SECRET="$SESSION_SECRET_VALUE" \
		ENCRYPTION_KEY="$ENCRYPTION_KEY_VALUE" \
		TZ=Asia/Shanghai \
		"$BINARY"
) >"$TMP/go.log" 2>&1 &
GO_PID=$!
if ! np_lifecycle track api "$GO_PID" "$GO_PORT" --intent "$API_INTENT"; then
	np_lifecycle intent-close "$API_INTENT" --reason start-failed >/dev/null 2>&1 || true
	exit 73
fi
GO_TRACKED=1

wait_health() {
	local name="$1" base="$2" pid="$3" log="$4"
	local i code
	for i in $(seq 1 120); do
		if ! kill -0 "$pid" 2>/dev/null; then
			echo "[parity] ERROR: $name exited during startup; log tail:" >&2
			tail -20 "$log" >&2
			return 1
		fi
		code="$(curl -s --max-time 2 -o /dev/null -w '%{http_code}' "$base/api/health" || true)"
		[ "$code" = "200" ] && return 0
		sleep 0.5
	done
	echo "[parity] ERROR: $name did not answer 200 on /api/health within 60s; log tail:" >&2
	tail -20 "$log" >&2
	return 1
}

wait_health "Go" "$GO_BASE" "$GO_PID" "$TMP/go.log" || exit 2
echo "[parity] ready"

# ---------------------------------------------------------------------------
# Cookie jars
# ---------------------------------------------------------------------------
# <jar> is a logical name within the temporary replay workspace.
jar_path() { # $1 = side (go), $2 = jar name
	printf '%s/jars/%s.%s' "$TMP" "$2" "$1"
}

do_login() { # $1 = side, $2 = base, $3 = jar file, $4 = user:pass
	local side="$1" base="$2" jar="$3" cred="$4"
	local user="${cred%%:*}" pass="${cred#*:}" payload status
	payload="$(jq -nc --arg u "$user" --arg p "$pass" '{username:$u,password:$p}')"
	touch "$jar"
	status="$(curl -sS --max-time 15 -X POST "$base/api/auth/login" \
		-H 'Accept: application/json' \
		-H 'Content-Type: application/json' \
		--data-raw "$payload" \
		-b "$jar" -c "$jar" \
		-D "$TMP/$side-login.headers" -o "$TMP/$side-login.body" \
		-w '%{http_code}' 2>>"$TMP/curl-$side.err")"
	[ -n "$status" ] || status="CURL_FAILED"
	printf '%s' "$status"
}

# ---------------------------------------------------------------------------
# Normalization helpers
# ---------------------------------------------------------------------------

content_type_of() {
	# Strip parameters and lowercase. Multiple content-type headers are not
	# expected; use the last one like HTTP clients do.
	grep -i '^content-type:' "$1" 2>/dev/null | tail -1 | cut -d: -f2- |
		tr -d '\r' | sed -E 's/;.*$//' | tr '[:upper:]' '[:lower:]' |
		awk '{$1 = $1; print}'
}

cookie_markers() {
	# Emit one marker per header. BSD seq 1 0 would emit two for an empty set.
	awk 'tolower($0) ~ /^set-cookie:/ { print "<COOKIE>" }' "$1"
}

json_str() { jq -Rn --arg s "$1" '$s'; }

# Translate a #maskJson path into a jq path array (JSON text on stdout):
#   .data.items[].id  ->  ["data","items","*","id"]
#   $.data.items[0].id -> ["data","items",0,"id"]
# Returns non-zero when the path is malformed.
maskjson_path_to_json() {
	local raw="$1" key="" bracket="" c i
	local in_bracket=0
	local parts=""

	raw="${raw#\$}"
	raw="${raw#.}"
	raw="${raw%.}"
	[ -n "$raw" ] || return 1

	for ((i = 0; i < ${#raw}; i++)); do
		c="${raw:i:1}"
		if [ "$in_bracket" -eq 1 ]; then
			if [ "$c" = "]" ]; then
				in_bracket=0
				if [ -z "$bracket" ]; then
					parts="$parts${parts:+,}\"*\""
				elif [[ "$bracket" =~ ^[0-9]+$ ]]; then
					parts="$parts${parts:+,}$bracket"
				else
					return 1
				fi
				bracket=""
			else
				bracket="$bracket$c"
			fi
			continue
		fi
		case "$c" in
		".")
			if [ -n "$key" ]; then
				parts="$parts${parts:+,}$(json_str "$key")"
				key=""
			fi
			;;
		"[")
			if [ -n "$key" ]; then
				parts="$parts${parts:+,}$(json_str "$key")"
				key=""
			fi
			in_bracket=1
			;;
		"]")
			return 1
			;;
		*) key="$key$c" ;;
		esac
	done

	[ "$in_bracket" -eq 0 ] || return 1
	if [ -n "$key" ]; then
		parts="$parts${parts:+,}$(json_str "$key")"
	fi
	[ -n "$parts" ] || return 1
	printf '[%s]' "$parts"
}

normalize_json() {
	# $1 = body file, $2 = #mask key list, $3 = JSON array of #maskJson paths
	local file="$1" masks="$2" paths="$3"
	jq -S --arg tsre "$TS_KEY_RE" --arg masks "$masks" \
		--argjson want "$paths" --arg masked "<MASKED>" \
		"$JQ_NORMALIZE" "$file"
}

normalize_body() {
	local file="$1" masks="$2" paths="$3"
	if jq -e . "$file" >/dev/null 2>&1; then
		normalize_json "$file" "$masks" "$paths"
	else
		cat "$file"
	fi
}

build_normalized() {
	local headers="$1" body="$2" masks="$3" paths="$4" status="$5" login_status="$6" out="$7"
	{
		echo "status=$status"
		if [ -n "$login_status" ]; then
			echo "login-status=$login_status"
		fi
		echo "content-type=$(content_type_of "$headers")"
		echo "set-cookie:"
		cookie_markers "$headers"
		echo "body:"
		normalize_body "$body" "$masks" "$paths"
	} >"$out"
}

run_case() {
	local side="$1" base="$2" status_file="$3" headers_file="$4" body_file="$5"
	local jar="$6"
	local status
	local -a jar_args=()
	if [ -n "$jar" ]; then
		touch "$jar"
		jar_args=(-b "$jar" -c "$jar")
	fi
	# #header:<Name>:<Value> — sent as given, in declaration order. The harness
	# default "Content-Type: application/json" is only added when the case sends
	# a body and did not override the content type itself.
	local -a header_args=()
	local h
	for ((h = 0; h < CASE_HEADER_COUNT; h++)); do
		header_args+=(-H "${CASE_HEADER_NAMES[$h]}: ${CASE_HEADER_VALUES[$h]}")
	done
	# #bodyPad:<n> — append n 'x' bytes and send from a file, so a multi-MiB body
	# never has to fit in argv (macOS ARG_MAX is 1 MiB).
	local -a body_args=()
	if [ "$CASE_BODY_PAD" -gt 0 ]; then
		local padded="$TMP/padded-$side.body"
		printf '%s' "$CASE_BODY" >"$padded"
		head -c "$CASE_BODY_PAD" /dev/zero | tr '\0' 'x' >>"$padded"
		body_args=(--data-binary "@$padded")
	elif [ -n "$CASE_BODY" ]; then
		body_args=(--data-raw "$CASE_BODY")
	fi
	local -a ct_args=()
	if [ ${#body_args[@]} -gt 0 ] && [ "$CASE_HEADER_HAS_CT" -eq 0 ]; then
		ct_args=(-H 'Content-Type: application/json')
	fi
	status="$(curl -sS --max-time 15 -X "$CASE_METHOD" "$base$CASE_PATH" \
		-H 'Accept: application/json' \
		${ct_args[@]+"${ct_args[@]}"} \
		${body_args[@]+"${body_args[@]}"} \
		${header_args[@]+"${header_args[@]}"} \
		${jar_args[@]+"${jar_args[@]}"} \
		-D "$headers_file" -o "$body_file" -w '%{http_code}' 2>>"$TMP/curl-$side.err")"
	if [ -z "$status" ]; then
		status="CURL_FAILED"
	fi
	echo "$status" >"$status_file"
	if [ -s "$TMP/curl-$side.err" ]; then
		echo "[parity] curl warning ($side): $(tail -1 "$TMP/curl-$side.err")" >&2
	fi
}

# ---------------------------------------------------------------------------
# Replay cases
# ---------------------------------------------------------------------------
# Bind each normalized result to the unmodified request and its position.
# The pinned digest baseline came from independent fixed samples; replay never
# regenerates expected values from the implementation under test.
[[ "$GROUP" =~ ^[a-z0-9-]+$ ]] || usage
if command -v sha256sum >/dev/null 2>&1; then
	hash=(sha256sum)
else
	hash=(shasum -a 256)
fi
awk -v g="$GROUP" '$1 == g' "$ROOT/scripts/go-parity/node.sha256" >"$TMP/expected" || exit 2
[ -s "$TMP/expected" ] || { echo "[parity] ERROR: no pinned baseline entries for $GROUP" >&2; exit 2; }
exec 3<"$TMP/expected" || exit 2

digest_case() {
	local digest
	digest="$( { printf '%s\n' "$GROUP" "$total" "$rawline"; cat "$1"; } | "${hash[@]}")" || return 1
	printf '%s %s %s\n' "$GROUP" "$total" "${digest%% *}"
}

total=0
passed=0
failed=0

while IFS= read -r rawline || [ -n "$rawline" ]; do
	line="${rawline#"${rawline%%[![:space:]]*}"}"
	line="${line%"${line##*[![:space:]]}"}"
	[ -z "$line" ] && continue
	case "$line" in \#*) continue ;; esac

	CASE_MASKS=""
	CASE_MASKJSON="[]"
	CASE_JAR=""
	CASE_LOGIN=""
	CASE_HEADER_COUNT=0
	CASE_HEADER_NAMES=()
	CASE_HEADER_VALUES=()
	CASE_HEADER_HAS_CT=0
	CASE_BODY_PAD=0

	# Strip trailing directives, last one first; order and repetition are free.
	# Order matters: the [^[:space:]]+ directives (#bodyPad, #mask, #maskJson,
	# #cookies, #login) are peeled BEFORE #header, because #header's value runs
	# to the end of the line and may contain spaces. Peeling the narrow ones
	# first means a trailing "#maskJson:…" is gone before the header grabs the
	# rest of the line; the other way round the header would swallow it into the
	# header value and the mask would silently stop applying (a case would then
	# "pass" while testing the wrong thing).
	while :; do
		if [[ "$line" =~ [[:space:]]\#bodyPad:([0-9]+)$ ]]; then
			CASE_BODY_PAD="${BASH_REMATCH[1]}"
			line="${line:0:${#line}-${#BASH_REMATCH[0]}}"
			line="${line%"${line##*[![:space:]]}"}"
			continue
		fi
		if [[ "$line" =~ [[:space:]]\#(maskJson|cookies|login|mask):([^[:space:]]+)$ ]]; then
			directive="${BASH_REMATCH[1]}"
			value="${BASH_REMATCH[2]}"
			line="${line:0:${#line}-${#BASH_REMATCH[0]}}"
			line="${line%"${line##*[![:space:]]}"}"
			case "$directive" in
			cookies) CASE_JAR="$value" ;;
			mask) CASE_MASKS="$value" ;;
			login) CASE_LOGIN="$value" ;;
			maskJson)
				if ! seg_json="$(maskjson_path_to_json "$value")"; then
					echo "[parity] ERROR: invalid #maskJson path: $value" >&2
					echo "[parity]        expected e.g. .data.items[].id or .data.created_at" >&2
					exit 2
				fi
				if [ "$CASE_MASKJSON" = "[]" ]; then
					CASE_MASKJSON="[$seg_json]"
				else
					CASE_MASKJSON="${CASE_MASKJSON%]},$seg_json]"
				fi
				;;
			esac
			continue
		fi
		# #header last: its value runs to the end of the line and may contain
		# spaces and colons. By now every narrower directive has been peeled off
		# the tail. The RIGHTMOST #header is taken ("% #header:*" removes the
		# shortest suffix), so several #header directives on one line each keep
		# their own value instead of the first one swallowing the rest.
		if [[ "$line" == *" #header:"* ]]; then
			header_prefix="${line% #header:*}"
			header_rest="${line#"$header_prefix" }"
			header_rest="${header_rest#\#header:}"
			CASE_HEADER_NAMES[CASE_HEADER_COUNT]="${header_rest%%:*}"
			CASE_HEADER_VALUES[CASE_HEADER_COUNT]="${header_rest#*:}"
			CASE_HEADER_COUNT=$((CASE_HEADER_COUNT + 1))
			if [ "$(printf '%s' "${header_rest%%:*}" | tr '[:upper:]' '[:lower:]')" = "content-type" ]; then
				CASE_HEADER_HAS_CT=1
			fi
			line="$header_prefix"
			line="${line%"${line##*[![:space:]]}"}"
			continue
		fi
		break
	done

	# A header value that still looks like it starts another directive means the
	# loop could not separate them (e.g. a value that itself contains " #mask:").
	# Refuse the case instead of sending a header nobody wrote.
	if [ "$CASE_HEADER_COUNT" -gt 0 ]; then
		for value in "${CASE_HEADER_VALUES[@]}"; do
			if [[ "$value" =~ [[:space:]]\#(header|bodyPad|mask|maskJson|cookies|login): ]]; then
				echo "[parity] ERROR: #header value contains a directive: $value" >&2
				echo "[parity]        put #header last on the line, or drop the conflicting directive" >&2
				exit 2
			fi
		done
	fi

	if [ -n "$CASE_JAR" ] && ! [[ "$CASE_JAR" =~ ^[A-Za-z0-9._-]+$ ]]; then
		echo "[parity] ERROR: invalid #cookies jar name: $CASE_JAR (use [A-Za-z0-9._-])" >&2
		exit 2
	fi
	# #header names are tokens (RFC 7230); a value may be empty but a name may not
	# be, and the colon that separates them must not be part of the name.
	if [ "$CASE_HEADER_COUNT" -gt 0 ]; then
		for name in "${CASE_HEADER_NAMES[@]}"; do
			if ! [[ "$name" =~ ^[A-Za-z0-9-]+$ ]]; then
				echo "[parity] ERROR: invalid #header name: '$name' (use [A-Za-z0-9-])" >&2
				exit 2
			fi
		done
	fi
	if [ -n "$CASE_LOGIN" ]; then
		if ! [[ "$CASE_LOGIN" =~ ^[^:[:space:]]+:[^:[:space:]]+$ ]]; then
			echo "[parity] ERROR: invalid #login credentials: $CASE_LOGIN (expected <user>:<pass>)" >&2
			exit 2
		fi
		# A login needs a jar; default one is shared across login cases so a
		# later case can reuse the session with a bare #cookies:login.
		[ -n "$CASE_JAR" ] || CASE_JAR="login"
	fi

	CASE_METHOD="${line%% *}"
	rest="${line#* }"
	CASE_PATH="${rest%% *}"
	CASE_BODY=""
	if [[ "$rest" == *" "* ]]; then
		CASE_BODY="${rest#* }"
	fi
	if [ -z "$CASE_METHOD" ] || [ -z "$CASE_PATH" ] || [ "$CASE_METHOD" = "$line" ]; then
		echo "[parity] ERROR: malformed case line: $rawline" >&2
		exit 2
	fi

	CASE_LOGIN_GO=""
	if [ -n "$CASE_LOGIN" ]; then
		CASE_LOGIN_GO="$(do_login go "$GO_BASE" "$(jar_path go "$CASE_JAR")" "$CASE_LOGIN")"
	fi

	total=$((total + 1))
	if [ -n "$CASE_JAR" ]; then
		run_case go "$GO_BASE" "$TMP/go.status" "$TMP/go.headers" "$TMP/go.body" "$(jar_path go "$CASE_JAR")"
	else
		run_case go "$GO_BASE" "$TMP/go.status" "$TMP/go.headers" "$TMP/go.body" ""
	fi

	GO_STATUS="$(cat "$TMP/go.status")"
	[[ "$GO_STATUS" =~ ^[1-5][0-9][0-9]$ ]] || exit 2
	build_normalized "$TMP/go.headers" "$TMP/go.body" "$CASE_MASKS" "$CASE_MASKJSON" "$GO_STATUS" "$CASE_LOGIN_GO" "$TMP/go.norm" || exit 2
	actual="$(digest_case "$TMP/go.norm")" || exit 2
	if IFS= read -r expected <&3 && [ "$expected" = "$actual" ] &&
		{ [ -z "$CASE_LOGIN" ] || [ "$CASE_LOGIN_GO" = 200 ]; }; then
		passed=$((passed + 1))
	else
		echo "[parity] FAIL baseline mismatch: $GROUP case $total" >&2
		failed=$((failed + 1))
	fi
done <"$CASES"
if IFS= read -r extra <&3; then
	echo "[parity] ERROR: unused fixed baseline entries for $GROUP" >&2
	exit 2
fi
if [ "$total" -eq 0 ]; then exit 2; fi

echo "[parity] $total case(s), $passed pass, $failed diff(s)"
if [ "$total" -eq 0 ]; then
	echo "[parity] SKIP group=$GROUP — case file has no active cases (only comments/placeholders)"
	exit 0
fi
if [ "$failed" -ne 0 ]; then
	echo "[parity] FAIL group=$GROUP — fixed baseline mismatch"
	exit 1
fi

echo "[parity] PASS group=$GROUP — all cases identical after normalization"
exit 0
