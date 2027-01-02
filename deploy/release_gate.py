#!/usr/bin/env python3
"""基于可信 CI 采集器提供的快照判断发布资格。

本模块不验证采集器身份或快照真实性，离线 JSON 和判断结果均不是发行凭证。
调用方必须通过可信 CI 采集器获取完整分页和镜像仓库状态，并确保采集与
发布之间的并发变化得到控制。run 和每个 job 均须提供正整数 run_attempt。
tags 中目标项须提供解引用到 commit 的 canonical_sha 和 object_type，
轻量和 annotated tag 均由采集器解析。releases 包含 draft、prerelease。
image 包含布尔值 version_tag_exists、latest_exists，latest 存在时
latest_version 是采集器确认的实际版本，接受带或不带 v 的 SemVer。
latest 不存在时 latest_version 必须为 null。历史草稿和预发行均参与
版本前进检查，同版本 release 无论状态均拒绝。高版本预发行也阻止回退。
以数字或 v 加数字开头但无法解析为 SemVer 的历史名称视为不明并拒绝。
命令行用 --input 指定文件。
"""

import json
import re
import sys


REQUIRED_JOBS = frozenset({
    "Pinned Go tools (sqlc/oapi-codegen/golangci-lint)",
    "Unified verification (default, clean rebuilds + SQLite E2E)",
    "Go compatibility gate (--go)",
    "Go compatibility gate (--go-only)",
    "Explicit matrix, parity, restore/docs and publish static checks",
    "Real browser E2E (SQLite, fresh build)",
    "Real browser E2E (MySQL 8.4.2, fresh build, fresh DB)",
    "Real browser E2E (PostgreSQL 17.12, fresh build, fresh DB)",
    "Real MySQL/PostgreSQL/TLS matrix (fresh databases, unified verify.sh)",
    "Docker Compose contract checks",
    "Go image (amd64, non-root, volume)",
    "Go image (arm64, non-root, volume)",
})
VERSION = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)", re.ASCII)
HISTORY_VERSION = re.compile(
    r"v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)"
    r"(?:-((?:0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*)"
    r"(?:\.(?:0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*))*))?"
    r"(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?", re.ASCII)
SHA = re.compile(r"[0-9a-fA-F]{40}", re.ASCII)


def _version(value):
    if not isinstance(value, str):
        return None
    match = VERSION.fullmatch(value)
    if match is None:
        return None
    # 长度和字典序可比较任意长度的无前导零数字，避免整数转换上限。
    return tuple((len(part), part) for part in match.groups())


def _collection(value, key):
    if not isinstance(value, dict) or value.get("complete") is not True:
        return None
    items = value.get(key)
    count = value.get("total_count")
    if not isinstance(items, list) or type(count) is not int or count != len(items):
        return None
    return items


def _history_version(value):
    if not isinstance(value, str):
        return None
    match = HISTORY_VERSION.fullmatch(value)
    if match is None:
        return None
    return tuple((len(part), part) for part in match.groups()[:3])


def evaluate(data):
    """返回仅包含资格和原因代码的结果，不读取外部状态。"""
    return _evaluate(data, before_tag=False)


def check_candidate(data):
    """只读准备检查要求标签尚不存在，结果不授予发布资格。"""
    result = _evaluate(data, before_tag=True)
    return {"ready_for_tag": result["eligible"],
            "reason": "ready_for_tag" if result["eligible"] else result["reason"]}


def _evaluate(data, *, before_tag):
    def reject(reason):
        return {"eligible": False, "reason": reason}

    if not isinstance(data, dict):
        return reject("invalid_input")
    tag = data.get("tag")
    version = _version(tag)
    if version is None or data.get("package_version") != tag[1:]:
        return reject("invalid_version")
    sha = data.get("sha")
    if not isinstance(sha, str) or SHA.fullmatch(sha) is None:
        return reject("invalid_sha")

    run = data.get("run")
    if not isinstance(run, dict):
        return reject("invalid_run")
    run_id = run.get("id")
    attempt = run.get("run_attempt")
    if (type(run_id) is not int or run_id <= 0
            or type(attempt) is not int or attempt <= 0
            or run.get("path") != ".github/workflows/ci.yml"
            or run.get("event") != "push"
            or run.get("head_sha") != sha
            or run.get("status") != "completed"
            or run.get("conclusion") != "success"):
        return reject("invalid_run")

    jobs = _collection(data.get("jobs"), "jobs")
    if jobs is None:
        return reject("invalid_jobs")
    names = set()
    for job in jobs:
        if not isinstance(job, dict):
            return reject("invalid_jobs")
        name = job.get("name")
        if (not isinstance(name, str) or not name or name in names
                or type(job.get("run_id")) is not int or job["run_id"] != run_id
                or type(job.get("run_attempt")) is not int
                or job["run_attempt"] != attempt
                or job.get("status") != "completed"
                or job.get("conclusion") != "success"):
            return reject("invalid_jobs")
        names.add(name)
    if not REQUIRED_JOBS <= names:
        return reject("invalid_jobs")

    tags = _collection(data.get("tags"), "items")
    releases = _collection(data.get("releases"), "items")
    if tags is None or releases is None:
        return reject("invalid_inventory")
    target_found = False
    for entries, field in ((tags, "name"), (releases, "tag_name")):
        seen = set()
        for entry in entries:
            if not isinstance(entry, dict):
                return reject("invalid_inventory")
            name = entry.get(field)
            if not isinstance(name, str) or not name or name in seen:
                return reject("invalid_inventory")
            seen.add(name)
            if field == "tag_name" and (type(entry.get("draft")) is not bool
                                         or type(entry.get("prerelease")) is not bool):
                return reject("invalid_inventory")
            if name == tag:
                if field == "tag_name" or before_tag:
                    return reject("version_conflict")
                if entry.get("object_type") != "commit" or entry.get("canonical_sha") != sha:
                    return reject("invalid_target_tag")
                target_found = True
            existing = _history_version(name)
            if existing is None and re.match(r"v?[0-9]", name, re.ASCII):
                return reject("invalid_inventory")
            if existing is not None and existing > version:
                return reject("latest_rollback")
            history = HISTORY_VERSION.fullmatch(name)
            if (field == "tag_name" and existing == version and name != tag
                    and history is not None and history.group(4) is None):
                return reject("version_conflict")
    if not before_tag and not target_found:
        return reject("invalid_target_tag")

    image = data.get("image")
    if (not isinstance(image, dict)
            or type(image.get("version_tag_exists")) is not bool
            or type(image.get("latest_exists")) is not bool
            or "latest_version" not in image):
        return reject("invalid_image")
    if image["version_tag_exists"]:
        return reject("image_version_conflict")
    latest = image["latest_version"]
    if image["latest_exists"]:
        latest_version = _history_version(latest)
        if latest_version is None:
            return reject("invalid_image")
        if latest_version > version:
            return reject("latest_rollback")
    elif latest is not None:
        return reject("invalid_image")
    return {"eligible": True, "reason": "eligible"}


def _unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate JSON key")
        result[key] = value
    return result


def _reject_constant(_value):
    raise ValueError("invalid JSON constant")


def main(argv):
    if len(argv) != 2 or argv[0] != "--input":
        result = {"eligible": False, "reason": "invalid_input"}
    else:
        try:
            with open(argv[1], encoding="utf-8") as source:
                data = json.load(source, object_pairs_hook=_unique_object,
                                 parse_constant=_reject_constant)
            result = evaluate(data)
        except (OSError, UnicodeError, ValueError, RecursionError):
            result = {"eligible": False, "reason": "invalid_input"}
    print(json.dumps(result, ensure_ascii=True, separators=(",", ":")))
    return 0 if result["eligible"] else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
