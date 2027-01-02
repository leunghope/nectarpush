#!/usr/bin/env python3
"""从 GitHub 只读采集发布门禁输入，任何无法确认的状态均拒绝。"""

import json
import os
import re
import subprocess
import sys
from urllib import error, parse, request

import release_gate

API = "https://api.github.com"
PAGE_SIZE = 100
MAX_PAGES = 100
MAX_TAG_DEPTH = 32
ALLOWANCES_QUERY = """
query BranchAllowances($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    nameWithOwner isInOrganization owner { __typename }
    defaultBranchRef {
      name target { oid }
      branchProtectionRule {
        pattern
        bypassPullRequestAllowances(first: 1) {
          totalCount nodes { id } pageInfo { hasNextPage }
        }
      }
    }
  }
}
"""


class CollectionError(Exception):
    pass


class NoRedirect(request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        raise CollectionError("api_error")


class GitHub:
    def __init__(self, token, opener=None, *, protection_token=None):
        if not token or any("\n" in value or "\r" in value for value in (token, protection_token or "")):
            raise CollectionError("invalid_context")
        self.token = token
        self.protection_token = protection_token
        self.opener = opener or request.build_opener(NoRedirect())

    def get(self, path, params=None):
        url = API + path
        if params:
            url += "?" + parse.urlencode(params)
        # Keep the dedicated credential out of all unrelated REST requests.
        token = self.token
        if self.protection_token and re.fullmatch(r"/repos/[^/]+/[^/]+/branches/[^/]+/protection", path):
            token = self.protection_token
        req = request.Request(url, headers={
            "Authorization": "Bearer " + token,
            "Accept": "application/vnd.github+json",
            "X-GitHub-Api-Version": "2022-11-28",
        })
        return self._request(req)

    def branch_allowances(self, owner, name):
        payload = {"query": ALLOWANCES_QUERY, "variables": {"owner": owner, "name": name}}
        req = request.Request(API + "/graphql", data=json.dumps(payload).encode(), headers={
            "Authorization": "Bearer " + (self.protection_token or self.token),
            "Content-Type": "application/json",
        })
        data, _ = self._request(req)
        if not isinstance(data, dict) or "errors" in data or not isinstance(data.get("data"), dict):
            raise CollectionError("api_error")
        return data["data"].get("repository")

    def _request(self, req):
        try:
            with self.opener.open(req, timeout=30) as response:
                if response.status != 200:
                    raise CollectionError("api_error")
                data = json.load(response, object_pairs_hook=release_gate._unique_object,
                                 parse_constant=release_gate._reject_constant)
                return data, response.headers.get("Link")
        except (error.URLError, OSError, ValueError, UnicodeError, RecursionError):
            raise CollectionError("api_error") from None

    def pages(self, path, params=None, key=None):
        base = dict(params or {})
        if "page" in base or "per_page" in base:
            raise CollectionError("pagination_error")
        items = []
        expected_count = None
        probing_end = False
        for page in range(1, MAX_PAGES + 2):
            if page > MAX_PAGES and not probing_end:
                raise CollectionError("pagination_error")
            query = {**base, "per_page": PAGE_SIZE, "page": page}
            data, link = self.get(path, query)
            if key is not None:
                if not isinstance(data, dict) or type(data.get("total_count")) is not int:
                    raise CollectionError("pagination_error")
                count = data["total_count"]
                if count < 0 or (expected_count is not None and count != expected_count):
                    raise CollectionError("pagination_error")
                expected_count = count
                data = data.get(key)
            if not isinstance(data, list) or len(data) > PAGE_SIZE:
                raise CollectionError("pagination_error")
            if probing_end and data:
                raise CollectionError("pagination_error")
            items.extend(data)
            next_url = None
            if link:
                for part in link.split(","):
                    match = re.fullmatch(r'\s*<([^<>]+)>;\s*rel="(next|prev|first|last)"\s*', part)
                    if not match:
                        raise CollectionError("pagination_error")
                    if match.group(2) == "next":
                        if next_url is not None:
                            raise CollectionError("pagination_error")
                        next_url = match.group(1)
            if probing_end and next_url is not None:
                raise CollectionError("pagination_error")
            if next_url is None:
                if expected_count is not None and len(items) > expected_count:
                    raise CollectionError("pagination_error")
                if expected_count is not None and len(items) == expected_count:
                    return items
                if len(data) < PAGE_SIZE:
                    if expected_count is not None:
                        raise CollectionError("pagination_error")
                    return items
                probing_end = True
                continue
            parsed = parse.urlsplit(next_url)
            expected = {**base, "per_page": PAGE_SIZE, "page": page + 1}
            try:
                next_query = parse.parse_qs(parsed.query, strict_parsing=True)
            except ValueError:
                raise CollectionError("pagination_error") from None
            if (parsed.scheme != "https" or parsed.netloc != "api.github.com"
                    or parsed.path != path or parsed.fragment
                    or next_query != {k: [str(v)] for k, v in expected.items()}
                    or len(data) != PAGE_SIZE):
                raise CollectionError("pagination_error")
        raise CollectionError("pagination_error")


def resolve_tag(client, repo_path, tag):
    ref, _ = client.get(repo_path + "/git/ref/tags/" + parse.quote(tag, safe=""))
    if not isinstance(ref, dict) or ref.get("ref") != "refs/tags/" + tag:
        raise CollectionError("invalid_target_tag")
    obj = ref.get("object")
    seen = set()
    for _ in range(MAX_TAG_DEPTH + 1):
        if not isinstance(obj, dict):
            raise CollectionError("invalid_target_tag")
        kind, sha = obj.get("type"), obj.get("sha")
        if not isinstance(sha, str) or not release_gate.SHA.fullmatch(sha):
            raise CollectionError("invalid_target_tag")
        if kind == "commit":
            return sha
        if kind != "tag" or sha in seen or len(seen) >= MAX_TAG_DEPTH:
            raise CollectionError("invalid_target_tag")
        seen.add(sha)
        annotated, _ = client.get(repo_path + "/git/tags/" + sha)
        if not isinstance(annotated, dict) or annotated.get("sha") != sha:
            raise CollectionError("invalid_target_tag")
        obj = annotated.get("object")
    raise CollectionError("invalid_target_tag")


def verify_personal_allowances(client, repository, repo, branch_name, sha):
    # Personal repositories can omit the entire REST field. Require positive
    # evidence of an empty connection on this exact branch and revision.
    owner, name = repo.split("/")
    info = repository.get("owner")
    if not isinstance(info, dict) or info.get("type") != "User" or info.get("login") != owner:
        raise CollectionError("invalid_default_branch")
    result = client.branch_allowances(owner, name)
    try:
        ref = result["defaultBranchRef"]
        rule = ref["branchProtectionRule"]
        actors = rule["bypassPullRequestAllowances"]
        if (result["nameWithOwner"] == repo and result["isInOrganization"] is False
                and result["owner"]["__typename"] == "User" and ref["name"] == branch_name
                and ref["target"]["oid"] == sha and rule["pattern"] == branch_name
                and type(actors["totalCount"]) is int and actors["totalCount"] == 0
                and actors["nodes"] == [] and actors["pageInfo"]["hasNextPage"] is False):
            return
    except (KeyError, TypeError):
        pass
    raise CollectionError("invalid_default_branch")


def protected_default_branch(client, repo_path, repo, sha, expected_branch=None):
    repository, _ = client.get(repo_path)
    if (not isinstance(repository, dict) or repository.get("full_name") != repo
            or not isinstance(repository.get("permissions"), dict)
            or repository["permissions"].get("pull") is not True):
        raise CollectionError("invalid_inventory")
    branch_name = repository.get("default_branch")
    if (not isinstance(branch_name, str) or not branch_name
            or (expected_branch is not None and branch_name != expected_branch)):
        raise CollectionError("invalid_default_branch")
    branch, _ = client.get(repo_path + "/branches/" + parse.quote(branch_name, safe=""))
    if (not isinstance(branch, dict) or branch.get("name") != branch_name
            or branch.get("protected") is not True
            or not isinstance(branch.get("commit"), dict)
            or branch["commit"].get("sha") != sha):
        raise CollectionError("invalid_default_branch")
    protection, _ = client.get(repo_path + "/branches/" + parse.quote(branch_name, safe="") + "/protection")
    if not isinstance(protection, dict):
        raise CollectionError("invalid_default_branch")
    checks = protection.get("required_status_checks")
    reviews = protection.get("required_pull_request_reviews")
    if not isinstance(checks, dict) or not isinstance(reviews, dict):
        raise CollectionError("invalid_default_branch")
    contexts = checks.get("contexts")
    if (not isinstance(contexts, list)
            or any(not isinstance(context, str) or not context.strip() for context in contexts)
            or not release_gate.REQUIRED_JOBS.issubset(contexts)
            or type(reviews.get("required_approving_review_count")) is not int
            or reviews["required_approving_review_count"] < 1
            or reviews.get("dismiss_stale_reviews") is not True):
        raise CollectionError("invalid_default_branch")
    bypass = reviews.get("bypass_pull_request_allowances")
    if "bypass_pull_request_allowances" not in reviews:
        verify_personal_allowances(client, repository, repo, branch_name, sha)
    elif (not isinstance(bypass, dict)
          or any(bypass.get(kind) != [] for kind in ("users", "teams", "apps"))):
        raise CollectionError("invalid_default_branch")
    for name, enabled in (("enforce_admins", True), ("allow_force_pushes", False),
                          ("allow_deletions", False)):
        setting = protection.get(name)
        if not isinstance(setting, dict) or setting.get("enabled") is not enabled:
            raise CollectionError("invalid_default_branch")
    return branch_name


def image_state(client, owner, name, tag):
    owner_info, _ = client.get("/users/" + parse.quote(owner, safe=""))
    if not isinstance(owner_info, dict) or owner_info.get("login") != owner:
        raise CollectionError("invalid_image")
    owner_type = owner_info.get("type")
    if owner_type not in ("User", "Organization"):
        raise CollectionError("invalid_image")
    scope = "users" if owner_type == "User" else "orgs"
    path = ("/" + scope + "/" + parse.quote(owner, safe="")
            + "/packages/container/" + parse.quote(name, safe="") + "/versions")
    versions = client.pages(path, {"state": "active"})
    found = {}
    ids = set()
    for version in versions:
        if not isinstance(version, dict) or type(version.get("id")) is not int or version["id"] in ids:
            raise CollectionError("invalid_image")
        ids.add(version["id"])
        metadata = version.get("metadata")
        if not isinstance(metadata, dict) or metadata.get("package_type") != "container":
            raise CollectionError("invalid_image")
        container = metadata.get("container")
        tags = container.get("tags") if isinstance(container, dict) else None
        if not isinstance(tags, list) or any(not isinstance(item, str) or not item for item in tags):
            raise CollectionError("invalid_image")
        for item in tags:
            if item in found:
                raise CollectionError("invalid_image")
            found[item] = version["id"]
    latest = found.get("latest")
    latest_version = None
    if latest is not None:
        candidates = [name for name, identifier in found.items()
                      if identifier == latest and release_gate._history_version(name) is not None]
        if len(candidates) != 1:
            raise CollectionError("invalid_image")
        latest_version = candidates[0]
    return {"version_tag_exists": tag[1:] in found, "latest_exists": latest is not None,
            "latest_version": latest_version}


def collect(client, environment, event, checkout_sha, package):
    repo = environment.get("GITHUB_REPOSITORY")
    sha = environment.get("GITHUB_SHA")
    ref = environment.get("GITHUB_REF")
    if (not isinstance(repo, str) or not re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", repo)
            or not isinstance(sha, str) or not release_gate.SHA.fullmatch(sha)
            or not isinstance(ref, str) or not ref.startswith("refs/tags/")
            or environment.get("GITHUB_EVENT_NAME") != "workflow_dispatch" or checkout_sha != sha
            or not isinstance(event, dict) or event.get("ref") != ref
            or ("after" in event and event["after"] != sha)
            or ("deleted" in event and event["deleted"] is not False)
            or not isinstance(event.get("inputs"), dict)
            or event["inputs"].get("action") != "publish-image"
            or not isinstance(event.get("repository"), dict)
            or event["repository"].get("full_name") != repo):
        raise CollectionError("invalid_context")
    tag = ref[len("refs/tags/"):]
    if release_gate._version(tag) is None or not isinstance(package, dict) or package.get("version") != tag[1:]:
        raise CollectionError("invalid_version")
    owner, name = repo.split("/")
    repo_path = "/repos/" + parse.quote(owner, safe="") + "/" + parse.quote(name, safe="")
    branch_name = protected_default_branch(client, repo_path, repo, sha)
    if resolve_tag(client, repo_path, tag) != sha:
        raise CollectionError("invalid_target_tag")
    runs = client.pages(repo_path + "/actions/workflows/ci.yml/runs",
                        {"event": "push", "head_sha": sha}, "workflow_runs")
    for run in runs:
        if (not isinstance(run, dict) or type(run.get("id")) is not int or run["id"] <= 0
                or type(run.get("run_attempt")) is not int or run["run_attempt"] <= 0
                or run.get("head_sha") != sha or run.get("event") != "push"
                or run.get("path") != ".github/workflows/ci.yml"
                or not isinstance(run.get("created_at"), str)
                or not re.fullmatch(r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z", run["created_at"])):
            raise CollectionError("invalid_run")
    if not runs or len({run["id"] for run in runs}) != len(runs):
        raise CollectionError("invalid_run")
    newest = max(item["created_at"] for item in runs)
    newest_runs = [item for item in runs if item["created_at"] == newest]
    if len(newest_runs) != 1:
        raise CollectionError("invalid_run")
    run = newest_runs[0]
    run_id, attempt = run["id"], run["run_attempt"]
    jobs = client.pages(repo_path + f"/actions/runs/{run_id}/attempts/{attempt}/jobs", key="jobs")
    for job in jobs:
        if (not isinstance(job, dict) or job.get("run_id") != run_id
                or type(job.get("run_id")) is not int
                or ("run_attempt" in job and (type(job["run_attempt"]) is not int
                                              or job["run_attempt"] != attempt))):
            raise CollectionError("invalid_jobs")
        job["run_attempt"] = attempt
    tags = client.pages(repo_path + "/tags")
    releases = client.pages(repo_path + "/releases")
    for item in tags:
        if not isinstance(item, dict):
            raise CollectionError("invalid_inventory")
        if item.get("name") == tag:
            if not isinstance(item.get("commit"), dict) or item["commit"].get("sha") != sha:
                raise CollectionError("invalid_target_tag")
            item.update(canonical_sha=sha, object_type="commit")
    image = image_state(client, owner, name, tag)
    current, _ = client.get(repo_path + f"/actions/runs/{run_id}")
    if not isinstance(current, dict) or any(current.get(key) != run.get(key) for key in
            ("id", "run_attempt", "head_sha", "path", "event", "status", "conclusion")):
        raise CollectionError("invalid_run")
    protected_default_branch(client, repo_path, repo, sha, branch_name)
    if resolve_tag(client, repo_path, tag) != sha:
        raise CollectionError("invalid_target_tag")
    return {"tag": tag, "sha": sha, "package_version": package["version"], "run": run,
            "jobs": {"complete": True, "total_count": len(jobs), "jobs": jobs},
            "tags": {"complete": True, "total_count": len(tags), "items": tags},
            "releases": {"complete": True, "total_count": len(releases), "items": releases},
            "image": image}


def main():
    try:
        env = os.environ
        client = GitHub(env.get("GITHUB_TOKEN"), protection_token=env.pop("NP_BRANCH_PROTECTION_TOKEN", None))
        with open(env["GITHUB_EVENT_PATH"], encoding="utf-8") as source:
            event = json.load(source, object_pairs_hook=release_gate._unique_object,
                              parse_constant=release_gate._reject_constant)
        sha = subprocess.run(["git", "rev-parse", "--verify", "HEAD^{commit}"],
                             check=True, capture_output=True, text=True).stdout.strip()
        package_text = subprocess.run(["git", "show", sha + ":package.json"],
                                      check=True, capture_output=True, text=True).stdout
        package = json.loads(package_text, object_pairs_hook=release_gate._unique_object,
                             parse_constant=release_gate._reject_constant)
        result = release_gate.evaluate(collect(client, env, event, sha, package))
    except CollectionError as exc:
        result = {"eligible": False, "reason": str(exc)}
    except (KeyError, OSError, UnicodeError, ValueError, RecursionError, subprocess.SubprocessError):
        result = {"eligible": False, "reason": "invalid_context"}
    print(json.dumps(result, ensure_ascii=True, separators=(",", ":")))
    return 0 if result["eligible"] else 1


if __name__ == "__main__":
    sys.exit(main())
