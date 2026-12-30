#!/usr/bin/env bash
# 公开文档脱敏扫描入口（DOC-01）。参数原样传给 scripts/public_docs_scan.py。
# 常用：bash scripts/check-public-docs.sh [--root DIR] [--json] [--list-files]
# 输出只报告 文件:行: [规则]，不回显命中内容或凭据；有命中时退出码 1。
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
exec python3 -B "$SCRIPT_DIR/public_docs_scan.py" "$@"
