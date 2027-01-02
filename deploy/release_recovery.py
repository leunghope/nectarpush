"""对调用方提供的完整发行快照作纯判断。

输入契约：
  target 包含 tag、commit、manifest_digest、platforms、promote_latest 和
  release。release 包含 tag_name、commit、draft、prerelease、body_digest。
  tag 是已解引用的目标 Git 标签，包含 name、object_type、canonical_sha。
  images 是 complete、total_count、items 集合，恰好包含版本、次版本和
  latest 三项。每项含 name、exists，存在时还含 manifest_digest、platforms。
  releases 是同样的完整集合，每项使用 target.release 的字段。
  platforms 是恰好含 linux/amd64 和 linux/arm64 的 digest 映射。
  snapshot_complete 和 exclusive_write 均须为 true。调用方须确保快照
  可信、完整、已验证且独占保护持续至后续操作；布尔值不能证明这些事实。
  历史 Release 的版本须为可解析的 SemVer，允许省略 v 和包含构建元数据。
  草稿和预发行同样参与版本比较，较高版本均停止；同版本的不同名称
  也视为冲突。同版本预发行低于正式版本。目标为草稿或预发行时不可提升 latest。

返回 decision 为 not_started、continue 或 stop，以及原因和待处理项目。
此模块不采集或认证数据，判断结果本身也不授予发行或覆盖权限。
"""

import re

if __package__:
    from .release_gate import HISTORY_VERSION
else:
    from release_gate import HISTORY_VERSION


VERSION = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)", re.ASCII)
COMMIT = re.compile(r"[0-9a-f]{40}", re.ASCII)
DIGEST = re.compile(r"sha256:[0-9a-f]{64}", re.ASCII)
PLATFORMS = {"linux/amd64", "linux/arm64"}
RELEASE_FIELDS = {"tag_name", "commit", "draft", "prerelease", "body_digest"}


def _matches(pattern, value):
    return isinstance(value, str) and pattern.fullmatch(value) is not None


def _platforms(value):
    return (isinstance(value, dict) and set(value) == PLATFORMS
            and all(_matches(DIGEST, digest) for digest in value.values())
            and len(set(value.values())) == 2)


def _release(value):
    return (isinstance(value, dict) and set(value) == RELEASE_FIELDS
            and isinstance(value["tag_name"], str) and bool(value["tag_name"])
            and _matches(COMMIT, value["commit"])
            and type(value["draft"]) is bool and type(value["prerelease"]) is bool
            and _matches(DIGEST, value["body_digest"]))


def _items(value):
    if not isinstance(value, dict) or set(value) != {"complete", "total_count", "items"}:
        return None
    items = value["items"]
    if (value["complete"] is not True or not isinstance(items, list)
            or type(value["total_count"]) is not int or value["total_count"] != len(items)):
        return None
    return items


def evaluate(snapshot):
    """只比较结构化快照，异常、缺失、冲突和不确定状态均停止。"""
    def stop(reason):
        return {"decision": "stop", "reason": reason, "pending": []}

    if not isinstance(snapshot, dict):
        return stop("invalid_snapshot")
    if snapshot.get("snapshot_complete") is not True or snapshot.get("exclusive_write") is not True:
        return stop("uncertain_snapshot")
    target = snapshot.get("target")
    if not isinstance(target, dict):
        return stop("invalid_target")
    tag = target.get("tag")
    match = VERSION.fullmatch(tag) if isinstance(tag, str) else None
    commit = target.get("commit")
    manifest = target.get("manifest_digest")
    platforms = target.get("platforms")
    expected_release = target.get("release")
    promote_latest = target.get("promote_latest")
    if (match is None or not _matches(COMMIT, commit) or not _matches(DIGEST, manifest)
            or not _platforms(platforms) or type(promote_latest) is not bool
            or not _release(expected_release) or expected_release["tag_name"] != tag
            or expected_release["commit"] != commit):
        return stop("invalid_target")
    if promote_latest and (expected_release["draft"] or expected_release["prerelease"]):
        return stop("invalid_target")

    resolved = snapshot.get("tag")
    if (not isinstance(resolved, dict) or resolved.get("name") != tag
            or resolved.get("object_type") != "commit"
            or resolved.get("canonical_sha") != commit):
        return stop("target_tag_mismatch")

    images = _items(snapshot.get("images"))
    releases = _items(snapshot.get("releases"))
    if images is None or releases is None:
        return stop("incomplete_inventory")
    version_name = tag[1:]
    minor_name = ".".join(match.groups()[:2])
    names = {version_name, minor_name, "latest"}
    found = {}
    for image in images:
        if not isinstance(image, dict):
            return stop("invalid_images")
        name = image.get("name")
        exists = image.get("exists")
        if not isinstance(name, str) or name not in names or name in found or type(exists) is not bool:
            return stop("invalid_images")
        fields = {"name", "exists", "manifest_digest", "platforms"} if exists else {"name", "exists"}
        if set(image) != fields:
            return stop("invalid_images")
        if exists:
            if not _matches(DIGEST, image["manifest_digest"]) or not _platforms(image["platforms"]):
                return stop("invalid_images")
            if image["manifest_digest"] != manifest or image["platforms"] != platforms:
                return stop("image_conflict:" + name)
        found[name] = exists
    if set(found) != names:
        return stop("incomplete_inventory")

    seen = set()
    release_found = False
    target_version = tuple((len(part), part) for part in match.groups())
    for release in releases:
        if not _release(release) or release["tag_name"] in seen:
            return stop("invalid_releases")
        seen.add(release["tag_name"])
        if release["tag_name"] == tag:
            if release != expected_release:
                return stop("release_conflict")
            release_found = True
            continue
        history_match = HISTORY_VERSION.fullmatch(release["tag_name"])
        if history_match is None:
            return stop("unknown_release_version")
        history_version = tuple((len(part), part) for part in history_match.groups()[:3])
        if history_version > target_version:
            return stop("latest_rollback")
        if history_version == target_version and history_match.group(4) is None:
            return stop("version_conflict")

    required = [version_name, minor_name]
    if promote_latest:
        required.append("latest")
    pending = [name for name in required if not found[name]]
    if not release_found:
        pending.append("release")
    any_existing = any(found.values()) or release_found
    return {"decision": "continue" if any_existing else "not_started",
            "reason": "matching_state" if any_existing else "no_publication",
            "pending": pending}
