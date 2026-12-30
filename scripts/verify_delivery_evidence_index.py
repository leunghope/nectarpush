#!/usr/bin/env python3
"""Build and verify an independent evidence index for a delivery report.

Usage:
    python3 -B scripts/verify_delivery_evidence_index.py REPORT [--out INDEX.json]

The validator parses REPORT itself (Markdown prose, tables, code spans, fenced
commands and embedded machine-readable blocks).  Every cited evidence path or
glob must either:

* resolve to one or more existing files/directories (files carry sha256/size),
  under the approved evidence roots /tmp/np2-final-v8/ and /tmp/np2-final-v7/
  or as a repository-relative path; or
* be listed in the report's `evidence-missing` declaration block (between
  `<!-- evidence-missing:start -->` and `<!-- evidence-missing:end -->`) with a
  non-empty reason and status in {未执行, 缺失}.  A declared-missing path must
  NOT resolve today (stale declarations fail).
* be a self-output artifact of this validator (the `--out` JSON and same-stem
  `.stdout`/log siblings): these are recorded separately in `self_outputs`
  because an index cannot hash the file it is writing or the stdout being
  captured live.  All other citations are still verified.

Optional `evidence-claims` block (between `<!-- evidence-claims:start -->` and
`<!-- evidence-claims:end -->`) contains machine-checkable assertions about
commands, step counts, exit codes and bytes, e.g.:

    {"claims": [
      {"id": "real3-invocation", "target": "/tmp/np2-final-v8/lead/run-real3.sh",
       "check": "contains", "value": "bash scripts/verify.sh --go"},
      {"id": "real3-rc", "target": "/tmp/np2-final-v8/lead/verify-real3.rc",
       "check": "equals", "value": "0"},
      {"id": "v7-unchanged", "target": "docs/qa-evidence/go-migration/remediation-acceptance-v7.md",
       "check": "sha256", "value": "<hex>"},
      {"id": "csv-utf8", "target": "docs/go-migration-exec/resource-cleanup-inventory-v8-2026-12-30.csv",
       "check": "utf8_no_bom"}
    ]}

Check kinds: contains, not_contains, regex, regex_not, equals, sha256,
utf8_no_bom, exists.

Exit codes: 0 = every citation resolved or validly declared missing, and every
claim passed; 1 = verification failure (unresolved citation, stale/invalid
declaration, failed claim, report encoding/BOM error); 2 = usage/IO error.

The JSON index records the report sha256, entry/citation counts, resolved and
declared-missing counts, per-path sha256/size for files, declaration reasons,
claim results and errors.  This script is read-only with respect to the report
and evidence; it only writes --out when requested.
"""
from __future__ import annotations

import argparse
import datetime as _dt
import glob
import hashlib
import json
import os
import re
import sys
from pathlib import Path

TOOL = "verify_delivery_evidence_index.py"
SCHEMA_VERSION = 1
ALLOWED_EVIDENCE_ROOTS = ("/tmp/np2-final-v8", "/tmp/np2-final-v7")
ALLOWED_MISSING_STATUSES = ("未执行", "缺失")

ROOT_FILES = (
    "README.md",
    "CONTRIBUTING.md",
    "SECURITY.md",
    "CHANGELOG.md",
    "PROJECT_INDEX.md",
    "AGENTS.md",
    "package.json",
    "pnpm-lock.yaml",
    "pnpm-workspace.yaml",
    ".gitignore",
)

# Absolute paths: approved /tmp roots plus any other absolute path that looks
# like a filesystem citation (captured so disallowed roots fail loudly).
_ABS_PREFIXES = "tmp|private|Users|home|var|opt|etc|usr|bin|root|dev"
_ABS_RE = r"(?<![\w./-])/(?:%s)/[A-Za-z0-9_./*?+@%%=-]+" % _ABS_PREFIXES
_REL_RE = (
    r"(?<![\w./-])(?:apps|scripts|deploy|docs|packages|prompts?|prompt-kit|"
    r"\.github)/[A-Za-z0-9_./*?+@%%=-]+"
)
_ROOT_RE = (
    r"(?<![\w./-])(?:%s)(?![\w-])"
    % "|".join(re.escape(name) for name in ROOT_FILES)
)
CITATION_RE = re.compile("(?P<abs>%s)|(?P<rel>%s)|(?P<root>%s)" % (_ABS_RE, _REL_RE, _ROOT_RE))
URL_RE = re.compile(r"https?://[^\s)\]>`]+")
MISSING_BLOCK_RE = re.compile(
    r"<!--\s*evidence-missing:start\s*-->\s*```(?:json)?\s*\n(.*?)\n```\s*"
    r"<!--\s*evidence-missing:end\s*-->",
    re.S,
)
CLAIMS_BLOCK_RE = re.compile(
    r"<!--\s*evidence-claims:start\s*-->\s*```(?:json)?\s*\n(.*?)\n```\s*"
    r"<!--\s*evidence-claims:end\s*-->",
    re.S,
)


class UsageError(Exception):
    """Raised for bad invocation (exit code 2)."""


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def sha256_file(path: str) -> str:
    digest = hashlib.sha256()
    with open(path, "rb") as handle:
        for chunk in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def read_text(path: str) -> str:
    return Path(path).read_text(encoding="utf-8", errors="replace")


def _allowed_absolute(citation: str) -> bool:
    for root in ALLOWED_EVIDENCE_ROOTS:
        if citation == root or citation.startswith(root + "/"):
            return True
    return False


def _display_path(path: str, repo_root: str, is_abs: bool) -> str:
    if is_abs:
        return path
    try:
        rel = os.path.relpath(path, repo_root)
    except ValueError:
        return path
    if rel.startswith(".."):
        return path
    return rel.replace(os.sep, "/")


def _file_match(path: str, display: str) -> dict:
    return {
        "path": display,
        "type": "file",
        "size": os.path.getsize(path),
        "sha256": sha256_file(path),
    }


def _dir_match(path: str, display: str) -> dict:
    try:
        entries = len(os.listdir(path))
    except OSError:
        entries = None
    return {"path": display, "type": "directory", "entries": entries}


def resolve_citation(citation: str, repo_root: str) -> dict:
    """Resolve one citation (path or glob) against the approved roots/repo.

    Returns a dict with keys: status ('resolved'|'unresolved'), kind, matches,
    reason (only when unresolved), and absolute_paths (internal helper).
    """
    is_abs = citation.startswith("/")
    if is_abs:
        if not _allowed_absolute(citation):
            return {
                "status": "unresolved",
                "kind": "absolute",
                "matches": [],
                "reason": "disallowed_root (only /tmp/np2-final-v8 and /tmp/np2-final-v7 are approved evidence roots)",
            }
        base = os.path.normpath(citation)
    else:
        base = os.path.normpath(os.path.join(repo_root, citation))

    has_magic = glob.has_magic(citation)
    kind = (
        ("absolute" if is_abs else "repo") + ("_glob" if has_magic else "")
    )

    if not has_magic:
        if not os.path.exists(base) and not os.path.islink(base):
            return {
                "status": "unresolved",
                "kind": kind + "_file",
                "matches": [],
                "reason": "not_found",
            }
        display = _display_path(base, repo_root, is_abs)
        if os.path.isdir(base):
            return {
                "status": "resolved",
                "kind": kind + "_dir",
                "matches": [_dir_match(base, display)],
            }
        if os.path.isfile(base):
            return {
                "status": "resolved",
                "kind": kind + "_file",
                "matches": [_file_match(base, display)],
            }
        return {
            "status": "unresolved",
            "kind": kind + "_file",
            "matches": [],
            "reason": "not_a_regular_file_or_directory",
        }

    matches_raw = sorted(set(glob.glob(base, recursive=True)))
    matches = []
    for hit in matches_raw:
        display = _display_path(hit, repo_root, is_abs)
        if os.path.isfile(hit):
            matches.append(_file_match(hit, display))
        elif os.path.isdir(hit):
            matches.append(_dir_match(hit, display))
        else:
            matches.append({"path": display, "type": "special"})
    if not matches:
        return {
            "status": "unresolved",
            "kind": kind,
            "matches": [],
            "reason": "glob_no_match",
        }
    return {"status": "resolved", "kind": kind, "matches": matches}


def _parse_embedded_json(text: str, block_re, marker: str, errors: list):
    found = list(block_re.finditer(text))
    if not found:
        return None
    if len(found) > 1:
        errors.append("%s block appears %d times; expected at most one" % (marker, len(found)))
    raw = found[0].group(1)
    try:
        return json.loads(raw)
    except json.JSONDecodeError as exc:
        errors.append("%s block is not valid JSON: %s" % (marker, exc))
        return None


def extract_citations(text: str) -> dict:
    """Return {citation: {'occurrences': int, 'line_numbers': [int]}}."""
    masked = URL_RE.sub(lambda m: " " * len(m.group(0)), text)
    occurrences = {}
    for match in CITATION_RE.finditer(masked):
        token = match.group(0).rstrip(".-")
        if not token or token in ("/", "docs/", "scripts/", "deploy/", "apps/", "packages/"):
            continue
        # Trailing slash means a directory citation; keep it as written.
        line = text.count("\n", 0, match.start()) + 1
        item = occurrences.setdefault(token, {"occurrences": 0, "line_numbers": []})
        item["occurrences"] += 1
        if line not in item["line_numbers"]:
            item["line_numbers"].append(line)
    return occurrences


def load_declarations(text: str, repo_root: str, errors: list, warnings: list):
    block = _parse_embedded_json(text, MISSING_BLOCK_RE, "evidence-missing", errors)
    declared = {}
    if block is None:
        return declared
    items = block.get("declarations") if isinstance(block, dict) else block
    if not isinstance(items, list):
        errors.append("evidence-missing block must contain a list in 'declarations'")
        return declared
    for index, item in enumerate(items):
        label = "declarations[%d]" % index
        if not isinstance(item, dict):
            errors.append("%s is not an object" % label)
            continue
        path = item.get("path")
        status = item.get("status")
        reason = item.get("reason")
        if not isinstance(path, str) or not path.strip():
            errors.append("%s.path must be a non-empty string" % label)
            continue
        if status not in ALLOWED_MISSING_STATUSES:
            errors.append("%s.status must be one of %s" % (label, "/".join(ALLOWED_MISSING_STATUSES)))
            continue
        if not isinstance(reason, str) or len(reason.strip()) < 4:
            errors.append("%s.reason must explain why evidence is missing/unexecuted" % label)
            continue
        if path in declared:
            errors.append("%s duplicates declared path %s" % (label, path))
            continue
        resolution = resolve_citation(path, repo_root)
        if resolution["status"] == "resolved":
            errors.append(
                "stale missing declaration %s: it resolves to existing evidence; remove declaration or citation"
                % path
            )
            continue
        if resolution["reason"].startswith("disallowed_root"):
            errors.append("declared missing path %s is outside approved evidence roots/repo" % path)
            continue
        declared[path] = {
            "pattern": path,
            "status": status,
            "reason": reason.strip(),
            "resolves_now": False,
            "cited_in_report": False,
        }
    return declared


def run_claims(text: str, repo_root: str, errors: list, warnings: list):
    block = _parse_embedded_json(text, CLAIMS_BLOCK_RE, "evidence-claims", errors)
    results = []
    if block is None:
        return results
    claims = block.get("claims") if isinstance(block, dict) else block
    if not isinstance(claims, list):
        errors.append("evidence-claims block must contain a list in 'claims'")
        return results
    seen_ids = set()
    for index, claim in enumerate(claims):
        label = "claims[%d]" % index
        if not isinstance(claim, dict):
            errors.append("%s is not an object" % label)
            continue
        claim_id = claim.get("id")
        target = claim.get("target")
        check = claim.get("check")
        value = claim.get("value")
        if not isinstance(claim_id, str) or not claim_id.strip():
            errors.append("%s.id must be a non-empty string" % label)
            continue
        if claim_id in seen_ids:
            errors.append("duplicate claim id %s" % claim_id)
            continue
        seen_ids.add(claim_id)
        if not isinstance(target, str) or not target.strip():
            errors.append("claim %s: target must be a non-empty string" % claim_id)
            continue
        if check not in (
            "contains",
            "not_contains",
            "regex",
            "regex_not",
            "equals",
            "sha256",
            "utf8_no_bom",
            "exists",
        ):
            errors.append("claim %s: unknown check %r" % (claim_id, check))
            continue
        resolution = resolve_citation(target, repo_root)
        if resolution["status"] != "resolved" or resolution["kind"].endswith("_glob") or resolution["kind"].endswith("_dir"):
            errors.append("claim %s: target %s must be an existing regular file" % (claim_id, target))
            results.append({"id": claim_id, "target": target, "check": check, "passed": False, "detail": "target not an existing file"})
            continue
        # Re-resolve exact file path: citations under repo are relative; absolute intended as absolute.
        is_abs = target.startswith("/")
        file_path = os.path.normpath(target) if is_abs else os.path.join(repo_root, target)
        if not os.path.isfile(file_path):
            errors.append("claim %s: target %s is not a regular file" % (claim_id, target))
            results.append({"id": claim_id, "target": target, "check": check, "passed": False, "detail": "target not a regular file"})
            continue
        passed = False
        detail = ""
        try:
            if check == "utf8_no_bom":
                raw = Path(file_path).read_bytes()
                has_bom = raw.startswith(b"\xef\xbb\xbf")
                try:
                    raw.decode("utf-8")
                    decode_ok = True
                except UnicodeDecodeError as exc:
                    decode_ok = False
                    detail = "UTF-8 decode failed: %s" % exc
                passed = (not has_bom) and decode_ok
                if not detail:
                    detail = "BOM=%s, UTF-8 decode=%s" % (has_bom, decode_ok)
            elif check == "sha256":
                actual = sha256_file(file_path)
                expected = str(value or "").strip().lower()
                passed = actual == expected
                detail = "actual=%s expected=%s" % (actual, expected or "<missing>")
            elif check == "exists":
                passed = os.path.isfile(file_path)
                detail = "file exists" if passed else "file missing"
            else:
                content = read_text(file_path)
                if check == "equals":
                    actual = content.strip()
                    expected = str(value if value is not None else "").strip()
                    passed = actual == expected
                    detail = "actual=%r expected=%r" % (actual[:120], expected[:120])
                elif check == "contains":
                    needle = str(value)
                    passed = needle in content
                    detail = "substring %s" % ("found" if passed else "NOT found")
                elif check == "not_contains":
                    needle = str(value)
                    passed = needle not in content
                    detail = "forbidden substring %s" % ("absent" if passed else "FOUND")
                elif check in ("regex", "regex_not"):
                    pattern = str(value)
                    try:
                        found = re.search(pattern, content, re.MULTILINE) is not None
                    except re.error as exc:
                        errors.append("claim %s: invalid regex %r: %s" % (claim_id, pattern, exc))
                        found = None
                    if found is None:
                        passed = False
                        detail = "invalid regex"
                    else:
                        passed = found if check == "regex" else (not found)
                        detail = "regex %s" % ("matched" if found else "did not match")
        except OSError as exc:
            errors.append("claim %s: cannot read target %s: %s" % (claim_id, target, exc))
            results.append({"id": claim_id, "target": target, "check": check, "passed": False, "detail": "read error"})
            continue
        if value is not None and check not in ("sha256",):
            detail += " value=%r" % (str(value)[:160],)
        results.append(
            {
                "id": claim_id,
                "target": target,
                "check": check,
                "value": value,
                "passed": bool(passed),
                "detail": detail,
            }
        )
        if not passed:
            errors.append("claim %s failed (%s on %s): %s" % (claim_id, check, target, detail))
    return results


def _resolved_base(citation: str, repo_root: str) -> str:
    if citation.startswith("/"):
        return os.path.normpath(citation)
    return os.path.normpath(os.path.join(repo_root, citation))


def validate_report(report_path: str, repo_root: str, self_output_stem: str | None = None) -> dict:
    errors = []
    warnings = []
    report_abs = os.path.abspath(report_path)
    if not os.path.isfile(report_abs):
        raise UsageError("report not found: %s" % report_path)
    raw = Path(report_abs).read_bytes()
    report_sha = sha256_bytes(raw)
    has_bom = raw.startswith(b"\xef\xbb\xbf")
    decode_ok = True
    try:
        text = raw.decode("utf-8")
    except UnicodeDecodeError as exc:
        decode_ok = False
        errors.append("report is not valid UTF-8: %s" % exc)
        text = raw.decode("utf-8", errors="replace")
    if has_bom:
        errors.append("report has a UTF-8 BOM; new docs must be UTF-8 without BOM")

    declarations = load_declarations(text, repo_root, errors, warnings)
    citations = extract_citations(text)

    entries = []
    self_outputs = []
    unresolved = 0
    declared_missing = 0
    resolved = 0
    for citation in sorted(citations):
        info = citations[citation]
        if self_output_stem and _resolved_base(citation, repo_root).startswith(self_output_stem):
            self_outputs.append(
                {
                    "citation": citation,
                    "occurrences": info["occurrences"],
                    "line_numbers": info["line_numbers"],
                    "exists_at_scan": os.path.exists(_resolved_base(citation, repo_root)),
                    "note": "self-output artifact of this validation run (--out stem); excluded from hashing",
                }
            )
            continue
        resolution = resolve_citation(citation, repo_root)
        entry = {
            "citation": citation,
            "kind": resolution["kind"],
            "occurrences": info["occurrences"],
            "line_numbers": info["line_numbers"],
        }
        if resolution["status"] == "resolved":
            entry["status"] = "resolved"
            entry["matches"] = resolution["matches"]
            resolved += 1
        elif citation in declarations:
            entry["status"] = "declared_missing"
            entry["reason"] = declarations[citation]["reason"]
            entry["declared_status"] = declarations[citation]["status"]
            entry["matches"] = []
            declared_missing += 1
            declarations[citation]["cited_in_report"] = True
        else:
            entry["status"] = "unresolved"
            entry["reason"] = resolution["reason"]
            entry["matches"] = []
            unresolved += 1
            errors.append(
                "unresolved citation %s (lines %s): %s"
                % (citation, ",".join(str(n) for n in info["line_numbers"]), resolution["reason"])
            )
        entries.append(entry)

    for pattern, declaration in declarations.items():
        if not declaration["cited_in_report"]:
            warnings.append(
                "declaration %s is not cited in the report body (still checked absent)" % pattern
            )

    claims = run_claims(text, repo_root, errors, warnings)

    summary = {
        "entries": len(entries),
        "citation_occurrences": sum(item["occurrences"] for item in entries),
        "resolved_entries": resolved,
        "resolved_file_entries": sum(1 for e in entries if e["status"] == "resolved" and any(m.get("type") == "file" for m in e["matches"])),
        "resolved_directory_entries": sum(1 for e in entries if e["status"] == "resolved" and e["matches"] and all(m.get("type") == "directory" for m in e["matches"])),
        "resolved_glob_entries": sum(1 for e in entries if e["status"] == "resolved" and "_glob" in e["kind"]),
        "declared_missing_entries": declared_missing,
        "unresolved_entries": unresolved,
        "declarations": len(declarations),
        "self_output_entries": len(self_outputs),
        "claims_total": len(claims),
        "claims_passed": sum(1 for c in claims if c["passed"]),
        "claims_failed": sum(1 for c in claims if not c["passed"]),
    }
    result_ok = not errors
    try:
        report_display = os.path.relpath(report_abs, repo_root).replace(os.sep, "/")
        if report_display.startswith(".."):
            report_display = report_abs
    except ValueError:
        report_display = report_abs

    return {
        "schema": SCHEMA_VERSION,
        "tool": TOOL,
        "generatedAt": _dt.datetime.now(_dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "report": {
            "path": report_display,
            "sha256": report_sha,
            "bytes": len(raw),
            "lines": len(text.splitlines()),
            "utf8": decode_ok,
            "utf8_no_bom": (not has_bom) and decode_ok,
        },
        "evidence_roots": list(ALLOWED_EVIDENCE_ROOTS),
        "result": "PASS" if result_ok else "FAIL",
        "summary": summary,
        "entries": entries,
        "self_outputs": self_outputs,
        "declarations": list(declarations.values()),
        "claims": claims,
        "warnings": warnings,
        "errors": errors,
    }


def print_human(index: dict, out_path: str | None) -> None:
    report = index["report"]
    summary = index["summary"]
    print("report: %s" % report["path"])
    print("report sha256: %s  bytes=%s  lines=%s  utf8_no_bom=%s" % (
        report["sha256"], report["bytes"], report["lines"], report["utf8_no_bom"]))
    print(
        "entries: %d (occurrences %d) resolved=%d (files=%d, dirs=%d, globs=%d) declared_missing=%d unresolved=%d"
        % (
            summary["entries"],
            summary["citation_occurrences"],
            summary["resolved_entries"],
            summary["resolved_file_entries"],
            summary["resolved_directory_entries"],
            summary["resolved_glob_entries"],
            summary["declared_missing_entries"],
            summary["unresolved_entries"],
        )
    )
    print("declarations: %d" % summary["declarations"])
    if index.get("self_outputs"):
        print("self-outputs: %d (excluded from evidence hashing: %s)" % (
            len(index["self_outputs"]),
            ", ".join(item["citation"] for item in index["self_outputs"]),
        ))
    print("claims: %d/%d passed" % (summary["claims_passed"], summary["claims_total"]))
    if out_path:
        print("index: %s" % out_path)
    for error in index["errors"]:
        print("ERROR: %s" % error, file=sys.stderr)
    for warning in index["warnings"]:
        print("WARN: %s" % warning, file=sys.stderr)
    print("RESULT: %s" % index["result"])
    if index["result"] != "PASS":
        for entry in index["entries"]:
            if entry["status"] == "unresolved":
                print("  unresolved: %s (lines %s) -> %s" % (
                    entry["citation"], ",".join(str(n) for n in entry["line_numbers"]), entry["reason"]))
        for claim in index["claims"]:
            if not claim["passed"]:
                print("  failed claim: %s (%s on %s) -> %s" % (
                    claim["id"], claim["check"], claim["target"], claim["detail"]))


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(
        description="Build/verify an independent evidence index for a delivery report."
    )
    parser.add_argument("report", help="Markdown report to parse")
    parser.add_argument("--out", help="write JSON index to this path")
    parser.add_argument(
        "--repo-root",
        default=str(Path(__file__).resolve().parent.parent),
        help="repository root for repo-relative citations (default: parent of scripts/)",
    )
    args = parser.parse_args(argv)
    repo_root = os.path.abspath(args.repo_root)
    if not os.path.isdir(repo_root):
        print("ERROR: repo root not found: %s" % repo_root, file=sys.stderr)
        return 2
    self_output_stem = None
    if args.out:
        out_abs = os.path.abspath(args.out)
        if os.path.basename(out_abs).startswith("report-evidence-index-"):
            self_output_stem = os.path.splitext(out_abs)[0]
    try:
        index = validate_report(args.report, repo_root, self_output_stem=self_output_stem)
    except UsageError as exc:
        print("ERROR: %s" % exc, file=sys.stderr)
        return 2
    except OSError as exc:
        print("ERROR: %s" % exc, file=sys.stderr)
        return 2
    if args.out:
        out_path = os.path.abspath(args.out)
        try:
            parent = os.path.dirname(out_path)
            if parent and not os.path.isdir(parent):
                os.makedirs(parent, exist_ok=True)
            with open(out_path, "w", encoding="utf-8", newline="\n") as handle:
                json.dump(index, handle, ensure_ascii=False, indent=2)
                handle.write("\n")
        except OSError as exc:
            print("ERROR: cannot write index %s: %s" % (out_path, exc), file=sys.stderr)
            return 2
    print_human(index, os.path.abspath(args.out) if args.out else None)
    return 0 if index["result"] == "PASS" else 1


if __name__ == "__main__":
    sys.exit(main())
