#!/usr/bin/env python3
"""Static and semantic audit of .github/workflows/ci.yml.

The workflow is parsed with a small, dependency-free YAML subset parser so the
audit runs in plain Python (no PyYAML, no Ruby, no network, no GitHub Actions,
no Docker).  It preserves the original 152-check CI contract audit and adds
semantic checks for GitHub Actions context availability, expression syntax,
matrix/env/tool/evidence/artifact data flow, and workflow structure.

CLI:
    python3 -B deploy/test_ci_workflow.py                # unit tests
    python3 -B deploy/test_ci_workflow.py --audit        # full audit
    python3 -B deploy/test_ci_workflow.py --audit --old-only
    python3 -B deploy/test_ci_workflow.py --audit --workflow PATH --root ROOT
"""
from __future__ import annotations

import argparse
import contextlib
import copy
import io
import json
import pathlib
import re
import shutil
import subprocess
import sys
import tempfile
import unittest

try:
    from .ci_audit_semantics import _ExprError, audit_semantics, parse_expression
    from .ci_scope import BasisError, ScopeError, detect_scope, load_basis
except ImportError:  # direct script execution: python3 deploy/test_ci_workflow.py
    from ci_audit_semantics import _ExprError, audit_semantics, parse_expression
    from ci_scope import BasisError, ScopeError, detect_scope, load_basis

REPO_ROOT = pathlib.Path(__file__).resolve().parent.parent
DEFAULT_WORKFLOW = REPO_ROOT / ".github" / "workflows" / "ci.yml"


# ---------------------------------------------------------------------------
# Dependency-free YAML subset parser
# ---------------------------------------------------------------------------


class WorkflowParseError(Exception):
    """Raised when the workflow cannot be parsed or has duplicate YAML keys."""


def _line_indent(line: str) -> int:
    return len(line) - len(line.lstrip(" "))


def _is_ignorable(line: str) -> bool:
    stripped = line.strip()
    return stripped == "" or stripped.startswith("#")


def _strip_comment(text: str) -> str:
    """Remove a trailing ``#`` comment outside quotes and flow brackets."""
    out: list[str] = []
    quote = None
    depth = 0
    i = 0
    while i < len(text):
        c = text[i]
        if quote:
            out.append(c)
            if quote == "'":
                if c == "'":
                    if i + 1 < len(text) and text[i + 1] == "'":
                        out.append(text[i + 1])
                        i += 2
                        continue
                    quote = None
            else:
                if c == "\\" and i + 1 < len(text):
                    out.append(text[i + 1])
                    i += 2
                    continue
                if c == '"':
                    quote = None
        else:
            if c in "'\"":
                quote = c
                out.append(c)
            elif c in "[{":
                depth += 1
                out.append(c)
            elif c in "]}":
                depth = max(0, depth - 1)
                out.append(c)
            elif c == "#" and (not out or out[-1] in " \t"):
                break
            else:
                out.append(c)
        i += 1
    return "".join(out).rstrip()


def _split_mapping_entry(text: str):
    """Split ``key: value`` at the first mapping colon outside quotes/flow."""
    quote = None
    depth = 0
    i = 0
    while i < len(text):
        c = text[i]
        if quote:
            if quote == "'":
                if c == "'":
                    if i + 1 < len(text) and text[i + 1] == "'":
                        i += 2
                        continue
                    quote = None
            else:
                if c == "\\" and i + 1 < len(text):
                    i += 2
                    continue
                if c == '"':
                    quote = None
        else:
            if c in "'\"":
                quote = c
            elif c in "[{":
                depth += 1
            elif c in "]}":
                depth = max(0, depth - 1)
            elif c == ":" and depth == 0:
                nxt = text[i + 1] if i + 1 < len(text) else ""
                if nxt in ("", " ", "\t"):
                    key = text[:i].strip()
                    rest = text[i + 1 :].strip()
                    if not key:
                        return None
                    return key, rest
        i += 1
    return None


def _strip_key_quotes(key: str) -> str:
    key = key.strip()
    if len(key) >= 2 and key[0] == key[-1] and key[0] in "'\"":
        value, consumed = _parse_quoted(key)
        if consumed == len(key):
            return value
    return key


def _parse_quoted(text: str):
    quote = text[0]
    i = 1
    out: list[str] = []
    while i < len(text):
        c = text[i]
        if quote == "'":
            if c == "'":
                if i + 1 < len(text) and text[i + 1] == "'":
                    out.append("'")
                    i += 2
                    continue
                return "".join(out), i + 1
            out.append(c)
        else:
            if c == "\\" and i + 1 < len(text):
                nxt = text[i + 1]
                escapes = {"n": "\n", "t": "\t", "r": "\r", '"': '"', "\\": "\\", "/": "/", " ": " "}
                if nxt in escapes:
                    out.append(escapes[nxt])
                    i += 2
                    continue
                if nxt == "u" and i + 5 < len(text) + 1:
                    try:
                        out.append(chr(int(text[i + 2 : i + 6], 16)))
                        i += 6
                        continue
                    except ValueError:
                        pass
                out.append(nxt)
                i += 2
                continue
            if c == '"':
                return "".join(out), i + 1
            out.append(c)
        i += 1
    raise WorkflowParseError("unterminated quoted scalar")


_NULL_WORDS = {"~", "null", "Null", "NULL"}
_TRUE_WORDS = {"true", "True", "TRUE", "yes", "Yes", "YES", "on", "On", "ON"}
_FALSE_WORDS = {"false", "False", "FALSE", "no", "No", "NO", "off", "Off", "OFF"}


def _plain_scalar(text: str):
    if text in _NULL_WORDS:
        return None
    if text in _TRUE_WORDS:
        return True
    if text in _FALSE_WORDS:
        return False
    if re.fullmatch(r"[-+]?(?:0|[1-9][0-9]*)", text):
        return int(text)
    if re.fullmatch(r"[-+]?(?:[0-9]+\.[0-9]*|\.[0-9]+)(?:[eE][-+]?[0-9]+)?", text):
        return float(text)
    return text


def _parse_scalar(text: str):
    text = text.strip()
    if not text:
        return None
    if text[0] in "'\"":
        value, consumed = _parse_quoted(text)
        if consumed != len(text):
            raise WorkflowParseError(f"unexpected trailing characters after quoted scalar: {text!r}")
        return value
    return _plain_scalar(text)


def _brackets_balanced(text: str) -> bool:
    quote = None
    depth = 0
    i = 0
    while i < len(text):
        c = text[i]
        if quote:
            if quote == "'":
                if c == "'":
                    if i + 1 < len(text) and text[i + 1] == "'":
                        i += 2
                        continue
                    quote = None
            else:
                if c == "\\" and i + 1 < len(text):
                    i += 2
                    continue
                if c == '"':
                    quote = None
        else:
            if c in "'\"":
                quote = c
            elif c in "[{":
                depth += 1
            elif c in "]}":
                depth -= 1
                if depth < 0:
                    return False
        i += 1
    return quote is None and depth == 0


class _FlowParser:
    def __init__(self, text: str):
        self.text = text
        self.i = 0

    def parse(self):
        value = self._value()
        self._ws()
        if self.i != len(self.text):
            raise WorkflowParseError(f"trailing characters in flow value: {self.text!r}")
        return value

    def _ws(self):
        while self.i < len(self.text) and self.text[self.i] in " \t\n":
            self.i += 1

    def _value(self):
        self._ws()
        if self.i >= len(self.text):
            raise WorkflowParseError("unexpected end of flow value")
        c = self.text[self.i]
        if c == "[":
            return self._seq()
        if c == "{":
            return self._map()
        if c in "'\"":
            value, consumed = _parse_quoted(self.text[self.i :])
            self.i += consumed
            return value
        start = self.i
        while self.i < len(self.text) and self.text[self.i] not in ",]}":
            self.i += 1
        raw = self.text[start : self.i].strip()
        return _plain_scalar(raw)

    def _seq(self):
        assert self.text[self.i] == "["
        self.i += 1
        items = []
        self._ws()
        if self.i < len(self.text) and self.text[self.i] == "]":
            self.i += 1
            return items
        while True:
            items.append(self._value())
            self._ws()
            if self.i >= len(self.text):
                raise WorkflowParseError("unterminated flow sequence")
            if self.text[self.i] == ",":
                self.i += 1
                self._ws()
                continue
            if self.text[self.i] == "]":
                self.i += 1
                return items
            raise WorkflowParseError(f"unexpected flow character {self.text[self.i]!r}")

    def _map(self):
        assert self.text[self.i] == "{"
        self.i += 1
        result = {}
        self._ws()
        if self.i < len(self.text) and self.text[self.i] == "}":
            self.i += 1
            return result
        while True:
            self._ws()
            key_start = self.i
            if self.i < len(self.text) and self.text[self.i] in "'\"":
                key, consumed = _parse_quoted(self.text[self.i :])
                self.i += consumed
            else:
                while self.i < len(self.text) and self.text[self.i] != ":":
                    self.i += 1
                key = self.text[key_start : self.i].strip()
            self._ws()
            if self.i >= len(self.text) or self.text[self.i] != ":":
                raise WorkflowParseError("invalid flow mapping entry")
            self.i += 1
            value = self._value()
            if key in result:
                raise WorkflowParseError(f"duplicate key {key!r} in flow mapping")
            result[key] = value
            self._ws()
            if self.i >= len(self.text):
                raise WorkflowParseError("unterminated flow mapping")
            if self.text[self.i] == ",":
                self.i += 1
                continue
            if self.text[self.i] == "}":
                self.i += 1
                return result
            raise WorkflowParseError(f"unexpected flow character {self.text[self.i]!r}")


class _WorkflowParser:
    def __init__(self, text: str):
        self.lines = text.splitlines()
        self.idx = 0

    def parse(self):
        self._skip_ignorable()
        if self.idx >= len(self.lines):
            raise WorkflowParseError("workflow is empty")
        indent = _line_indent(self.lines[self.idx])
        if indent != 0:
            raise WorkflowParseError(f"top-level content must start at column 0 (line {self.idx + 1})")
        value = self._parse_node(0)
        self._skip_ignorable()
        if self.idx < len(self.lines):
            raise WorkflowParseError(f"unexpected content at line {self.idx + 1}: {self.lines[self.idx]!r}")
        return value

    def _skip_ignorable(self):
        while self.idx < len(self.lines) and _is_ignorable(self.lines[self.idx]):
            self.idx += 1

    def _parse_node(self, indent: int):
        self._skip_ignorable()
        if self.idx >= len(self.lines):
            return None
        line = self.lines[self.idx]
        actual = _line_indent(line)
        if actual != indent:
            raise WorkflowParseError(f"unexpected indentation at line {self.idx + 1}: expected {indent}, got {actual}")
        stripped = line.lstrip(" ")
        if stripped.startswith("- ") or stripped == "-":
            return self._parse_seq(indent)
        return self._parse_map(indent)

    def _parse_block_scalar(self, indicator: str, key_indent: int) -> str:
        raw_lines: list[str] = []
        content_indent = None
        while self.idx < len(self.lines):
            line = self.lines[self.idx]
            if line.strip() == "":
                raw_lines.append("")
                self.idx += 1
                continue
            indent = _line_indent(line)
            if indent <= key_indent:
                break
            if content_indent is None:
                content_indent = indent
            if indent < content_indent:
                raise WorkflowParseError(f"inconsistent block scalar indentation at line {self.idx + 1}")
            raw_lines.append(line[content_indent:])
            self.idx += 1
        # Trailing blank lines are part of the scalar only for keep (|+).
        content = "\n".join(raw_lines)
        if indicator.endswith("+"):
            return content + ("\n" if content else "")
        stripped_content = content.rstrip("\n")
        if indicator.endswith("-"):
            return stripped_content
        return stripped_content + ("\n" if stripped_content else "")

    def _assign_value(self, result: dict, key: str, rest: str, indent: int, line_no: int):
        if key in result:
            raise WorkflowParseError(f"duplicate key {key!r} at line {line_no}")
        if rest.startswith("|") or rest.startswith(">"):
            indicator = rest.split()[0]
            if not re.fullmatch(r"[|>][+-]?", indicator):
                raise WorkflowParseError(f"unsupported block scalar indicator {indicator!r} at line {line_no}")
            result[key] = self._parse_block_scalar(indicator, indent)
            return
        if rest == "":
            self._skip_ignorable()
            if self.idx < len(self.lines) and _line_indent(self.lines[self.idx]) > indent:
                next_indent = _line_indent(self.lines[self.idx])
                result[key] = self._parse_node(next_indent)
            else:
                result[key] = None
            return
        if rest[0] in "[{":
            text = rest
            while not _brackets_balanced(text):
                if self.idx >= len(self.lines):
                    raise WorkflowParseError(f"unterminated flow value at line {line_no}")
                text += " " + self.lines[self.idx].strip()
                self.idx += 1
            result[key] = _FlowParser(text).parse()
            return
        result[key] = _parse_scalar(rest)

    def _parse_map(self, indent: int):
        result: dict = {}
        while True:
            self._skip_ignorable()
            if self.idx >= len(self.lines):
                break
            line = self.lines[self.idx]
            actual = _line_indent(line)
            if actual < indent:
                break
            if actual > indent:
                raise WorkflowParseError(f"unexpected indentation at line {self.idx + 1}: expected {indent}, got {actual}")
            stripped = line.lstrip(" ")
            if stripped.startswith("- ") or stripped == "-":
                raise WorkflowParseError(f"unexpected sequence item at line {self.idx + 1} inside mapping")
            entry = _split_mapping_entry(_strip_comment(stripped))
            if entry is None:
                raise WorkflowParseError(f"expected 'key: value' at line {self.idx + 1}: {line!r}")
            key_text, rest = entry
            key = _strip_key_quotes(key_text)
            line_no = self.idx + 1
            self.idx += 1
            self._assign_value(result, key, rest, indent, line_no)
        return result

    def _parse_seq(self, indent: int):
        items: list = []
        while True:
            self._skip_ignorable()
            if self.idx >= len(self.lines):
                break
            line = self.lines[self.idx]
            actual = _line_indent(line)
            if actual < indent:
                break
            stripped = line.lstrip(" ")
            if actual != indent or not (stripped.startswith("- ") or stripped == "-"):
                break
            content = stripped[1:]
            if content.startswith(" "):
                spaces = len(content) - len(content.lstrip(" "))
                content_col = indent + 1 + spaces
                rest = content.lstrip(" ")
            else:
                content_col = indent + 2
                rest = ""
            line_no = self.idx + 1
            self.idx += 1
            if rest == "":
                self._skip_ignorable()
                if self.idx < len(self.lines) and _line_indent(self.lines[self.idx]) > indent:
                    items.append(self._parse_node(_line_indent(self.lines[self.idx])))
                else:
                    items.append(None)
                continue
            rest = _strip_comment(rest)
            entry = _split_mapping_entry(rest)
            if entry is not None:
                key_text, val_rest = entry
                key = _strip_key_quotes(key_text)
                item: dict = {}
                self._assign_value(item, key, val_rest, content_col, line_no)
                # Continuation keys of an inline mapping item sit at content_col.
                while True:
                    self._skip_ignorable()
                    if self.idx >= len(self.lines):
                        break
                    cont_line = self.lines[self.idx]
                    cont_indent = _line_indent(cont_line)
                    if cont_indent < content_col:
                        break
                    if cont_indent > content_col:
                        raise WorkflowParseError(
                            f"unexpected indentation at line {self.idx + 1}: expected {content_col}, got {cont_indent}"
                        )
                    cont_stripped = cont_line.lstrip(" ")
                    if cont_stripped.startswith("- ") or cont_stripped == "-":
                        break
                    cont_entry = _split_mapping_entry(_strip_comment(cont_stripped))
                    if cont_entry is None:
                        raise WorkflowParseError(f"expected 'key: value' at line {self.idx + 1}: {cont_line!r}")
                    cont_key_text, cont_rest = cont_entry
                    cont_key = _strip_key_quotes(cont_key_text)
                    cont_line_no = self.idx + 1
                    self.idx += 1
                    self._assign_value(item, cont_key, cont_rest, content_col, cont_line_no)
                items.append(item)
            else:
                items.append(_parse_scalar(rest))
        return items


def parse_workflow_text(text: str):
    """Parse the workflow YAML subset used by ci.yml into Python objects."""
    return _WorkflowParser(text).parse()


def load_workflow(path: pathlib.Path | None = None, text: str | None = None):
    if text is None:
        if path is None:
            path = DEFAULT_WORKFLOW
        text = pathlib.Path(path).read_text(encoding="utf-8")
    return parse_workflow_text(text), text


# ---------------------------------------------------------------------------
# Helpers shared by the original and semantic checks
# ---------------------------------------------------------------------------


def run_blocks(obj):
    out = []
    if isinstance(obj, dict):
        if isinstance(obj.get("run"), str):
            out.append((obj.get("name"), obj.get("shell"), obj["run"]))
        for v in obj.values():
            out.extend(run_blocks(v))
    elif isinstance(obj, list):
        for v in obj:
            out.extend(run_blocks(v))
    return out


def uses_list(obj):
    out = []
    if isinstance(obj, dict):
        if isinstance(obj.get("uses"), str):
            out.append(obj["uses"])
        for v in obj.values():
            out.extend(uses_list(v))
    elif isinstance(obj, list):
        for v in obj:
            out.extend(uses_list(v))
    return out


def has_key(obj, key):
    if isinstance(obj, dict):
        return key in obj or any(has_key(v, key) for v in obj.values())
    if isinstance(obj, list):
        return any(has_key(v, key) for v in obj)
    return False


class AuditResult:
    def __init__(self):
        self.passes = 0
        self.failures: list[str] = []
        self.details: dict[str, str] = {}
        self.old_checks = 0

    def check(self, name: str, cond, detail: str = ""):
        if cond:
            self.passes += 1
            print(f"PASS {name}" + (f" :: {detail}" if detail else ""))
        else:
            self.failures.append(name)
            print(f"FAIL {name}" + (f" :: {detail}" if detail else ""))
        if detail:
            self.details[name] = detail


# ---------------------------------------------------------------------------
# Original 152-check CI contract audit (ported from audit-ci-final.py)
# ---------------------------------------------------------------------------


def audit_original(root: pathlib.Path, doc: dict, raw: str, check, run_local_scripts: bool = True, optional_env_files=()):
    jobs = doc["jobs"]
    expected_jobs = {"tools", "verify", "verify-go-compat", "static", "e2e-sqlite", "e2e-mysql", "e2e-postgres", "databases", "deploy-docker", "go-image"}
    check("jobs-set", set(jobs) == expected_jobs, f"found={sorted(jobs)}")

    try:
        basis = load_basis(root)
        scope = detect_scope(root, basis)
        scope_error = ""
    except (BasisError, ScopeError) as exc:
        basis = {}
        scope = None
        scope_error = str(exc)

    env = doc.get("env") or {}
    pins = {"SQLC_VERSION": "v1.31.1", "OAPI_CODEGEN_VERSION": "v2.9.0", "GOLANGCI_LINT_VERSION": "v2.15.0"}
    doc_pins = [
        ("SQLC_VERSION", "sqlc v1.31.1"),
        ("OAPI_CODEGEN_VERSION", "oapi-codegen v2.9.0"),
        ("GOLANGCI_LINT_VERSION", "golangci-lint v2.15.0"),
    ]
    for k, v in pins.items():
        check(f"pin-{k}", str(env.get(k)) == v, f"value={env.get(k)!r}")
    check("go-toolchain-auto", str(env.get("GOTOOLCHAIN")) == "auto")
    basis_pins = basis.get("toolchain_pins") if isinstance(basis.get("toolchain_pins"), dict) else {}
    basis_matches_expected = all(basis_pins.get(k) == v for k, v in pins.items())
    if scope is None:
        for _key, needle in doc_pins:
            check(
                f"docs-pin-{needle.replace(' ', '-')}",
                False,
                f"scope/basis error: {scope_error}",
            )
    elif scope == "internal":
        summary_path = root / "docs/go-migration-exec/SUMMARY.md"
        summary = summary_path.read_text(encoding="utf-8") if summary_path.is_file() else None
        for key, needle in doc_pins:
            ok = bool(summary is not None and needle in summary and basis_matches_expected and basis_pins.get(key) == pins[key])
            detail = f"source=docs/go-migration-exec/SUMMARY.md+deploy/ci_public_contract.json scope=internal"
            if summary is None:
                detail = "missing required internal SUMMARY: docs/go-migration-exec/SUMMARY.md"
            check(f"docs-pin-{needle.replace(' ', '-')}", ok, detail)
    else:
        for key, needle in doc_pins:
            ok = basis_matches_expected and basis_pins.get(key) == pins[key]
            check(
                f"docs-pin-{needle.replace(' ', '-')}",
                ok,
                f"source=deploy/ci_public_contract.json scope=public pin={basis_pins.get(key)!r} expected={needle!r}",
            )
    tools_blocks = "\n".join(t[2] for t in run_blocks(jobs["tools"]))
    for mod in [
        'go install "github.com/sqlc-dev/sqlc/cmd/sqlc@${SQLC_VERSION}"',
        'go install "github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@${OAPI_CODEGEN_VERSION}"',
        'go install "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@${GOLANGCI_LINT_VERSION}"',
    ]:
        check("tools-go-install", mod in tools_blocks, mod)
    check("tools-go-version-file", '"go-version-file": "apps/api-go/go.mod"' in json.dumps(jobs["tools"]))
    check("tools-artifact-upload", any("upload-artifact@v4" in u for u in uses_list(jobs["tools"])))

    check("permissions-explicit", doc.get("permissions") == {"contents": "read"})
    all_uses = uses_list(jobs)
    bad_uses = [u for u in all_uses if not re.fullmatch(r"[^@]+@v\d+", u)]
    check("actions-major-version-pinned", len(bad_uses) == 0, f"uses={sorted(set(all_uses))}; bad={bad_uses}")
    check("no-continue-on-error", not has_key(jobs, "continue-on-error"))
    check(
        "ci-no-publish",
        not re.search(r"(?m)^\s*(?:run:.*)?(?:git push|gh release|docker push)", raw)
        and not any(re.search(r"(?m)^\s*(?:bash|sh|node|pnpm)\s+.*publish-github\.sh", t[2]) for t in run_blocks(jobs)),
    )
    for f in ["scripts/verify.sh", "scripts/verify-db-fixture.sh", "scripts/test-db-tls.sh", "scripts/verify-worktree.mjs", "scripts/go-parity-all.sh"]:
        check("script-exists:" + f, (root / f).is_file())

    verify_sh = (root / "scripts/verify.sh").read_text(encoding="utf-8")
    check("verify-build-rounds-default-3", 'BUILD_ROUNDS="${NP_VERIFY_BUILD_ROUNDS:-3}"' in verify_sh)
    check("verify-e2e-rounds-default-build", 'E2E_ROUNDS="${NP_VERIFY_E2E_ROUNDS:-$BUILD_ROUNDS}"' in verify_sh)
    check("verify-e2e-engines-default-sqlite", 'E2E_ENGINES_RAW="${NP_VERIFY_E2E_ENGINES:-sqlite}"' in verify_sh)
    url_vars = [
        "NP_INTEGRATION_MYSQL_URL", "NP_INTEGRATION_POSTGRES_URL", "NP_TEST_MYSQL_URL", "NP_TEST_POSTGRES_URL",
        "NP_RUNTIME_MYSQL_URL", "NP_RUNTIME_POSTGRES_URL", "NP_RUNTIME_MYSQL_EMPTY_URL", "NP_RUNTIME_POSTGRES_EMPTY_URL",
        "NP_TLS_MYSQL_GOOD_URL", "NP_TLS_MYSQL_BAD_CA_URL", "NP_TLS_MYSQL_BAD_HOST_URL", "NP_TLS_MYSQL_PLAIN_URL",
        "NP_TLS_POSTGRES_GOOD_URL", "NP_TLS_POSTGRES_BAD_CA_URL", "NP_TLS_POSTGRES_BAD_HOST_URL", "NP_TLS_POSTGRES_PLAIN_URL",
    ]
    for v in url_vars:
        check("verify-sh-var:" + v, v in verify_sh)
    check("verify-sh-require-flags", "NP_REQUIRE_DB_INTEGRATION" in verify_sh and "NP_REQUIRE_TLS_INTEGRATION" in verify_sh)

    verify_json = json.dumps(jobs["verify"])
    verify_runs = "\n".join(t[2] for t in run_blocks(jobs["verify"]))
    check("verify-runs-script", "bash scripts/verify.sh" in verify_runs)
    check("verify-no-real-db-env", all(v not in verify_json for v in url_vars + ["NP_VERIFY_REAL_DB", "NP_E2E_DATABASE_URL"]))
    check("verify-pinned-tools-path", "np-tools" in verify_runs and "GITHUB_PATH" in verify_runs)
    compat_runs = "\n".join(t[2] for t in run_blocks(jobs["verify-go-compat"]))
    matrix = jobs["verify-go-compat"].get("strategy", {}).get("matrix", {})
    check("compat-matrix-go-flags", matrix.get("flag") == ["--go", "--go-only"], f"matrix={matrix}")
    check("compat-runs-no-e2e", "bash scripts/verify.sh ${{ matrix.flag }} --no-e2e" in compat_runs)

    static_runs = "\n".join(t[2] for t in run_blocks(jobs["static"]))
    for cmd in [
        "pnpm --filter @nectarpush/shared gen:check", "pnpm --filter web typecheck", "pnpm --filter web test",
        "pnpm --filter web build", "make -C apps/api-go gen-check", "make -C apps/api-go build", "make -C apps/api-go vet",
        "make -C apps/api-go test", "make -C apps/api-go lint", "pnpm test", "scripts/go-parity-all.sh --replay",
        "deploy/test_restore.py", "deploy/check_docs_gate.py", "scripts/verify-worktree.mjs before",
        "scripts/verify-worktree.mjs after",
    ]:
        check("static-cmd:" + cmd, cmd in static_runs)
    check("static-shell-syntax-step", "bash -n" in static_runs)

    engine_jobs = {"e2e-sqlite": "sqlite", "e2e-mysql": "mysql", "e2e-postgres": "postgres"}
    for job_name, engine in engine_jobs.items():
        j = jobs[job_name]
        jenv = j.get("env") or {}
        jruns = "\n".join(t[2] for t in run_blocks(j))
        check(f"{job_name}:expect-engine", str(jenv.get("NP_E2E_EXPECT_ENGINE")) == engine, f"env={jenv.get('NP_E2E_EXPECT_ENGINE')!r}")
        check(f"{job_name}:fresh-mode-env", str(jenv.get("NP_E2E_PREBUILT")) == "0", f"env={jenv.get('NP_E2E_PREBUILT')!r}")
        check(f"{job_name}:evidence-file-env", bool(jenv.get("NP_E2E_EVIDENCE_FILE")))
        if engine == "sqlite":
            check(f"{job_name}:no-confirm-needed", "NP_E2E_CONFIRM_TEST_DATABASE" not in jenv)
        else:
            check(f"{job_name}:confirm-env", str(jenv.get("NP_E2E_CONFIRM_TEST_DATABASE")) == "1")
        check(f"{job_name}:runs-fresh-e2e", "pnpm --filter web e2e" in jruns)
        for needle in [
            "evidence.mode !== 'fresh'", "build.mode !== 'fresh'", "evidence.engine !== expected",
            "database.actualEngine !== expected", "evidence.reconcile?.tableCounts ?? evidence.reconcile?.counts", "rows > 0", "healthEngineHeader !== expected",
        ]:
            check(f"{job_name}:assert:{needle}", needle in jruns)
        if engine != "sqlite":
            image = "mysql:8.4.2" if engine == "mysql" else "postgres:17.12"
            check(f"{job_name}:container-image", image in jruns, image)
            check(f"{job_name}:creates-empty-db", "CREATE DATABASE ${DB};" in jruns and "CREATE TABLE" not in jruns)
            check(f"{job_name}:mask-password", "::add-mask::$PW" in jruns and "openssl rand -hex 24" in jruns)
            check(f"{job_name}:cleanup-always", any(s.get("if") == "always()" and "python3 -B scripts/lifecycle.py ci-finish" in str(s.get("run", "")) for s in j["steps"]))

    dj = jobs["databases"]
    djenv = dj.get("env") or {}
    druns = "\n".join(t[2] for t in run_blocks(dj))
    check("databases:engine-set-env", str(djenv.get("NP_VERIFY_E2E_ENGINES")) == "sqlite,mysql,postgres", f"env={djenv.get('NP_VERIFY_E2E_ENGINES')!r}")
    check("databases:fixture-call", 'bash scripts/verify-db-fixture.sh --env-out "$NP_CI_DB_ENV" --e2e-rounds 3 --engines mysql,postgres --prefix "$NP_CI_DB_PREFIX"' in druns)
    check("databases:tls-fixture-call", 'bash scripts/test-db-tls.sh --runtime --env-out "$NP_CI_TLS_ENV"' in druns)
    check("databases:mysql-base-env", "NP_MYSQL_BASE" in json.dumps(dj) and "NP_PG_BASE" in json.dumps(dj))
    check("databases:mysql-bin-env", "NP_MYSQL_BIN" in json.dumps(dj) and "NP_PG_PSQL" in json.dumps(dj))
    for v in url_vars:
        check("databases:var-in-loop:" + v, v in druns)
    check("databases:require-flags", "NP_REQUIRE_DB_INTEGRATION=1 NP_REQUIRE_TLS_INTEGRATION=1 NP_VERIFY_REAL_DB=1 bash scripts/verify.sh" in druns)
    check("databases:no-premigration", "CREATE TABLE" not in druns and "migrate" not in druns.lower())
    for image in ["mysql:8.4.2", "postgres:17.12"]:
        check("databases:image:" + image, image in druns)
    check("databases:random-creds-masked", druns.count("openssl rand -hex 24") == 2 and druns.count("::add-mask::") == 2)
    check("databases:cleanup-always", any(s.get("if") == "always()" and "python3 -B scripts/lifecycle.py ci-finish" in str(s.get("run", "")) and "NP_CI_TLS_ROOT" in str(s.get("run", "")) for s in dj["steps"]))

    pwd_lines = [ln.strip() for ln in raw.splitlines() if re.search(r"PASSWORD=|PASSWD=|pwd=", ln, re.I)]
    bad_pw = [ln for ln in pwd_lines if not re.search(r"(\$\{?[A-Za-z_]|openssl|PASSWORD=\"\$|PASSWORD=\$)", ln)]
    check("no-hardcoded-password-assignments", len(bad_pw) == 0, f"lines={len(pwd_lines)} bad={bad_pw[:3]}")
    urls = re.findall(r"(?:mysql|postgres(?:ql)?)://[^\s\"'`]+", raw)
    bad_urls = [u for u in urls if "@" in u and not re.search(r"://[^/@:]+:\$\{?[A-Za-z_]", u)]
    check("db-urls-use-variables", len(bad_urls) == 0, f"urls={len(urls)} bad={bad_urls[:3]}")
    check("all-random-pw-masked", raw.count("openssl rand -hex 24") == 4 and raw.count("::add-mask::") == 4)

    optional_env_files = list(optional_env_files)
    if optional_env_files:
        got = set()
        for f in optional_env_files:
            p = pathlib.Path(f)
            if p.is_file():
                for line in p.read_text(encoding="utf-8").splitlines():
                    m = re.match(r"^(?:export\s+)?([A-Z][A-Z0-9_]*)=", line)
                    if m:
                        got.add(m.group(1))
        missing = sorted(set(url_vars) - got)
        check("fixture-env-files-have-16-urls", not missing, f"files={optional_env_files} missing={missing}")

    tmp = pathlib.Path(tempfile.mkdtemp(prefix="np-ci-audit-"))
    try:
        blocks = run_blocks(jobs)
        syntax_fail = []
        checked = 0
        for i, (name, shell, script) in enumerate(blocks):
            if shell and not re.search(r"bash|sh", str(shell)):
                continue
            sanitized = re.sub(r"\$\{\{.*?\}\}", "EXPR", script)
            path = tmp / f"block-{i}.sh"
            path.write_text(sanitized, encoding="utf-8")
            r = subprocess.run(["bash", "-n", str(path)], capture_output=True, text=True)
            checked += 1
            if r.returncode != 0:
                syntax_fail.append((name, r.stderr.strip()[:200]))
        check("run-blocks-bash-syntax", len(syntax_fail) == 0, f"checked={checked} failures={syntax_fail[:3]}")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)

    sh_files = [
        "scripts/verify.sh", "scripts/verify-db-fixture.sh", "scripts/test-db-tls.sh", "scripts/go-parity-all.sh",
        "deploy/test_go_image.sh", "deploy/test_go_volume.sh",
        "deploy/test_go_entrypoint.sh", "deploy/test_compose.py",
    ]
    if run_local_scripts:
        bad_sh = []
        if scope is None:
            bad_sh.append(("scope", f"cannot determine scope/basis: {scope_error}"))
        elif scope == "internal":
            sh_files.append("scripts/publish-github.sh")
        else:
            if (root / "scripts/publish-github.sh").exists():
                bad_sh.append(("scripts/publish-github.sh", "present in public snapshot"))
        for f in sh_files:
            p = root / f
            if not p.is_file():
                bad_sh.append((f, "missing"))
                continue
            if f.endswith(".sh"):
                r = subprocess.run(["bash", "-n", str(p)], capture_output=True, text=True)
                if r.returncode != 0:
                    bad_sh.append((f, r.stderr.strip()[:200]))
            else:
                r = subprocess.run([sys.executable, "-B", str(p)], capture_output=True, text=True, cwd=str(root))
                if r.returncode != 0:
                    bad_sh.append((f, (r.stderr.strip() or r.stdout.strip())[-240:]))
        check(
            "shell-scripts-bash-syntax",
            len(bad_sh) == 0,
            f"checked={len(sh_files)} scope={scope} failures={bad_sh}",
        )

    gi = jobs["go-image"]
    gi_json = json.dumps(gi)
    gi_runs = "\n".join(t[2] for t in run_blocks(gi))
    for needle in ["EXPECT_READONLY_ROOT=1", "NP_REQUIRE_CONTAINER=1", "--read-only", "--tmpfs /tmp", "--tmpfs /data", "uid=10001,gid=10001,mode=0750", "EXPECTED_COMMIT", "EXPECTED_VERSION", "test_go_entrypoint.sh"]:
        check("go-image-final-contract:" + needle, needle in gi_runs or needle in gi_json, needle)
    check("go-image-no-entrypoint-override-in-contract", "--entrypoint /bin/sh" in gi_runs and "--entrypoint /app/np" not in gi_runs)
    check("go-image-default-pid1-step", "Default entrypoint PID 1 checks" in gi_json and 'bash deploy/test_go_entrypoint.sh nectarpush-go:"$NP_RUN_ID"' in gi_runs and 'EXPECTED_VERSION="$expected_version" EXPECTED_COMMIT="$GITHUB_SHA"' in gi_runs)
    check("test-compose-script-present", (root / "deploy/test_compose.py").is_file())
    check("entrypoint-script-present", (root / "deploy/test_go_entrypoint.sh").is_file())


# ---------------------------------------------------------------------------
# Main audit entry point
# ---------------------------------------------------------------------------


def audit_workflow(
    root: pathlib.Path | str = REPO_ROOT,
    workflow_path: pathlib.Path | str | None = None,
    workflow_text: str | None = None,
    include_semantics: bool = True,
    run_local_scripts: bool = True,
    optional_env_files=(),
    emit: bool = True,
) -> AuditResult:
    root = pathlib.Path(root).resolve()
    if workflow_path is None:
        workflow_path = root / ".github" / "workflows" / "ci.yml"
    workflow_path = pathlib.Path(workflow_path)
    if workflow_text is None:
        raw = workflow_path.read_text(encoding="utf-8")
    else:
        raw = workflow_text
    result = AuditResult()
    try:
        doc = parse_workflow_text(raw)
    except WorkflowParseError as exc:
        if emit:
            print(f"FAIL yaml-parse :: {exc}")
        result.failures.append("yaml-parse")
        result.details["yaml-parse"] = str(exc)
        return result
    if emit:
        print("YAML parser: dependency-free subset parser, syntax parse OK")
    before_old = result.passes + len(result.failures)
    audit_original(root, doc, raw, result.check, run_local_scripts=run_local_scripts, optional_env_files=optional_env_files)
    result.old_checks = result.passes + len(result.failures) - before_old
    if include_semantics:
        audit_semantics(doc, raw, result, root)
    return result


SEMANTIC_CHECK_NAMES = {
    "workflow-top-level-keys",
    "workflow-triggers-expected",
    "expression-sites-covered",
    "expression-syntax-valid",
    "expression-functions-available",
    "expression-contexts-available",
    "expression-properties-valid",
    "env-context-defined",
    "matrix-usage-defined",
    "strategy-context-matrix",
    "steps-context-ids-defined",
    "needs-context-defined",
    "job-env-runner-temp-zero",
    "job-env-contexts-valid",
    "job-env-values-strings",
    "runtime-path-vars-step-scoped",
    "all-jobs-timeout-minutes",
    "needs-refs-exist",
    "needs-dag-acyclic",
    "matrix-shape-valid",
    "artifacts-unique-names",
    "artifacts-upload-metadata-valid",
    "artifacts-download-resolve",
    "artifacts-producer-before-consumer",
    "tools-gobin-defined",
    "tools-gobin-upload-match",
    "tools-downloads-match-gobin",
    "tools-path-export-steps",
    "verify-evidence-dir-defined",
    "verify-evidence-upload-aligned",
    "e2e-evidence-job-env-workspace",
    "e2e-evidence-flow-aligned",
    "databases-fixture-env-flow",
    "databases-tls-log-root-cleanup-aligned",
    "critical-env-shell-references",
    "ci-runs-workflow-audit",
}


def _mutate_ci_cases(text: str) -> list[tuple[str, str, tuple[str, ...]]]:
    """Build targeted broken copies of ci.yml, one defect per case."""

    def rep(s: str, old: str, new: str, count: int = 1) -> str:
        actual = s.count(old)
        if actual != count:
            raise AssertionError(
                f"workflow fixture anchor expected {count} occurrence(s), got {actual}: {old!r}"
            )
        return s.replace(old, new)

    cases: list[tuple[str, str, tuple[str, ...]]] = []

    def add(label: str, mutated: str, *checks: str) -> None:
        if mutated == text:
            raise AssertionError(f"mutation {label!r} did not modify the workflow")
        cases.append((label, mutated, tuple(checks)))

    tools_header = (
        "  tools:\n"
        "    name: Pinned Go tools (sqlc/oapi-codegen/golangci-lint)\n"
        "    runs-on: ubuntu-latest\n"
        "    timeout-minutes: 20\n"
    )
    verify_header = "    timeout-minutes: 60\n    needs: tools\n    steps:\n"
    verify_gate = (
        "      - name: Unified verification gate (bash scripts/verify.sh)\n"
        "        env:\n"
        "          NP_VERIFY_EVIDENCE_DIR: ${{ runner.temp }}/np-verify-evidence\n"
        "        run: bash scripts/verify.sh\n"
    )
    verify_upload = (
        "          name: verify-evidence\n"
        "          path: ${{ runner.temp }}/np-verify-evidence\n"
    )
    upload_verify_step = (
        "      - name: Upload verification evidence\n"
        "        if: always()\n"
    )
    go_tools_download = (
        "          name: go-tools\n"
        "          path: ${{ runner.temp }}/np-tools\n"
    )

    # A: legacy pattern of a job-level runtime path variable using runner.temp.
    m = rep(
        text,
        tools_header + "    steps:\n",
        tools_header + "    env:\n      GOBIN: ${{ runner.temp }}/np-tools\n    steps:\n",
    )
    m = rep(
        m,
        "      - name: Install pinned Go tools with go install\n"
        "        env:\n"
        "          GOBIN: ${{ runner.temp }}/np-tools\n"
        "        run: |\n",
        "      - name: Install pinned Go tools with go install\n"
        "        run: |\n",
    )
    add(
        "legacy job env GOBIN with runner.temp",
        m,
        "expression-contexts-available",
        "job-env-runner-temp-zero",
        "job-env-contexts-valid",
        "runtime-path-vars-step-scoped",
    )

    # B: verify job-level NP_VERIFY_EVIDENCE_DIR using runner.temp.
    m = rep(
        text,
        verify_header,
        "    timeout-minutes: 60\n"
        "    needs: tools\n"
        "    env:\n"
        "      NP_VERIFY_EVIDENCE_DIR: ${{ runner.temp }}/np-verify-evidence\n"
        "    steps:\n",
    )
    m = rep(
        m,
        verify_gate,
        "      - name: Unified verification gate (bash scripts/verify.sh)\n"
        "        run: bash scripts/verify.sh\n",
    )
    add(
        "verify job-level runner.temp evidence dir",
        m,
        "expression-contexts-available",
        "job-env-runner-temp-zero",
        "job-env-contexts-valid",
        "runtime-path-vars-step-scoped",
    )

    # C: E2E evidence env reading runner.temp instead of github.workspace.
    m = rep(
        text,
        "      NP_E2E_EVIDENCE_FILE: ${{ github.workspace }}/e2e-sqlite.json\n",
        "      NP_E2E_EVIDENCE_FILE: ${{ runner.temp }}/e2e-sqlite.json\n",
    )
    add(
        "e2e evidence under runner.temp",
        m,
        "expression-contexts-available",
        "job-env-runner-temp-zero",
        "job-env-contexts-valid",
        "e2e-evidence-job-env-workspace",
    )

    # D: verify evidence upload no longer matches gate directory.
    m = rep(
        text,
        verify_upload,
        "          name: verify-evidence\n"
        "          path: ${{ runner.temp }}/np-verify-evidence-other\n",
    )
    add("verify upload path mismatch", m, "verify-evidence-upload-aligned")

    # E: TLS log root env removed from the provisioning step.
    m = rep(
        text,
        "          NP_CI_TLS_ENV: ${{ env.NP_RUN_WORK }}/np-ci-tls.env\n"
        "          NP_DB_TLS_LOG_DIR: ${{ env.NP_RUN_EVIDENCE }}/np-ci-db-tls\n"
        "        run: |\n"
        "          set -euo pipefail\n"
        "          bash scripts/test-db-tls.sh",
        "          NP_CI_TLS_ENV: ${{ env.NP_RUN_WORK }}/np-ci-tls.env\n"
        "        run: |\n"
        "          set -euo pipefail\n"
        "          bash scripts/test-db-tls.sh",
    )
    add(
        "TLS log root env removed from provision step",
        m,
        "databases-tls-log-root-cleanup-aligned",
    )

    # F: real-database gate missing NP_CI_DB_ENV.
    m = rep(
        text,
        "          NP_VERIFY_EVIDENCE_DIR: ${{ runner.temp }}/np-verify-real-db-evidence\n"
        "          NP_CI_DB_ENV: ${{ env.NP_RUN_WORK }}/np-ci-db.env\n"
        "          NP_CI_TLS_ENV: ${{ env.NP_RUN_WORK }}/np-ci-tls.env\n",
        "          NP_VERIFY_EVIDENCE_DIR: ${{ runner.temp }}/np-verify-real-db-evidence\n"
        "          NP_CI_TLS_ENV: ${{ env.NP_RUN_WORK }}/np-ci-tls.env\n",
    )
    add(
        "real-db gate missing NP_CI_DB_ENV",
        m,
        "databases-fixture-env-flow",
        "critical-env-shell-references",
    )

    # G/G2: malformed expression delimiters and bodies.
    m = rep(
        text,
        upload_verify_step,
        "      - name: Upload verification evidence\n"
        "        if: ${{ always() }\n",
    )
    add("unclosed expression delimiter", m, "expression-syntax-valid")

    m = rep(
        text,
        upload_verify_step,
        "      - name: Upload verification evidence\n"
        "        if: ${{ always() and }}\n",
    )
    add("malformed expression body", m, "expression-syntax-valid")

    # H: matrix property not defined by the job matrix.
    m = rep(
        text,
        "      - name: Compatibility verification (${{ matrix.flag }} --no-e2e)\n",
        "      - name: Compatibility verification (${{ matrix.nope }} --no-e2e)\n",
    )
    add("undefined matrix property", m, "matrix-usage-defined")

    # I: secrets context used in a step if.
    m = rep(
        text,
        upload_verify_step,
        "      - name: Upload verification evidence\n"
        "        if: ${{ secrets.NOPE != '' }}\n",
    )
    add("secrets context in if condition", m, "expression-contexts-available")

    # J: download of an artifact no upload produces.
    m = rep(
        text,
        go_tools_download,
        "          name: go-tools-missing\n"
        "          path: ${{ runner.temp }}/np-tools\n",
        4,
    )
    add("download unknown artifact", m, "artifacts-download-resolve")

    # K: duplicate artifact upload name.
    m = rep(
        text,
        verify_upload,
        "          name: verify-real-db-evidence\n"
        "          path: ${{ runner.temp }}/np-verify-evidence\n",
    )
    add("duplicate artifact name", m, "artifacts-unique-names")

    # L: needs points to a non-existent job.
    m = rep(
        text,
        verify_header,
        "    timeout-minutes: 60\n    needs: tools-missing\n    steps:\n",
    )
    add(
        "unknown needs reference",
        m,
        "needs-refs-exist",
        "artifacts-producer-before-consumer",
    )

    # M: e2e upload references an env var that is not defined.
    m = rep(
        text,
        "          name: e2e-sqlite-evidence\n"
        "          path: ${{ env.NP_E2E_EVIDENCE_FILE }}\n",
        "          name: e2e-sqlite-evidence\n"
        "          path: ${{ env.NP_E2E_EVIDENCE_FILE_MISSING }}\n",
    )
    add(
        "e2e upload unresolved env reference",
        m,
        "env-context-defined",
        "e2e-evidence-flow-aligned",
    )

    # N: workflow audit step removed.
    m = rep(
        text,
        "      - name: Workflow audit (original 152 checks + CI-02 semantic checks)\n"
        "        run: python3 -B deploy/test_ci_workflow.py --audit\n",
        "",
    )
    add("workflow audit step removed", m, "ci-runs-workflow-audit")

    # O: cleanup NP_CI_TLS_ROOT no longer matches provisioned root.
    m = rep(
        text,
        "          NP_CI_TLS_ROOT: ${{ env.NP_RUN_EVIDENCE }}/np-ci-db-tls\n"
        "          NP_CI_DB_ENV: ${{ env.NP_RUN_WORK }}/np-ci-db.env\n"
        "          NP_CI_TLS_ENV: ${{ env.NP_RUN_WORK }}/np-ci-tls.env\n",
        "          NP_CI_TLS_ROOT: ${{ env.NP_RUN_EVIDENCE }}/np-ci-db-tls-other\n"
        "          NP_CI_DB_ENV: ${{ env.NP_RUN_WORK }}/np-ci-db.env\n"
        "          NP_CI_TLS_ENV: ${{ env.NP_RUN_WORK }}/np-ci-tls.env\n",
    )
    add("cleanup TLS root mismatch", m, "databases-tls-log-root-cleanup-aligned")

    # P: verify gate no longer defines NP_VERIFY_EVIDENCE_DIR.
    m = rep(
        text,
        verify_gate,
        "      - name: Unified verification gate (bash scripts/verify.sh)\n"
        "        run: bash scripts/verify.sh\n",
    )
    add("verify gate env removed", m, "verify-evidence-dir-defined")

    # Q: runner.name used in job env.
    m = rep(
        text,
        verify_header,
        "    timeout-minutes: 60\n"
        "    needs: tools\n"
        "    env:\n"
        "      BAD: ${{ runner.name }}\n"
        "    steps:\n",
    )
    add(
        "runner.name in job env",
        m,
        "expression-contexts-available",
        "job-env-contexts-valid",
    )

    # R: status function used outside an if condition.
    m = rep(
        text,
        "        env:\n"
        "          NP_VERIFY_EVIDENCE_DIR: ${{ runner.temp }}/np-verify-evidence\n",
        "        env:\n"
        "          NP_VERIFY_EVIDENCE_DIR: ${{ runner.temp }}/${{ success() }}\n",
    )
    add("status function outside if", m, "expression-functions-available")

    # S: unknown github property.
    m = rep(
        text,
        "      NP_E2E_EVIDENCE_FILE: ${{ github.workspace }}/e2e-sqlite.json\n",
        "      NP_E2E_EVIDENCE_FILE: ${{ github.not_a_prop }}/e2e-sqlite.json\n",
    )
    add(
        "unknown github context property",
        m,
        "expression-properties-valid",
        "e2e-evidence-job-env-workspace",
    )

    # T: strategy.job-index on a job without matrix.
    m = rep(
        text,
        verify_upload,
        "          name: verify-evidence\n"
        "          path: ${{ runner.temp }}/np-verify-evidence-${{ strategy.job-index }}\n",
    )
    add("strategy context without matrix", m, "strategy-context-matrix")

    # U: steps context refers to a step id that has not run earlier.
    m = rep(
        text,
        "        run: bash scripts/verify.sh\n",
        "        run: bash scripts/verify.sh ${{ steps.missing.outputs.x }}\n",
    )
    add("unknown steps id", m, "steps-context-ids-defined")

    # V: needs context refers to a job not in needs.
    m = rep(
        text,
        verify_header,
        "    timeout-minutes: 60\n"
        "    needs: tools\n"
        "    env:\n"
        "      X: ${{ needs.unknown.outputs.x }}\n"
        "    steps:\n",
    )
    add("unknown needs context", m, "needs-context-defined")

    # W: empty matrix axis.
    m = rep(
        text,
        "        flag: ['--go', '--go-only']\n",
        "        flag: []\n",
    )
    add("empty matrix axis", m, "matrix-shape-valid")

    # X: job missing timeout-minutes.
    m = rep(
        text,
        tools_header,
        "  tools:\n"
        "    name: Pinned Go tools (sqlc/oapi-codegen/golangci-lint)\n"
        "    runs-on: ubuntu-latest\n",
    )
    add("job missing timeout-minutes", m, "all-jobs-timeout-minutes")

    # Y: invalid artifact retention-days.
    m = rep(
        text,
        "          name: verify-evidence\n"
        "          path: ${{ runner.temp }}/np-verify-evidence\n"
        "          if-no-files-found: ignore\n"
        "          retention-days: 7\n",
        "          name: verify-evidence\n"
        "          path: ${{ runner.temp }}/np-verify-evidence\n"
        "          if-no-files-found: ignore\n"
        "          retention-days: 200\n",
    )
    add("invalid retention-days", m, "artifacts-upload-metadata-valid")

    # Z: unknown top-level workflow key.
    m = rep(text, "name: CI\n", "name: CI\nbogus: 1\n")
    add("extra top-level workflow key", m, "workflow-top-level-keys")

    # AA: expected push branch removed.
    m = rep(
        text,
        "    branches: [main, 'ci/go-candidate-*']\n",
        "    branches: [main]\n",
    )
    add("expected trigger branch missing", m, "workflow-triggers-expected")

    # AB: expression placed outside classified expression sites.
    m = rep(
        text,
        "permissions:\n  contents: read\n",
        "permissions:\n  contents: ${{ github.ref }}\n",
    )
    add("expression outside classified sites", m, "expression-sites-covered")

    # AC: job-level env value that is not a string.
    m = rep(
        text,
        verify_header,
        "    timeout-minutes: 60\n"
        "    needs: tools\n"
        "    env:\n"
        "      BAD: [a, b]\n"
        "    steps:\n",
    )
    add("job env non-string value", m, "job-env-values-strings")

    # AD: cyclic needs graph.
    m = rep(
        text,
        tools_header,
        "  tools:\n"
        "    name: Pinned Go tools (sqlc/oapi-codegen/golangci-lint)\n"
        "    runs-on: ubuntu-latest\n"
        "    needs: verify\n"
        "    timeout-minutes: 20\n",
    )
    add("needs cycle", m, "needs-dag-acyclic")

    # AE: GOBIN removed from install step while the run block still uses $GOBIN.
    m = rep(
        text,
        "      - name: Install pinned Go tools with go install\n"
        "        env:\n"
        "          GOBIN: ${{ runner.temp }}/np-tools\n"
        "        run: |\n",
        "      - name: Install pinned Go tools with go install\n"
        "        run: |\n",
    )
    add(
        "GOBIN removed from tool install",
        m,
        "tools-gobin-defined",
        "tools-gobin-upload-match",
        "tools-downloads-match-gobin",
    )

    # AF: go-tools upload path mismatches GOBIN.
    m = rep(
        text,
        "          name: go-tools\n"
        "          path: ${{ runner.temp }}/np-tools/*\n",
        "          name: go-tools\n"
        "          path: ${{ runner.temp }}/np-tools-other/*\n",
    )
    add("go-tools upload path mismatch", m, "tools-gobin-upload-match")

    # AG: go-tools download path mismatches GOBIN.
    m = rep(
        text,
        go_tools_download,
        "          name: go-tools\n"
        "          path: ${{ runner.temp }}/np-tools-other\n",
        4,
    )
    add("go-tools download path mismatch", m, "tools-downloads-match-gobin")

    # AH: PATH export step no longer exports the GOBIN directory.
    m = rep(
        text,
        r"""          printf '%s\n' "$RUNNER_TEMP/np-tools" >> "$GITHUB_PATH"
""",
        "",
        4,
    )
    add("PATH export missing GOBIN dir", m, "tools-path-export-steps")

    return cases


class ParserAndExpressionUnitTests(unittest.TestCase):
    def test_workflow_parser_handles_flow_lists_and_block_scalars(self):
        sample = (
            "name: test\n"
            "on:\n"
            "  push:\n"
            "    branches: [main, 'ci/test-*']\n"
            "jobs:\n"
            "  a:\n"
            "    runs-on: ubuntu-latest\n"
            "    env:\n"
            "      X: ${{ runner.temp }}/x\n"
            "    steps:\n"
            "      - name: one\n"
            "        run: |\n"
            "          echo one\n"
            "          echo two\n"
        )
        doc = parse_workflow_text(sample)
        self.assertEqual(doc["on"]["push"]["branches"], ["main", "ci/test-*"])
        self.assertEqual(doc["jobs"]["a"]["env"]["X"], "${{ runner.temp }}/x")
        self.assertEqual(doc["jobs"]["a"]["steps"][0]["run"], "echo one\necho two\n")

    def test_workflow_parser_rejects_duplicate_keys(self):
        with self.assertRaises(WorkflowParseError):
            parse_workflow_text("jobs:\n  a: 1\n  a: 2\n")

    def test_expression_parser_extracts_contexts_and_functions(self):
        contexts, functions = parse_expression(
            "contains(matrix.flag, '--go') && runner.temp != '' && github.workspace"
        )
        self.assertEqual(
            [(root, props) for root, props, _raw in contexts],
            [("matrix", ["flag"]), ("runner", ["temp"]), ("github", ["workspace"])],
        )
        self.assertEqual(functions, ["contains"])

    def test_expression_parser_handles_operators_and_status_functions(self):
        contexts, functions = parse_expression(
            "!startsWith(github.ref, 'refs/tags/v') && (success() || failure())"
        )
        self.assertEqual([(root, props) for root, props, _raw in contexts], [("github", ["ref"])])
        self.assertIn("startswith", functions)
        self.assertIn("success", functions)
        self.assertIn("failure", functions)

    def test_expression_parser_rejects_unknown_functions(self):
        with self.assertRaises(_ExprError):
            parse_expression("mystery()")

    def test_expression_parser_rejects_malformed_expressions(self):
        for expression in (
            "matrix.flag &&",
            "contains('a'",
            "'unterminated",
            "runner.",
            "1 +",
            "matrix.flag ?",
            "runner.temp ==",
        ):
            with self.subTest(expression=expression), self.assertRaises(_ExprError):
                parse_expression(expression)


class SemanticAuditTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.fixed_text = DEFAULT_WORKFLOW.read_text(encoding="utf-8")

    def _audit(self, text: str, *, include_semantics: bool = True) -> AuditResult:
        with contextlib.redirect_stdout(io.StringIO()):
            return audit_workflow(
                root=REPO_ROOT,
                workflow_text=text,
                include_semantics=include_semantics,
                run_local_scripts=False,
                emit=False,
            )

    def test_fixed_workflow_passes_old_and_new_checks(self):
        result = self._audit(self.fixed_text)
        self.assertEqual(result.failures, [])
        self.assertEqual(result.old_checks, 151)
        self.assertEqual(result.passes, 187)
        self.assertEqual(result.passes - result.old_checks, len(SEMANTIC_CHECK_NAMES))

    def test_old_only_mode_is_unchanged(self):
        result = self._audit(self.fixed_text, include_semantics=False)
        self.assertEqual(result.failures, [])
        self.assertEqual(result.old_checks, 151)
        self.assertEqual(result.passes, 151)

    def test_negative_mutations_are_detected_for_every_semantic_check(self):
        cases = _mutate_ci_cases(self.fixed_text)
        self.assertGreaterEqual(len(cases), 30)
        covered: set[str] = set()
        for label, mutated, expected_checks in cases:
            with self.subTest(case=label):
                result = self._audit(mutated)
                for check in expected_checks:
                    self.assertIn(
                        check,
                        result.failures,
                        msg=f"{label}: expected {check!r} in failures {result.failures}",
                    )
                    covered.add(check)
        self.assertEqual(covered, SEMANTIC_CHECK_NAMES)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--audit", action="store_true", help="run the audit instead of unit tests")
    parser.add_argument("--old-only", action="store_true", help="with --audit: run only the original 152 checks")
    parser.add_argument("--workflow", default=None, help="workflow file to audit")
    parser.add_argument("--root", default=str(REPO_ROOT), help="repository root for ancillary checks")
    parser.add_argument("--env-file", action="append", default=[], help="optional fixture env file(s) for the 16 URL keys")
    parser.add_argument("--no-local-scripts", action="store_true", help="skip running local shell/Python scripts")
    parser.add_argument("--json", default=None, help="write a JSON summary to this path (audit mode)")
    args = parser.parse_args(argv)
    if args.audit:
        result = audit_workflow(
            root=args.root,
            workflow_path=args.workflow,
            include_semantics=not args.old_only,
            run_local_scripts=not args.no_local_scripts,
            optional_env_files=args.env_file,
        )
        print(f"SUMMARY PASS={result.passes} FAIL={len(result.failures)}")
        if result.failures:
            print("FAILED_ITEMS: " + ", ".join(result.failures))
        if args.json:
            pathlib.Path(args.json).write_text(
                json.dumps(
                    {
                        "passes": result.passes,
                        "old_checks": result.old_checks,
                        "failures": result.failures,
                        "details": result.details,
                        "old_only": args.old_only,
                        "workflow": str(args.workflow or (pathlib.Path(args.root) / ".github/workflows/ci.yml")),
                    },
                    ensure_ascii=False,
                    indent=2,
                )
                + "\n",
                encoding="utf-8",
            )
        return 1 if result.failures else 0
    unittest.main(argv=[sys.argv[0]] + list(argv or []), verbosity=2)
    return 0


if __name__ == "__main__":
    sys.exit(main())
