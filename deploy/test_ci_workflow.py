#!/usr/bin/env python3
"""Static and semantic audit of .github/workflows/ci.yml.

The workflow is parsed with a small, dependency-free YAML subset parser so the
audit runs in plain Python (no PyYAML, no Ruby, no network, no GitHub Actions,
no Docker). The manual audit checks the single validation job, the scripts for
full verification, and GitHub Actions expressions, contexts and artifacts.

CLI:
    python3 -B deploy/test_ci_workflow.py                # unit tests
    python3 -B deploy/test_ci_workflow.py --audit        # full audit
    python3 -B deploy/test_ci_workflow.py --audit --old-only
    python3 -B deploy/test_ci_workflow.py --audit --workflow PATH --root ROOT
"""
from __future__ import annotations

import argparse
import contextlib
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
# Workflow helpers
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
# Basic validation and manual verification contracts
# ---------------------------------------------------------------------------


BASIC_COMMANDS = (
    "pnpm install --frozen-lockfile",
    "pnpm --filter @nectarpush/shared gen:check",
    "pnpm --filter web typecheck",
    "pnpm --filter web test",
    "pnpm --filter web build",
    "make -C apps/api-go build",
    "env -u GOROOT make -C apps/api-go test",
    "env -u GOROOT make -C apps/api-go vet",
)


def audit_basic(doc: dict, check):
    """Check executable steps in order, ignoring display labels and comments."""
    jobs = doc.get("jobs") if isinstance(doc.get("jobs"), dict) else {}
    check("jobs-set", set(jobs) == {"basic"}, f"found={list(jobs)}")
    job = jobs.get("basic") if isinstance(jobs.get("basic"), dict) else {}
    check("basic-job", job.get("name") == "Basic validation"
          and job.get("runs-on") == "ubuntu-latest"
          and set(job) == {"name", "runs-on", "timeout-minutes", "steps"})
    check("basic-environment", doc.get("env") == {"NP_ENVIRONMENT": "ci"} and "defaults" not in doc)
    check("basic-concurrency", doc.get("name") == "CI" and doc.get("concurrency") == {
        "group": "${{ github.workflow }}-${{ github.ref }}", "cancel-in-progress": True,
    })
    steps = job.get("steps") if isinstance(job.get("steps"), list) else []
    steps = [{k: v for k, v in step.items() if k != "name"} if isinstance(step, dict) else {}
             for step in steps]
    setup = [
        {"uses": "actions/checkout@v4", "with": {"persist-credentials": False}},
        {"run": "python3 -B scripts/lifecycle.py ci-begin"},
        {"uses": "pnpm/action-setup@v4"},
        {"uses": "actions/setup-node@v4", "with": {"node-version": 22, "cache": "pnpm"}},
        {"uses": "actions/setup-go@v5", "with": {
            "go-version-file": "apps/api-go/go.mod", "cache-dependency-path": "apps/api-go/go.sum",
        }},
        {"run": 'node scripts/verify-worktree.mjs before > "$NP_RUN_WORK/worktree.json"'},
    ]
    check("basic-setup", steps[:len(setup)] == setup)
    validation = [{"run": command} for command in BASIC_COMMANDS]
    validation[-2]["env"] = {"NP_FULL_VERIFY": "1"}
    check("basic-commands-once-in-order", steps[len(setup):-3] == validation)
    check("basic-worktree-after", steps[-3:-2] == [
        {"run": 'node scripts/verify-worktree.mjs after < "$NP_RUN_WORK/worktree.json"'},
    ])
    check("basic-cleanup", steps[-2:-1] == [{
        "if": "always()", "env": {"NP_JOB_RESULT": "${{ job.status }}"},
        "run": 'if [ -n "${NP_RUN_ID:-}" ]; then\n  exec python3 -B scripts/lifecycle.py ci-finish\nfi\n',
    }])
    check("basic-resource-record", steps[-1:] == [{
        "if": "always()", "uses": "actions/upload-artifact@v4",
        "with": {"name": "resources-basic", "path": "${{ env.NP_RUN_RECORD }}",
                 "if-no-files-found": "error", "retention-days": 7},
    }])


def audit_static(root: pathlib.Path, doc: dict, raw: str, check, run_local_scripts: bool = True, optional_env_files=()):
    audit_basic(doc, check)
    jobs = doc.get("jobs", {})
    package = json.loads((root / "package.json").read_text(encoding="utf-8"))
    check("pnpm-version", package.get("packageManager") == "pnpm@10.30.3")

    try:
        basis = load_basis(root)
        scope = detect_scope(root, basis)
        scope_error = ""
    except (BasisError, ScopeError) as exc:
        basis = {}
        scope = None
        scope_error = str(exc)

    pins = {"SQLC_VERSION": "v1.31.1", "OAPI_CODEGEN_VERSION": "v2.9.0", "GOLANGCI_LINT_VERSION": "v2.15.0"}
    doc_pins = [
        ("SQLC_VERSION", "sqlc v1.31.1"),
        ("OAPI_CODEGEN_VERSION", "oapi-codegen v2.9.0"),
        ("GOLANGCI_LINT_VERSION", "golangci-lint v2.15.0"),
    ]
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

    pwd_lines = [ln.strip() for ln in raw.splitlines() if re.search(r"PASSWORD=|PASSWD=|pwd=", ln, re.I)]
    bad_pw = [ln for ln in pwd_lines if not re.search(r"(\$\{?[A-Za-z_]|openssl|PASSWORD=\"\$|PASSWORD=\$)", ln)]
    check("no-hardcoded-password-assignments", len(bad_pw) == 0, f"lines={len(pwd_lines)} bad={bad_pw[:3]}")
    urls = re.findall(r"(?:mysql|postgres(?:ql)?)://[^\s\"'`]+", raw)
    bad_urls = [u for u in urls if "@" in u and not re.search(r"://[^/@:]+:\$\{?[A-Za-z_]", u)]
    check("db-urls-use-variables", len(bad_urls) == 0, f"urls={len(urls)} bad={bad_urls[:3]}")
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
    if not isinstance(doc, dict):
        result.check("workflow-mapping", False)
        return result
    if emit:
        print("YAML parser: dependency-free subset parser, syntax parse OK")
    before_old = result.passes + len(result.failures)
    audit_static(root, doc, raw, result.check, run_local_scripts=run_local_scripts, optional_env_files=optional_env_files)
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
    "critical-env-shell-references",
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

    def change(label, anchor, replacement, *checks):
        add(label, rep(text, anchor, replacement), *checks)

    def job_field(label, field, *checks):
        change(label, "    steps:\n", f"    {field}\n    steps:\n", *checks)

    change("extra top key", "name: CI", "name: CI\nother: ${{ github.ref }}",
           "workflow-top-level-keys", "expression-sites-covered")
    change("missing PR", "  pull_request:\n", "", "workflow-triggers-expected")
    path = "${{ env.NP_RUN_RECORD }}"
    for expression, check in [
        ("github.ref &&", "expression-syntax-valid"),
        ("success()", "expression-functions-available"),
        ("github.unknown", "expression-properties-valid"),
        ("env.MISSING", "env-context-defined"),
        ("matrix.arch", "matrix-usage-defined"),
        ("strategy.job-index", "strategy-context-matrix"),
        ("steps.future.outputs.x", "steps-context-ids-defined"),
        ("needs.other.result", "needs-context-defined"),
    ]:
        change(expression, path, "${{ " + expression + " }}", check)
    job_field("runner path", "env:\n      NP_RUN_WORK: ${{ runner.temp }}/ci",
              "job-env-runner-temp-zero", "job-env-contexts-valid", "runtime-path-vars-step-scoped",
              "expression-contexts-available")
    job_field("numeric env", "env:\n      X: 123", "job-env-values-strings")
    job_field("unknown dependency", "needs: missing", "needs-refs-exist")
    job_field("cycle", "needs: basic", "needs-dag-acyclic")
    job_field("bad matrix", "strategy:\n      matrix:\n        arch: amd64", "matrix-shape-valid")
    change("zero timeout", "timeout-minutes: 20", "timeout-minutes: 0", "all-jobs-timeout-minutes")
    change("invalid retention", "retention-days: 7", "retention-days: 0", "artifacts-upload-metadata-valid")
    change("missing registration", "python3 -B scripts/lifecycle.py ci-begin", "echo missing",
           "critical-env-shell-references", "env-context-defined")
    for action, name, check in [
        ("upload", "resources-basic", "artifacts-unique-names"),
        ("download", "missing", "artifacts-download-resolve"),
        ("download", "resources-basic", "artifacts-producer-before-consumer"),
    ]:
        anchor = "      - name: Upload resource record\n"
        change(check, anchor, f"      - uses: actions/{action}-artifact@v4\n"
               f"        with:\n          name: {name}\n" + anchor, check)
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

    def test_static_and_semantic_modes(self):
        static = self._audit(self.fixed_text, include_semantics=False)
        full = self._audit(self.fixed_text)
        self.assertEqual(static.failures, [])
        self.assertEqual(full.failures, [])
        self.assertGreater(static.passes, 0)
        self.assertEqual(static.passes, static.old_checks)
        self.assertEqual(full.old_checks, static.passes)
        self.assertEqual(full.passes - static.passes, len(SEMANTIC_CHECK_NAMES))

    def test_single_job_contract(self):
        command = "        run: pnpm --filter web test\n"
        for anchor, replacement, expected in [
            ("  basic:", "  other:", "jobs-set"),
            ("name: Basic validation", "name: Renamed", "basic-job"),
            ("    steps:", "    if: false\n    steps:", "basic-job"),
            ("contents: read", "contents: write", "permissions-explicit"),
            ("NP_ENVIRONMENT: ci", "NP_ENVIRONMENT: local", "basic-environment"),
            ("cancel-in-progress: true", "cancel-in-progress: false", "basic-concurrency"),
            ("persist-credentials: false", "persist-credentials: true", "basic-setup"),
            ("node-version: 22", "node-version: 20", "basic-setup"),
            ("go-version-file: apps/api-go/go.mod", "go-version: stable", "basic-setup"),
            (command, "        if: false\n" + command, "basic-commands-once-in-order"),
            (command, "        continue-on-error: true\n" + command, "no-continue-on-error"),
            (command, "      - run: bash scripts/verify.sh\n" + "      - name: Test\n" + command,
             "basic-commands-once-in-order"),
            ("NP_FULL_VERIFY: '1'", "NP_FULL_VERIFY: '0'", "basic-commands-once-in-order"),
            ("verify-worktree.mjs after", "verify-worktree.mjs before", "basic-worktree-after"),
            ("ci-finish", "ci-begin", "basic-cleanup"),
            ("if-no-files-found: error", "if-no-files-found: ignore", "basic-resource-record"),
        ]:
            with self.subTest(anchor=anchor, replacement=replacement):
                self.assertEqual(self.fixed_text.count(anchor), 1)
                self.assertIn(expected, self._audit(self.fixed_text.replace(anchor, replacement)).failures)

    def test_each_basic_command_runs_exactly_once_and_in_order(self):
        for index, command in enumerate(BASIC_COMMANDS):
            line = f"        run: {command}\n"
            self.assertEqual(self.fixed_text.count(line), 1)
            other = f"        run: {BASIC_COMMANDS[index - 1]}\n"
            swapped = self.fixed_text.replace(line, "SWAP").replace(other, line).replace("SWAP", other)
            for broken in (self.fixed_text.replace(line, ""), swapped,
                           self.fixed_text.replace(line, line + f"      - run: {command}\n")):
                with self.subTest(command=command):
                    self.assertIn("basic-commands-once-in-order", self._audit(broken).failures)

    def test_negative_mutations_are_detected_for_every_semantic_check(self):
        cases = _mutate_ci_cases(self.fixed_text)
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
    parser.add_argument("--old-only", action="store_true", help="with --audit: run static checks without expression and dependency analysis")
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
