# 入口脚本用 source 载入，首次执行交给监督进程，嵌套步骤核验同一任务。
NP_MANAGER="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lifecycle.py"
np_lifecycle() {
  python3 -B "$NP_MANAGER" "$@"
}

np_enter() {
  local purpose="$1"
  shift
  if [[ -z "${NP_RUN_ID:-}" || ( "$purpose" == verify && "${NP_RUN_PURPOSE:-}" != verify ) ]]; then
    exec python3 -B "$NP_MANAGER" run --purpose "$purpose" -- bash "$0" "$@"
  fi
  np_lifecycle check || exit 73
}

np_exit_signals() {
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 143' TERM
}
