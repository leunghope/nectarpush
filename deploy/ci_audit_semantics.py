"""Semantic audit for .github/workflows/ci.yml (CI-02 remediation).

Companion to deploy/test_ci_workflow.py.  The original audit port in that file
keeps its 152 historical checks; this module adds dependency-free checks for
expression syntax/context availability, step-level runtime path flow and
artifact/evidence propagation.  Nothing here executes workflow code.
"""

from __future__ import annotations

import pathlib
import re
from typing import Any, Iterable


# ---------------------------------------------------------------------------
# GitHub expression parser (tokenizer + recursive descent)
# ---------------------------------------------------------------------------

KNOWN_CONTEXTS = frozenset(
    {"github", "env", "vars", "job", "jobs", "steps", "runner", "secrets", "strategy", "matrix", "needs", "inputs"}
)

ALLOWED_FUNCTIONS = frozenset(
    {
        "contains",
        "startswith",
        "endswith",
        "format",
        "join",
        "tojson",
        "fromjson",
        "hashfiles",
        "success",
        "always",
        "cancelled",
        "failure",
    }
)

STATUS_FUNCTIONS = frozenset({"success", "always", "cancelled", "failure"})

# Property catalogues from the GitHub "Contexts" reference.  Only the static
# contexts need an exhaustive list; env/matrix/steps/needs/secrets/vars/inputs
# are validated dynamically by the workflow-specific checks below.
STATIC_CONTEXT_PROPS: dict[str, frozenset[str]] = {
    "github": frozenset(
        {
            "action", "action_path", "action_ref", "action_repository", "action_status",
            "actor", "actor_id", "api_url", "artifacts", "artifacts_list", "base_ref",
            "env", "event", "event_name", "event_path", "graphql_url", "head_ref",
            "job", "output", "path", "ref", "ref_name", "ref_protected", "ref_type",
            "repository", "repository_id", "repository_owner", "repository_owner_id",
            "repositoryUrl", "retention_days", "run_attempt", "run_id", "run_number",
            "secret_source", "server_url", "sha", "token", "triggering_actor",
            "workflow", "workflow_ref", "workflow_sha", "workspace",
        }
    ),
    "runner": frozenset({"name", "os", "arch", "temp", "tool_cache", "debug", "environment"}),
    "job": frozenset(
        {
            "status", "container", "services", "check_run_id", "workflow_ref", "workflow_sha",
            "workflow_repository", "workflow_file_path",
        }
    ),
    "strategy": frozenset({"fail-fast", "job-index", "job-total", "max-parallel"}),
}

# Context availability per workflow key (GitHub docs, Context availability).
WF_NAME = frozenset({"github", "inputs", "vars"})
WF_CONCURRENCY = frozenset({"github", "inputs", "vars"})
WF_ENV = frozenset({"github", "secrets", "inputs", "vars"})

JOB_ENV = frozenset({"github", "needs", "strategy", "matrix", "vars", "secrets", "inputs"})
JOB_NAME = frozenset({"github", "needs", "strategy", "matrix", "vars", "inputs"})
JOB_IF = frozenset({"github", "needs", "vars", "inputs"})
JOB_RUNS_ON = frozenset({"github", "needs", "strategy", "matrix", "vars", "inputs"})
JOB_STRATEGY = frozenset({"github", "needs", "vars", "inputs"})
JOB_DEFAULTS = frozenset({"github", "needs", "strategy", "matrix", "env", "vars", "inputs"})
JOB_TIMEOUT = frozenset({"github", "needs", "strategy", "matrix", "vars", "inputs"})
JOB_CONTINUE = frozenset({"github", "needs", "strategy", "vars", "matrix", "inputs"})
JOB_ENVIRONMENT = frozenset({"github", "needs", "strategy", "matrix", "vars", "inputs"})
JOB_CONCURRENCY = frozenset({"github", "needs", "strategy", "matrix", "inputs", "vars"})
JOB_CONTAINER = frozenset({"github", "needs", "strategy", "matrix", "vars", "inputs"})

STEP_ALL = frozenset(
    {"github", "needs", "strategy", "matrix", "job", "runner", "env", "vars", "secrets", "steps", "inputs"}
)
STEP_IF = frozenset(
    {"github", "needs", "strategy", "matrix", "job", "runner", "env", "vars", "steps", "inputs"}
)
STEP_USES = frozenset()  # GitHub does not allow contexts in step `uses`


class _ExprError(ValueError):
    pass


def _tokenize_expression(text: str) -> list[tuple[str, str]]:
    tokens: list[tuple[str, str]] = []
    i = 0
    n = len(text)
    while i < n:
        c = text[i]
        if c.isspace():
            i += 1
            continue
        if c == "'":
            j = i + 1
            buf: list[str] = []
            while j < n:
                if text[j] == "'":
                    if j + 1 < n and text[j + 1] == "'":
                        buf.append("'")
                        j += 2
                        continue
                    break
                buf.append(text[j])
                j += 1
            else:
                raise _ExprError("unterminated string literal")
            tokens.append(("str", "".join(buf)))
            i = j + 1
            continue
        if c.isdigit():
            m = re.match(r"\d+(?:\.\d+)?", text[i:])
            assert m is not None
            tokens.append(("num", m.group(0)))
            i += len(m.group(0))
            continue
        if c.isalpha() or c == "_":
            m = re.match(r"[A-Za-z_][A-Za-z0-9_-]*", text[i:])
            assert m is not None
            tokens.append(("ident", m.group(0)))
            i += len(m.group(0))
            continue
        two = text[i : i + 2]
        if two in ("&&", "||", "==", "!=", "<=", ">="):
            tokens.append(("op", two))
            i += 2
            continue
        if c in "!<>+-*/%(),.[]":
            tokens.append(("op", c))
            i += 1
            continue
        raise _ExprError(f"unexpected character {c!r}")
    return tokens


class _ExprParser:
    def __init__(self, tokens: list[tuple[str, str]], source: str):
        self.tokens = tokens
        self.source = source
        self.pos = 0
        self.contexts: list[tuple[str, list[str], str]] = []
        self.functions: list[str] = []

    def peek(self):
        return self.tokens[self.pos] if self.pos < len(self.tokens) else None

    def peek_val(self):
        tok = self.peek()
        return tok[1] if tok is not None else None

    def advance(self):
        tok = self.peek()
        if tok is None:
            raise _ExprError("unexpected end of expression")
        self.pos += 1
        return tok

    def parse(self):
        self._or()
        if self.peek() is not None:
            tok = self.peek()
            raise _ExprError(f"unexpected token {tok[1]!r}")

    def _or(self):
        self._and()
        while self.peek_val() == "||":
            self.advance()
            self._and()

    def _and(self):
        self._equality()
        while self.peek_val() == "&&":
            self.advance()
            self._equality()

    def _equality(self):
        self._relational()
        while self.peek_val() in ("==", "!="):
            self.advance()
            self._relational()

    def _relational(self):
        self._additive()
        while self.peek_val() in ("<", "<=", ">", ">="):
            self.advance()
            self._additive()

    def _additive(self):
        self._multiplicative()
        while self.peek_val() in ("+", "-"):
            self.advance()
            self._multiplicative()

    def _multiplicative(self):
        self._unary()
        while self.peek_val() in ("*", "/", "%"):
            self.advance()
            self._unary()

    def _unary(self):
        if self.peek_val() == "!":
            self.advance()
            self._unary()
        else:
            self._primary()

    def _primary(self):
        tok = self.peek()
        if tok is None:
            raise _ExprError("unexpected end of expression")
        kind, val = tok
        if kind in ("str", "num"):
            self.advance()
            return
        if kind == "ident":
            self.advance()
            low = val.lower()
            if self.peek_val() == "(":
                if low not in ALLOWED_FUNCTIONS:
                    raise _ExprError(f"unknown function {val!r}")
                self.advance()  # (
                self.functions.append(low)
                if self.peek_val() != ")":
                    self._or()
                    while self.peek_val() == ",":
                        self.advance()
                        self._or()
                if self.peek_val() != ")":
                    raise _ExprError("missing closing ')' in function call")
                self.advance()
                return
            if low in ("true", "false", "null"):
                return
            root = low
            props: list[str] = []
            while self.peek_val() in (".", "["):
                if self.peek_val() == ".":
                    self.advance()
                    tok2 = self.peek()
                    if tok2 is None or (tok2[0] != "ident" and tok2[1] != "*"):
                        raise _ExprError("expected property name after '.'")
                    props.append(self.advance()[1])
                else:
                    self.advance()  # [
                    depth = 1
                    while depth > 0:
                        t = self.peek()
                        if t is None:
                            raise _ExprError("missing closing ']' in index expression")
                        if t[1] == "[":
                            depth += 1
                        elif t[1] == "]":
                            depth -= 1
                        self.advance()
                    props.append("[]")
            self.contexts.append((root, props, val))
            return
        if val == "(":
            self.advance()
            self._or()
            if self.peek_val() != ")":
                raise _ExprError("missing closing ')'")
            self.advance()
            return
        raise _ExprError(f"unexpected token {val!r}")

    def finalize(self):
        if self.pos != len(self.tokens):
            tok = self.tokens[self.pos]
            raise _ExprError(f"unexpected token {tok[1]!r}")


def parse_expression(expr_text: str) -> tuple[list[tuple[str, list[str], str]], list[str]]:
    """Parse one expression body; raises _ExprError on malformed input."""
    tokens = _tokenize_expression(expr_text)
    parser = _ExprParser(tokens, expr_text)
    parser.parse()
    parser.finalize()
    return parser.contexts, parser.functions


# ---------------------------------------------------------------------------
# Workflow helpers
# ---------------------------------------------------------------------------

_EXPR_PATTERN = re.compile(r"\$\{\{(.*?)\}\}", re.DOTALL)
_EXPR_OPEN = re.compile(r"\$\{\{")


def _expr_matches(text: str) -> list[str]:
    return [m.group(1).strip() for m in _EXPR_PATTERN.finditer(text)]


def _scan_expression_text(text: str) -> tuple[list[str], list[str]]:
    """Return (closed expression bodies, malformed delimiter diagnostics).

    Deliberately tolerant of literal ``}}`` that is not opened by ``${{``
    (shell snippets occasionally contain it), but an unclosed ``${{`` is
    always a workflow defect.
    """
    exprs: list[str] = []
    malformed: list[str] = []
    pos = 0
    while True:
        opening = _EXPR_OPEN.search(text, pos)
        if opening is None:
            break
        end = text.find("}}", opening.end())
        if end == -1:
            malformed.append(
                f"unclosed expression starting at offset {opening.start()}: "
                f"{text[opening.start():opening.start() + 80]!r}"
            )
            break
        exprs.append(text[opening.end():end].strip())
        pos = end + 2
    return exprs, malformed


def _walk_strings(obj: Any) -> Iterable[str]:
    if isinstance(obj, dict):
        for value in obj.values():
            yield from _walk_strings(value)
    elif isinstance(obj, list):
        for value in obj:
            yield from _walk_strings(value)
    elif isinstance(obj, str):
        yield obj


def _job_steps(job: Any) -> list[dict]:
    steps = job.get("steps") if isinstance(job, dict) else None
    if not isinstance(steps, list):
        return []
    return [step if isinstance(step, dict) else {} for step in steps]


def _as_list(value: Any) -> list:
    if value is None:
        return []
    if isinstance(value, list):
        return value
    return [value]


def _matrix(job: Any) -> dict:
    if not isinstance(job, dict):
        return {}
    strategy = job.get("strategy")
    if not isinstance(strategy, dict):
        return {}
    matrix = strategy.get("matrix")
    return matrix if isinstance(matrix, dict) else {}


def _matrix_axes(job: Any) -> dict:
    return {k: v for k, v in _matrix(job).items() if k not in ("include", "exclude")}


def _matrix_include(job: Any) -> list:
    inc = _matrix(job).get("include", [])
    return inc if isinstance(inc, list) else []


def _matrix_keys(job: Any) -> set[str]:
    keys = set(_matrix_axes(job).keys())
    for entry in _matrix_include(job):
        if isinstance(entry, dict):
            keys.update(entry.keys())
    return keys


def _normalize_path(value: Any) -> str:
    if not isinstance(value, str):
        return ""
    v = value.strip()
    v = re.sub(r"\$\{\{\s*(.*?)\s*\}\}", lambda m: "${{ " + m.group(1).strip() + " }}", v)
    v = re.sub(r"(?<!:)/{2,}", "/", v)
    return v.rstrip("/")


def _strip_glob(value: Any) -> str:
    p = _normalize_path(value)
    for suffix in ("/**", "/*"):
        if p.endswith(suffix):
            return p[: -len(suffix)]
    return p


def _github_env_exports(run: str) -> list[str]:
    if run.strip() == "python3 -B scripts/lifecycle.py ci-begin":
        return ["NP_RUN_WORK", "NP_RUN_ID", "NP_RUN_EVIDENCE", "NP_RUN_RECORD"]
    return [
        m.group(1)
        for m in re.finditer(
            r'echo\s+["\']?([A-Za-z_][A-Za-z0-9_]*)=[^\n]*?>>\s*["\']?\$GITHUB_ENV',
            run,
        )
    ]


def _effective_env(job: Any, step_index: int | None, workflow_env: dict) -> dict:
    env: dict[str, Any] = dict(workflow_env or {})
    if isinstance(job, dict) and isinstance(job.get("env"), dict):
        env.update(job["env"])
    if isinstance(job, dict) and step_index is not None:
        steps = _job_steps(job)
        if 0 <= step_index < len(steps):
            step = steps[step_index]
            if isinstance(step.get("env"), dict):
                env.update(step["env"])
        for prev in steps[:step_index]:
            if isinstance(prev.get("run"), str):
                for key in _github_env_exports(prev["run"]):
                    env.setdefault(key, "<exported via GITHUB_ENV>")
    return env


def _resolve_env_refs(value: Any, env: dict) -> str | None:
    if not isinstance(value, str):
        return None

    def repl(match: re.Match) -> str:
        key = match.group(1)
        v = env.get(key)
        if not isinstance(v, str):
            return match.group(0)
        return v.strip()

    out = re.sub(r"\$\{\{\s*env\.([A-Za-z_][A-Za-z0-9_]*)\s*\}\}", repl, value)
    if re.search(r"\$\{\{\s*env\.", out):
        return None
    return out


def _needs_closure(job: Any, jobs: dict) -> set[str]:
    result: set[str] = set()
    stack = [n for n in _as_list(job.get("needs")) if isinstance(n, str)]
    while stack:
        name = stack.pop()
        if name in result:
            continue
        result.add(name)
        if name in jobs and isinstance(jobs[name], dict):
            stack.extend(n for n in _as_list(jobs[name].get("needs")) if isinstance(n, str))
    return result


# ---------------------------------------------------------------------------
# Expression site collection
# ---------------------------------------------------------------------------


class _ExprSite:
    __slots__ = ("job", "step_index", "step_id", "kind", "label", "allowed", "value")

    def __init__(self, job, step_index, step_id, kind, label, allowed, value):
        self.job = job
        self.step_index = step_index
        self.step_id = step_id
        self.kind = kind
        self.label = label
        self.allowed = allowed
        self.value = value


def _collect_expression_sites(doc: dict) -> list[_ExprSite]:
    sites: list[_ExprSite] = []

    def add(job, step_index, step_id, kind, label, value, allowed):
        if value is not None:
            sites.append(_ExprSite(job, step_index, step_id, kind, label, allowed, value))

    if isinstance(doc.get("name"), str):
        add(None, None, None, "workflow_name", "name", doc["name"], WF_NAME)
    if isinstance(doc.get("run-name"), str):
        add(None, None, None, "workflow_run_name", "run-name", doc["run-name"], WF_NAME)
    if isinstance(doc.get("env"), dict):
        for key, value in doc["env"].items():
            add(None, None, None, "workflow_env", f"env.{key}", value, WF_ENV)
    if "concurrency" in doc:
        add(None, None, None, "workflow_concurrency", "concurrency", doc["concurrency"], WF_CONCURRENCY)

    jobs = doc.get("jobs") if isinstance(doc.get("jobs"), dict) else {}
    for job_name, job in jobs.items():
        if not isinstance(job, dict):
            continue
        if isinstance(job.get("env"), dict):
            for key, value in job["env"].items():
                add(job_name, None, None, "job_env", f"jobs.{job_name}.env.{key}", value, JOB_ENV)
        for field, allowed in (
            ("name", JOB_NAME),
            ("if", JOB_IF),
            ("runs-on", JOB_RUNS_ON),
            ("timeout-minutes", JOB_TIMEOUT),
            ("continue-on-error", JOB_CONTINUE),
            ("environment", JOB_ENVIRONMENT),
            ("concurrency", JOB_CONCURRENCY),
        ):
            if field in job:
                add(job_name, None, None, "job_" + field.replace("-", "_"), f"jobs.{job_name}.{field}", job[field], allowed)
        for field, allowed in (
            ("strategy", JOB_STRATEGY),
            ("defaults", JOB_DEFAULTS),
            ("container", JOB_CONTAINER),
            ("services", JOB_CONTAINER),
        ):
            if field in job:
                add(job_name, None, None, "job_" + field, f"jobs.{job_name}.{field}", job[field], allowed)
        steps = job.get("steps")
        if isinstance(steps, list):
            for index, step in enumerate(steps):
                if not isinstance(step, dict):
                    continue
                step_id = step.get("id") if isinstance(step.get("id"), str) else None
                for field, allowed in (
                    ("name", STEP_ALL),
                    ("if", STEP_IF),
                    ("uses", STEP_USES),
                    ("with", STEP_ALL),
                    ("run", STEP_ALL),
                    ("working-directory", STEP_ALL),
                    ("continue-on-error", STEP_ALL),
                    ("timeout-minutes", STEP_ALL),
                    ("shell", STEP_ALL),
                ):
                    if field in step:
                        add(
                            job_name,
                            index,
                            step_id,
                            "step_" + field.replace("-", "_"),
                            f"jobs.{job_name}.steps[{index}].{field}",
                            step[field],
                            allowed,
                        )
                if isinstance(step.get("env"), dict):
                    for key, value in step["env"].items():
                        add(
                            job_name,
                            index,
                            step_id,
                            "step_env",
                            f"jobs.{job_name}.steps[{index}].env.{key}",
                            value,
                            STEP_ALL,
                        )
    return sites


# ---------------------------------------------------------------------------
# Semantic audit
# ---------------------------------------------------------------------------

CRITICAL_ENV_VARS = ("GOBIN", "NP_CI_DB_ENV", "NP_CI_TLS_ENV", "NP_CI_TLS_ROOT", "NP_DB_TLS_LOG_DIR")
RUNTIME_PATH_VARS = ("GOBIN", "NP_VERIFY_EVIDENCE_DIR", "NP_DB_TLS_LOG_DIR", "NP_CI_TLS_ROOT", "NP_CI_DB_ENV", "NP_CI_TLS_ENV")


def audit_semantics(doc: dict, raw: str, result: Any, root: pathlib.Path) -> None:
    check = result.check
    jobs = doc.get("jobs") if isinstance(doc.get("jobs"), dict) else {}
    workflow_env = doc.get("env") if isinstance(doc.get("env"), dict) else {}

    # ---- workflow shape / triggers --------------------------------------
    allowed_top = {"name", "run-name", "on", "permissions", "env", "defaults", "concurrency", "jobs"}
    extra_top = [k for k in doc if k not in allowed_top]
    check(
        "workflow-top-level-keys",
        not extra_top and isinstance(doc.get("on"), dict) and isinstance(doc.get("jobs"), dict),
        f"keys={list(doc)} extra={extra_top}",
    )
    on = doc.get("on") if isinstance(doc.get("on"), dict) else {}
    push = on.get("push") if isinstance(on.get("push"), dict) else {}
    branches = push.get("branches") if isinstance(push.get("branches"), list) else []
    check(
        "workflow-triggers-expected",
        "push" in on
        and "pull_request" in on
        and "main" in branches
        and any(isinstance(b, str) and "ci/go-candidate" in b for b in branches),
        f"push.branches={branches!r} pull_request={'pull_request' in on}",
    )

    # ---- expressions: coverage, syntax, context availability -------------
    sites = _collect_expression_sites(doc)
    all_exprs: list[str] = []
    malformed_exprs: list[str] = []
    for text in _walk_strings(doc):
        exprs, malformed = _scan_expression_text(text)
        all_exprs.extend(exprs)
        malformed_exprs.extend(malformed)
    site_exprs: list[str] = []
    for site in sites:
        for text in _walk_strings(site.value):
            site_exprs.extend(_expr_matches(text))
    check(
        "expression-sites-covered",
        len(site_exprs) == len(all_exprs) and len(all_exprs) > 0,
        f"all={len(all_exprs)} classified={len(site_exprs)} sites={len(sites)}",
    )

    syntax_errors: list[str] = list(malformed_exprs)
    context_errors: list[str] = []
    prop_errors: list[str] = []
    env_errors: list[str] = []
    matrix_errors: list[str] = []
    strategy_errors: list[str] = []
    steps_errors: list[str] = []
    needs_errors: list[str] = []
    function_errors: list[str] = []

    for site in sites:
        job = jobs.get(site.job) if site.job is not None else None
        for text in _walk_strings(site.value):
            for expr_text in _expr_matches(text):
                try:
                    contexts, functions = parse_expression(expr_text)
                except _ExprError as exc:
                    syntax_errors.append(f"{site.label}: {exc} in {expr_text!r}")
                    continue
                # status functions are only valid in if conditions; hashFiles only on step keys
                for fn in functions:
                    if fn in STATUS_FUNCTIONS and site.kind not in ("job_if", "step_if"):
                        function_errors.append(f"{site.label}: status function {fn}() is only valid in an if condition")
                    if fn == "hashfiles" and not site.kind.startswith("step_"):
                        function_errors.append(f"{site.label}: hashFiles() is not available at {site.kind}")
                for root_name, props, _raw_root in contexts:
                    if root_name not in KNOWN_CONTEXTS:
                        context_errors.append(f"{site.label}: unknown context '{root_name}'")
                        continue
                    if root_name not in site.allowed:
                        context_errors.append(
                            f"{site.label}: context '{root_name}' is not available here "
                            f"(allowed: {','.join(sorted(site.allowed))})"
                        )
                        continue
                    if props and props[0] not in ("[]", "*"):
                        expected = STATIC_CONTEXT_PROPS.get(root_name)
                        if expected is not None and props[0] not in expected:
                            prop_errors.append(f"{site.label}: unknown property {root_name}.{props[0]}")
                    if root_name == "env" and props and props[0] not in ("[]", "*"):
                        eff = _effective_env(job, site.step_index, workflow_env) if job is not None else dict(workflow_env)
                        if props[0] not in eff:
                            env_errors.append(
                                f"{site.label}: env.{props[0]} is not defined in the effective env at this site"
                            )
                    elif root_name == "matrix" and props and props[0] not in ("[]", "*"):
                        if job is None or props[0] not in _matrix_keys(job):
                            matrix_errors.append(
                                f"{site.label}: matrix.{props[0]} is not defined in this job's matrix"
                            )
                    elif root_name == "strategy" and props and props[0] in ("job-index", "job-total"):
                        if job is None or not _matrix(job):
                            strategy_errors.append(
                                f"{site.label}: strategy.{props[0]} requires a matrix strategy"
                            )
                    elif root_name == "steps" and props and props[0] not in ("[]", "*"):
                        earlier_ids: set[str] = set()
                        if job is not None and site.step_index is not None:
                            for prev in _job_steps(job)[: site.step_index]:
                                if isinstance(prev.get("id"), str):
                                    earlier_ids.add(prev["id"])
                        if props[0] not in earlier_ids:
                            steps_errors.append(
                                f"{site.label}: steps.{props[0]} does not refer to an earlier step id"
                            )
                    elif root_name == "needs" and props and props[0] not in ("[]", "*"):
                        if job is None or props[0] not in _as_list(job.get("needs")):
                            needs_errors.append(
                                f"{site.label}: needs.{props[0]} is not in jobs.{site.job}.needs"
                            )

    check("expression-syntax-valid", not syntax_errors, f"expressions={len(all_exprs)} errors={syntax_errors[:6]}")
    check("expression-functions-available", not function_errors, f"errors={function_errors[:6]}")
    check("expression-contexts-available", not context_errors, f"errors={context_errors[:8]}")
    check("expression-properties-valid", not prop_errors, f"errors={prop_errors[:8]}")
    check("env-context-defined", not env_errors, f"errors={env_errors[:8]}")
    check("matrix-usage-defined", not matrix_errors, f"errors={matrix_errors[:8]}")
    check("strategy-context-matrix", not strategy_errors, f"errors={strategy_errors[:8]}")
    check("steps-context-ids-defined", not steps_errors, f"errors={steps_errors[:8]}")
    check("needs-context-defined", not needs_errors, f"errors={needs_errors[:8]}")

    # ---- job-level env: runner.temp is illegal; allowed contexts only ----
    job_env_runner_hits: list[tuple[str, int, str]] = []
    job_env_context_errors: list[str] = []
    job_env_type_errors: list[str] = []
    for job_name, job in jobs.items():
        if not isinstance(job, dict):
            continue
        env = job.get("env")
        if env is None:
            continue
        if not isinstance(env, dict):
            job_env_type_errors.append(f"jobs.{job_name}.env must be a mapping")
            continue
        for key, value in env.items():
            if not isinstance(value, str):
                job_env_type_errors.append(f"jobs.{job_name}.env.{key} is not a string: {value!r}")
        for text in _walk_strings(env):
            for expr_text in _expr_matches(text):
                hits = len(re.findall(r"\brunner\s*\.\s*temp\b", expr_text))
                if hits:
                    job_env_runner_hits.append((job_name, hits, expr_text))
                try:
                    contexts, _functions = parse_expression(expr_text)
                except _ExprError:
                    continue
                for root_name, _props, _raw_root in contexts:
                    if root_name not in JOB_ENV:
                        job_env_context_errors.append(
                            f"jobs.{job_name}.env uses context '{root_name}' ({expr_text})"
                        )
    runner_temp_count = sum(hit[1] for hit in job_env_runner_hits)
    check(
        "job-env-runner-temp-zero",
        runner_temp_count == 0,
        f"illegal job-level runner.temp refs={runner_temp_count} "
        f"sites={[f'{name}({count})' for name, count, _ in job_env_runner_hits]}",
    )
    check("job-env-contexts-valid", not job_env_context_errors, f"errors={job_env_context_errors[:8]}")
    check("job-env-values-strings", not job_env_type_errors, f"errors={job_env_type_errors[:5]}")

    offenders: list[str] = []
    for job_name, job in jobs.items():
        env = job.get("env") if isinstance(job, dict) else None
        if isinstance(env, dict):
            for var in RUNTIME_PATH_VARS:
                if var in env:
                    offenders.append(f"jobs.{job_name}.env.{var}")
    check("runtime-path-vars-step-scoped", not offenders, f"job-level runtime path env={offenders}")

    # ---- job dependency graph / matrix / timeout -------------------------
    timeout_bad = [
        job_name
        for job_name, job in jobs.items()
        if not isinstance(job, dict)
        or not isinstance(job.get("timeout-minutes"), int)
        or isinstance(job.get("timeout-minutes"), bool)
        or job["timeout-minutes"] <= 0
    ]
    check("all-jobs-timeout-minutes", not timeout_bad, f"bad={timeout_bad}")

    needs_bad: list[str] = []
    graph: dict[str, list[str]] = {}
    for job_name, job in jobs.items():
        if not isinstance(job, dict):
            continue
        declared = _as_list(job.get("needs"))
        graph[job_name] = [n for n in declared if isinstance(n, str)]
        for target in declared:
            if not isinstance(target, str) or target not in jobs:
                needs_bad.append(f"jobs.{job_name}.needs -> {target!r}")
    check("needs-refs-exist", not needs_bad, f"errors={needs_bad}")
    state: dict[str, int] = {}
    cycles: list[str] = []

    def visit(node: str, stack: list[str]) -> None:
        if state.get(node) == 1:
            cycles.append(" -> ".join(stack + [node]))
            return
        if state.get(node) == 2:
            return
        state[node] = 1
        for nxt in graph.get(node, []):
            if nxt in graph:
                visit(nxt, stack + [node])
        state[node] = 2

    for node in graph:
        visit(node, [])
    check("needs-dag-acyclic", not cycles, f"cycles={cycles[:3]}")

    matrix_shape_errors: list[str] = []
    for job_name, job in jobs.items():
        if not isinstance(job, dict) or "strategy" not in job:
            continue
        strategy = job.get("strategy")
        if not isinstance(strategy, dict):
            matrix_shape_errors.append(f"jobs.{job_name}.strategy must be a mapping")
            continue
        matrix = strategy.get("matrix")
        if not isinstance(matrix, dict):
            matrix_shape_errors.append(f"jobs.{job_name}.strategy.matrix must be a mapping")
            continue
        axis_keys = {k for k in matrix if k not in ("include", "exclude")}
        for key, value in matrix.items():
            if key in ("include", "exclude"):
                if not isinstance(value, list) or not all(isinstance(entry, dict) for entry in value):
                    matrix_shape_errors.append(f"jobs.{job_name}.matrix.{key} must be a list of mappings")
                    continue
                for index, entry in enumerate(value):
                    if not entry:
                        matrix_shape_errors.append(f"jobs.{job_name}.matrix.{key}[{index}] is empty")
                    for entry_key, entry_value in entry.items():
                        if not isinstance(entry_key, str) or not entry_key:
                            matrix_shape_errors.append(f"jobs.{job_name}.matrix.{key}[{index}] has invalid key")
                        if isinstance(entry_value, (dict, list)):
                            matrix_shape_errors.append(
                                f"jobs.{job_name}.matrix.{key}[{index}].{entry_key} must be scalar"
                            )
                        if key == "exclude" and entry_key not in axis_keys:
                            matrix_shape_errors.append(
                                f"jobs.{job_name}.matrix.exclude[{index}] references unknown axis {entry_key!r}"
                            )
            else:
                if not isinstance(value, list) or not value:
                    matrix_shape_errors.append(f"jobs.{job_name}.matrix.{key} must be a non-empty list")
    check("matrix-shape-valid", not matrix_shape_errors, f"errors={matrix_shape_errors[:8]}")

    # ---- artifacts -------------------------------------------------------
    uploads: list[dict] = []
    downloads: list[dict] = []
    for job_name, job in jobs.items():
        if not isinstance(job, dict):
            continue
        for index, step in enumerate(_job_steps(job)):
            uses = str(step.get("uses") or "")
            with_ = step.get("with") if isinstance(step.get("with"), dict) else {}
            if uses.startswith("actions/upload-artifact@"):
                uploads.append(
                    {
                        "job": job_name,
                        "step": index,
                        "name": with_.get("name"),
                        "path": with_.get("path"),
                        "if": step.get("if"),
                        "with": with_,
                    }
                )
            elif uses.startswith("actions/download-artifact@"):
                downloads.append(
                    {
                        "job": job_name,
                        "step": index,
                        "name": with_.get("name"),
                        "path": with_.get("path"),
                        "with": with_,
                    }
                )
    upload_names = [u["name"] for u in uploads if isinstance(u["name"], str)]
    duplicate_names = sorted({name for name in upload_names if upload_names.count(name) > 1})
    check(
        "artifacts-unique-names",
        len(upload_names) == len(uploads) and not duplicate_names,
        f"uploads={len(uploads)} dup={duplicate_names} names={sorted(upload_names)}",
    )
    meta_errors: list[str] = []
    for u in uploads:
        if not isinstance(u["name"], str) or not u["name"].strip():
            meta_errors.append(f"jobs.{u['job']}.steps[{u['step']}] upload missing a static name")
        if not isinstance(u["path"], str) or not u["path"].strip():
            meta_errors.append(f"jobs.{u['job']}.steps[{u['step']}] upload missing path")
        if u["with"].get("if-no-files-found") not in ("warn", "error", "ignore"):
            meta_errors.append(f"jobs.{u['job']}.steps[{u['step']}] invalid if-no-files-found")
        retention = u["with"].get("retention-days")
        if retention is not None and (
            not isinstance(retention, int) or isinstance(retention, bool) or not 1 <= retention <= 90
        ):
            meta_errors.append(f"jobs.{u['job']}.steps[{u['step']}] invalid retention-days={retention!r}")
    for d in downloads:
        if d["path"] is not None and (not isinstance(d["path"], str) or not d["path"].strip()):
            meta_errors.append(f"jobs.{d['job']}.steps[{d['step']}] download path must be a non-empty string")
    check("artifacts-upload-metadata-valid", not meta_errors, f"errors={meta_errors[:8]}")

    upload_by_name = {u["name"]: u for u in uploads if isinstance(u["name"], str)}
    resolve_errors: list[str] = []
    order_errors: list[str] = []
    for d in downloads:
        dname = d["name"]
        if isinstance(dname, str) and dname.strip():
            candidates = [upload_by_name[dname]] if dname in upload_by_name else []
            if not candidates:
                resolve_errors.append(f"jobs.{d['job']}.steps[{d['step']}] downloads unknown artifact {dname!r}")
        else:
            candidates = list(uploads)
        for u in candidates:
            if u["job"] == d["job"]:
                if d["step"] <= u["step"]:
                    order_errors.append(
                        f"jobs.{d['job']}: download step {d['step']} is not after upload step {u['step']} ({u['name']})"
                    )
            else:
                closure = _needs_closure(jobs.get(d["job"]), jobs) if isinstance(jobs.get(d["job"]), dict) else set()
                if u["job"] not in closure:
                    order_errors.append(
                        f"jobs.{d['job']} downloads {u['name']!r} from jobs.{u['job']} without a needs path"
                    )
    check("artifacts-download-resolve", not resolve_errors, f"errors={resolve_errors[:8]}")
    check("artifacts-producer-before-consumer", not order_errors, f"errors={order_errors[:8]}")

    # ---- pinned Go tools flow -------------------------------------------
    tools_job = jobs.get("tools")
    gobin_errors: list[str] = []
    gobin_value = None
    if not isinstance(tools_job, dict):
        gobin_errors.append("jobs.tools is missing")
    else:
        install_steps = [
            (i, step)
            for i, step in enumerate(_job_steps(tools_job))
            if "go install" in str(step.get("run", ""))
        ]
        if not install_steps:
            gobin_errors.append("jobs.tools has no go install step")
        for index, step in install_steps:
            run = str(step.get("run", ""))
            if "$GOBIN" not in run and "${GOBIN" not in run:
                continue
            eff = _effective_env(tools_job, index, workflow_env)
            value = eff.get("GOBIN")
            if not isinstance(value, str) or not value.strip():
                gobin_errors.append(f"jobs.tools.steps[{index}] uses $GOBIN but effective env has no GOBIN")
            elif gobin_value is None:
                gobin_value = value
            elif _normalize_path(gobin_value) != _normalize_path(value):
                gobin_errors.append("GOBIN differs between install steps")
    check("tools-gobin-defined", not gobin_errors, f"errors={gobin_errors} GOBIN={gobin_value!r}")

    gobin_dir = _strip_glob(_normalize_path(gobin_value)) if isinstance(gobin_value, str) else ""
    upload_match_errors: list[str] = []
    go_tools_upload = None
    for u in uploads:
        if u["job"] == "tools" and u["name"] == "go-tools":
            go_tools_upload = u
            upath = _strip_glob(_normalize_path(u["path"])) if isinstance(u["path"], str) else ""
            if not gobin_dir or upath != gobin_dir:
                upload_match_errors.append(f"go-tools upload dir {upath!r} != GOBIN dir {gobin_dir!r}")
    if go_tools_upload is None:
        upload_match_errors.append("no go-tools artifact upload in jobs.tools")
    check("tools-gobin-upload-match", not upload_match_errors, f"GOBIN={gobin_value!r} errors={upload_match_errors}")

    go_tools_downloads = [d for d in downloads if d["name"] == "go-tools"]
    download_errors: list[str] = []
    for d in go_tools_downloads:
        dpath = _normalize_path(d["path"]) if isinstance(d["path"], str) else ""
        if not gobin_dir or dpath != gobin_dir:
            download_errors.append(
                f"jobs.{d['job']}.steps[{d['step']}] download path {dpath!r} != GOBIN dir {gobin_dir!r}"
            )
    if not go_tools_downloads:
        download_errors.append("no go-tools artifact downloads found")
    check("tools-downloads-match-gobin", not download_errors, f"downloads={len(go_tools_downloads)} errors={download_errors}")

    path_export_errors: list[str] = []
    gobin_basename = gobin_dir.rsplit("/", 1)[-1] if gobin_dir else ""
    for d in go_tools_downloads:
        job = jobs.get(d["job"])
        steps = _job_steps(job) if isinstance(job, dict) else []
        export_index = None
        export_run = ""
        for index, step in enumerate(steps):
            run = str(step.get("run", ""))
            if "GITHUB_PATH" in run and "np-tools" in run and ("sqlc" in run or "oapi-codegen" in run):
                export_index = index
                export_run = run
                break
        if export_index is None:
            path_export_errors.append(f"jobs.{d['job']} has no pinned-tool PATH export step")
            continue
        if export_index <= d["step"]:
            path_export_errors.append(
                f"jobs.{d['job']}: PATH export step {export_index} is not after download step {d['step']}"
            )
        if gobin_basename and gobin_basename not in export_run:
            path_export_errors.append(
                f"jobs.{d['job']}: PATH export step does not reference GOBIN basename {gobin_basename!r}"
            )
    check("tools-path-export-steps", not path_export_errors, f"errors={path_export_errors}")

    # ---- verify gate evidence directories -------------------------------
    gate_re = re.compile(r"\bbash\s+scripts/verify\.sh\b")
    gate_jobs: list[str] = []
    gate_errors: list[str] = []
    upload_align_errors: list[str] = []
    for job_name, job in jobs.items():
        if not isinstance(job, dict):
            continue
        steps = _job_steps(job)
        gate_steps = [i for i, step in enumerate(steps) if gate_re.search(str(step.get("run", "")))]
        if not gate_steps:
            continue
        gate_jobs.append(job_name)
        for gate_index in gate_steps:
            eff = _effective_env(job, gate_index, workflow_env)
            value = eff.get("NP_VERIFY_EVIDENCE_DIR")
            if not isinstance(value, str) or not value.strip():
                gate_errors.append(
                    f"jobs.{job_name}.steps[{gate_index}]: NP_VERIFY_EVIDENCE_DIR missing in effective env"
                )
                continue
            normalized = _normalize_path(value)
            if not re.match(r"^\$\{\{\s*(?:runner\.temp|github\.workspace)\s*\}\}/", normalized):
                gate_errors.append(
                    f"jobs.{job_name}.steps[{gate_index}]: NP_VERIFY_EVIDENCE_DIR should be under "
                    f"${{{{ runner.temp }}}} or ${{{{ github.workspace }}}}, got {value!r}"
                )
            matches = []
            for u in uploads:
                if u["job"] != job_name:
                    continue
                resolved = _resolve_env_refs(u["path"], _effective_env(job, u["step"], workflow_env))
                if resolved is None:
                    continue
                if _normalize_path(resolved) == normalized:
                    matches.append(u)
            if len(matches) != 1:
                upload_align_errors.append(
                    f"jobs.{job_name}: expected exactly one evidence upload matching {value!r}, "
                    f"found {len(matches)} (raw paths={[u['path'] for u in uploads if u['job'] == job_name]})"
                )
            else:
                u = matches[0]
                if u["if"] != "always()":
                    upload_align_errors.append(
                        f"jobs.{job_name}: evidence upload step {u['step']} must be if: always(), got {u['if']!r}"
                    )
                if u["step"] <= gate_index:
                    upload_align_errors.append(
                        f"jobs.{job_name}: evidence upload step {u['step']} is not after gate step {gate_index}"
                    )
    check(
        "verify-evidence-dir-defined",
        not gate_errors and set(gate_jobs) == {"verify", "verify-go-compat", "databases"},
        f"gate_jobs={sorted(gate_jobs)} errors={gate_errors}",
    )
    check("verify-evidence-upload-aligned", not upload_align_errors, f"errors={upload_align_errors[:8]}")

    # ---- e2e evidence files ---------------------------------------------
    e2e_jobs = {
        name: job
        for name, job in jobs.items()
        if isinstance(job, dict)
        and isinstance(job.get("env"), dict)
        and "NP_E2E_EXPECT_ENGINE" in job["env"]
    }
    ws_errors: list[str] = []
    for job_name, job in e2e_jobs.items():
        value = job["env"].get("NP_E2E_EVIDENCE_FILE")
        if not isinstance(value, str) or not value.strip():
            ws_errors.append(f"jobs.{job_name}.env.NP_E2E_EVIDENCE_FILE is missing")
            continue
        normalized = _normalize_path(value)
        if not re.fullmatch(r"\$\{\{\s*github\.workspace\s*\}\}/([A-Za-z0-9._/-]+\.json)", normalized):
            ws_errors.append(
                f"jobs.{job_name}.env.NP_E2E_EVIDENCE_FILE must be "
                f"${{{{ github.workspace }}}}/<name>.json (workspace-local), got {value!r}"
            )
    check(
        "e2e-evidence-job-env-workspace",
        len(e2e_jobs) == 3 and not ws_errors,
        f"e2e_jobs={sorted(e2e_jobs)} errors={ws_errors}",
    )

    e2e_flow_errors: list[str] = []
    seen_e2e_paths: dict[str, str] = {}
    if len(e2e_jobs) != 3:
        e2e_flow_errors.append(f"expected 3 e2e jobs with NP_E2E_EXPECT_ENGINE, found {len(e2e_jobs)}")
    for job_name, job in e2e_jobs.items():
        steps = _job_steps(job)
        env = job.get("env") if isinstance(job.get("env"), dict) else {}
        value = env.get("NP_E2E_EVIDENCE_FILE")
        if not isinstance(value, str) or not value.strip():
            e2e_flow_errors.append(f"jobs.{job_name}: NP_E2E_EVIDENCE_FILE missing")
            continue
        normalized = _normalize_path(value)
        if normalized in seen_e2e_paths.values():
            e2e_flow_errors.append(f"jobs.{job_name}: duplicate evidence file path {normalized}")
        seen_e2e_paths[job_name] = normalized
        validation_steps = [
            i for i, step in enumerate(steps) if "process.env.NP_E2E_EVIDENCE_FILE" in str(step.get("run", ""))
        ]
        if not validation_steps:
            e2e_flow_errors.append(f"jobs.{job_name}: no validation step reads process.env.NP_E2E_EVIDENCE_FILE")
        for index in validation_steps:
            if "NP_E2E_EVIDENCE_FILE" not in _effective_env(job, index, workflow_env):
                e2e_flow_errors.append(
                    f"jobs.{job_name}.steps[{index}]: NP_E2E_EVIDENCE_FILE is not effective for the validation step"
                )
        found = False
        for u in uploads:
            if u["job"] != job_name:
                continue
            resolved = _resolve_env_refs(u["path"], _effective_env(job, u["step"], workflow_env))
            if resolved is None:
                e2e_flow_errors.append(
                    f"jobs.{job_name}.steps[{u['step']}]: upload path references an env var not effective "
                    f"at the upload step: {u['path']!r}"
                )
                continue
            if _normalize_path(resolved) == normalized:
                found = True
                if u["if"] != "always()":
                    e2e_flow_errors.append(
                        f"jobs.{job_name}: evidence upload step {u['step']} must be if: always(), got {u['if']!r}"
                    )
                if validation_steps and u["step"] <= min(validation_steps):
                    e2e_flow_errors.append(
                        f"jobs.{job_name}: evidence upload step {u['step']} is not after validation step"
                    )
        if not found:
            e2e_flow_errors.append(f"jobs.{job_name}: no evidence upload path matching {normalized!r}")
    check("e2e-evidence-flow-aligned", not e2e_flow_errors, f"errors={e2e_flow_errors[:8]}")

    # ---- real database fixture env flow ---------------------------------
    db_job = jobs.get("databases")
    db_errors: list[str] = []
    tls_errors: list[str] = []
    if not isinstance(db_job, dict):
        db_errors.append("jobs.databases is missing")
    else:
        steps = _job_steps(db_job)
        db_prov: list[int] = []
        tls_prov: list[int] = []
        db_gate: list[int] = []
        cleanups: list[int] = []
        for index, step in enumerate(steps):
            run = str(step.get("run", ""))
            if "scripts/verify-db-fixture.sh" in run:
                db_prov.append(index)
            if "scripts/test-db-tls.sh" in run:
                tls_prov.append(index)
            if gate_re.search(run):
                db_gate.append(index)
            if step.get("if") in ("always()", "${{ always() }}") and "NP_CI_TLS_ROOT" in run and "python3 -B scripts/lifecycle.py ci-finish" in run:
                cleanups.append(index)
        if len(db_prov) != 1:
            db_errors.append(f"expected exactly one verify-db-fixture step, found {db_prov}")
        for index in db_prov:
            run = str(steps[index].get("run", ""))
            eff = _effective_env(db_job, index, workflow_env)
            if '--env-out "$NP_CI_DB_ENV"' not in run:
                db_errors.append(f"jobs.databases.steps[{index}] does not pass --env-out \"$NP_CI_DB_ENV\"")
            if not isinstance(eff.get("NP_CI_DB_ENV"), str) or not eff["NP_CI_DB_ENV"].strip():
                db_errors.append(f"jobs.databases.steps[{index}]: NP_CI_DB_ENV missing from effective env")
            if "NP_CI_DB_PREFIX" not in eff:
                db_errors.append(f"jobs.databases.steps[{index}]: NP_CI_DB_PREFIX missing from effective env")
        if len(tls_prov) != 1:
            db_errors.append(f"expected exactly one test-db-tls step, found {tls_prov}")
        tls_log_root = None
        for index in tls_prov:
            run = str(steps[index].get("run", ""))
            eff = _effective_env(db_job, index, workflow_env)
            if '--env-out "$NP_CI_TLS_ENV"' not in run:
                db_errors.append(f"jobs.databases.steps[{index}] does not pass --env-out \"$NP_CI_TLS_ENV\"")
            if not isinstance(eff.get("NP_CI_TLS_ENV"), str) or not eff["NP_CI_TLS_ENV"].strip():
                db_errors.append(f"jobs.databases.steps[{index}]: NP_CI_TLS_ENV missing from effective env")
            log_root = eff.get("NP_DB_TLS_LOG_DIR")
            if not isinstance(log_root, str) or not log_root.strip():
                tls_errors.append(
                    f"jobs.databases.steps[{index}]: NP_DB_TLS_LOG_DIR missing from effective env "
                    "(test-db-tls.sh would fall back to /tmp/np2-dbconn, outside the cleanup root)"
                )
            else:
                tls_log_root = _normalize_path(log_root)
            for var in ("NP_MYSQL_BASE", "NP_PG_BASE"):
                if not isinstance(eff.get(var), str) or not eff[var].strip():
                    db_errors.append(f"jobs.databases.steps[{index}]: {var} missing from effective env")
        if len(db_gate) != 1:
            db_errors.append(f"expected exactly one real-database verify.sh gate step, found {db_gate}")
        for index in db_gate:
            run = str(steps[index].get("run", ""))
            eff = _effective_env(db_job, index, workflow_env)
            for var in ("NP_CI_DB_ENV", "NP_CI_TLS_ENV", "NP_VERIFY_EVIDENCE_DIR"):
                if not isinstance(eff.get(var), str) or not eff[var].strip():
                    db_errors.append(f"jobs.databases.steps[{index}]: {var} missing from effective env")
            if 'source "$NP_CI_DB_ENV"' not in run:
                db_errors.append(f"jobs.databases.steps[{index}] does not source \"$NP_CI_DB_ENV\"")
            if 'source "$NP_CI_TLS_ENV"' not in run:
                db_errors.append(f"jobs.databases.steps[{index}] does not source \"$NP_CI_TLS_ENV\"")
            for var, prov in (("NP_CI_DB_ENV", db_prov), ("NP_CI_TLS_ENV", tls_prov)):
                if prov:
                    prov_val = _effective_env(db_job, prov[0], workflow_env).get(var)
                    gate_val = eff.get(var)
                    if isinstance(prov_val, str) and isinstance(gate_val, str) and _normalize_path(prov_val) != _normalize_path(gate_val):
                        db_errors.append(
                            f"jobs.databases: {var} gate value {gate_val!r} != provision value {prov_val!r}"
                        )
        if len(cleanups) != 1:
            db_errors.append(f"expected exactly one cleanup step, found {cleanups}")
        cleanup_root = None
        for index in cleanups:
            run = str(steps[index].get("run", ""))
            eff = _effective_env(db_job, index, workflow_env)
            for var in ("NP_CI_TLS_ROOT", "NP_CI_DB_ENV", "NP_CI_TLS_ENV"):
                if not isinstance(eff.get(var), str) or not eff[var].strip():
                    db_errors.append(f"jobs.databases.steps[{index}]: {var} missing from effective env")
            for name, expected in (("NP_CI_DB_ENV", "np-ci-db.env"), ("NP_CI_TLS_ENV", "np-ci-tls.env")):
                if eff.get(name) != "${{ env.NP_RUN_WORK }}/" + expected or f'test "${name}" = "$NP_RUN_WORK/{expected}"' not in run:
                    db_errors.append(f"jobs.databases.steps[{index}] unguarded cleanup path {name}")
            if eff.get("NP_CI_TLS_ROOT") != "${{ env.NP_RUN_EVIDENCE }}/np-ci-db-tls":
                tls_errors.append("TLS evidence must be outside disposable work")
            root_val = eff.get("NP_CI_TLS_ROOT")
            cleanup_root = _normalize_path(root_val) if isinstance(root_val, str) else None
            for var, prov in (("NP_CI_DB_ENV", db_prov), ("NP_CI_TLS_ENV", tls_prov)):
                if prov:
                    prov_val = _effective_env(db_job, prov[0], workflow_env).get(var)
                    cleanup_val = eff.get(var)
                    if isinstance(prov_val, str) and isinstance(cleanup_val, str) and _normalize_path(prov_val) != _normalize_path(cleanup_val):
                        db_errors.append(
                            f"jobs.databases: {var} cleanup value {cleanup_val!r} != provision value {prov_val!r}"
                        )
        if tls_log_root is None or cleanup_root is None or tls_log_root != cleanup_root:
            tls_errors.append(
                f"test-db-tls.sh NP_DB_TLS_LOG_DIR ({tls_log_root!r}) != cleanup NP_CI_TLS_ROOT ({cleanup_root!r})"
            )
    check("databases-fixture-env-flow", not db_errors, f"errors={db_errors[:8]}")
    check("databases-tls-log-root-cleanup-aligned", not tls_errors, f"errors={tls_errors[:8]}")

    # ---- generic shell references to critical env vars -------------------
    critical_errors: list[str] = []
    for job_name, job in jobs.items():
        if not isinstance(job, dict):
            continue
        for index, step in enumerate(_job_steps(job)):
            run = str(step.get("run", ""))
            if not run:
                continue
            refs = set(re.findall(r"\$\{?([A-Za-z_][A-Za-z0-9_]*)", run)) & set(CRITICAL_ENV_VARS)
            if not refs:
                continue
            eff = _effective_env(job, index, workflow_env)
            for var in sorted(refs):
                if var in eff:
                    continue
                if re.search(rf"(?:^|\n)\s*(?:export\s+)?{re.escape(var)}=", run):
                    continue
                critical_errors.append(
                    f"jobs.{job_name}.steps[{index}]: run references ${var} but it is not in scope "
                    "and not assigned in the step"
                )
    check("critical-env-shell-references", not critical_errors, f"errors={critical_errors[:8]}")

    # ---- self-enforcing audit step --------------------------------------
    audit_runs = [
        str(step.get("run", ""))
        for job in jobs.values()
        if isinstance(job, dict)
        for step in _job_steps(job)
        if "deploy/test_ci_workflow.py --audit" in str(step.get("run", ""))
    ]
    check(
        "ci-runs-workflow-audit",
        bool(audit_runs) and all("python3 -B deploy/test_ci_workflow.py --audit" in run for run in audit_runs),
        f"audit_steps={len(audit_runs)}",
    )

    # Keep raw available for future checks/debug without unused warning.
    _ = raw
    _ = root
