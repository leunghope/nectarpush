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
GITHUB_ACTIONS_ID = 15368
# A fork, a transferred repository or a reused name must not inherit solo mode.
SOLO_REPOSITORY = "leunghope/nectarpush"
SOLO_REPOSITORY_ID = 1456563979
SOLO_OWNER_ID = 31916850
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
        if self.protection_token and (re.fullmatch(r"/repos/[^/]+/[^/]+/branches/[^/]+/protection", path)
                                      or path == f"/repos/{SOLO_REPOSITORY}/collaborators"):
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
        except error.HTTPError as exc:
            # Report only the endpoint category and status, never the response or credentials.
            endpoint = parse.urlsplit(req.full_url).path.rsplit("/", 1)[-1]
            if endpoint not in ("protection", "graphql", "collaborators", "pulls", "check-runs",
                                "versions", "runs", "jobs", "tags", "releases"):
                endpoint = "repository"
            exc.close()
            raise CollectionError(f"api_error_{endpoint}_{exc.code}") from None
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


def verify_sole_owner(client, repo_path, repository):
    owner = repository.get("owner")
    if (repository.get("full_name") != SOLO_REPOSITORY or repo_path != "/repos/" + SOLO_REPOSITORY
            or repository.get("id") != SOLO_REPOSITORY_ID or repository.get("fork") is not False
            or repository.get("default_branch") != "main" or not isinstance(owner, dict)
            or owner.get("type") != "User" or owner.get("id") != SOLO_OWNER_ID
            or owner.get("login") != SOLO_REPOSITORY.split("/")[0]):
        raise CollectionError("invalid_solo_repository")
    # GitHub's permission filters distinguish push, maintain and admin. Read all
    # collaborators and verify effective write permission, including the owner.
    found = False
    for member in client.pages(repo_path + "/collaborators", {"affiliation": "all"}):
        permissions = member.get("permissions") if isinstance(member, dict) else None
        if (not isinstance(permissions, dict) or type(member.get("id")) is not int
                or not member.get("login") or any(type(permissions.get(k)) is not bool
                                                   for k in ("push", "maintain", "admin"))):
            raise CollectionError("invalid_collaborators")
        if member["id"] == SOLO_OWNER_ID:
            if (found or member["login"] != owner["login"] or member.get("type") != "User"
                    or not permissions["admin"] or not permissions["push"]):
                raise CollectionError("invalid_collaborators")
            found = True
        elif permissions["push"] or permissions["maintain"] or permissions["admin"]:
            raise CollectionError("multiple_writers")
    if not found:
        raise CollectionError("invalid_collaborators")


def verify_merged_pull(client, repo_path, repo, branch, sha):
    pulls = client.pages(repo_path + "/commits/" + sha + "/pulls")
    if len(pulls) != 1 or not isinstance(pulls[0], dict):
        raise CollectionError("invalid_merge")
    pull = pulls[0]
    base = pull.get("base")
    if (type(pull.get("number")) is not int or pull["number"] <= 0 or pull.get("state") != "closed"
            or not isinstance(pull.get("merged_at"), str) or not pull["merged_at"]
            or pull.get("merge_commit_sha") != sha or not isinstance(base, dict)
            or base.get("ref") != branch or not isinstance(base.get("repo"), dict)
            or base["repo"].get("full_name") != repo):
        raise CollectionError("invalid_merge")


def verify_required_checks(checks):
    contexts = checks.get("contexts")
    bindings = checks.get("checks")
    if (checks.get("strict") is not True or not isinstance(contexts, list)
            or any(not isinstance(context, str) or not context.strip() for context in contexts)
            or not release_gate.REQUIRED_JOBS.issubset(contexts) or not isinstance(bindings, list)):
        raise CollectionError("invalid_default_branch")
    bound = set()
    for binding in bindings:
        name = binding.get("context") if isinstance(binding, dict) else None
        if not isinstance(name, str) or not name or name in bound:
            raise CollectionError("invalid_default_branch")
        if name in release_gate.REQUIRED_JOBS and binding.get("app_id") != GITHUB_ACTIONS_ID:
            raise CollectionError("invalid_check_source")
        bound.add(name)
    if not release_gate.REQUIRED_JOBS.issubset(bound):
        raise CollectionError("invalid_check_source")


def actions_checkout(environment, sha):
    ref = environment.get("GITHUB_REF")
    return (environment.get("GITHUB_ACTIONS") == "true"
            and environment.get("GITHUB_REPOSITORY") == SOLO_REPOSITORY
            and environment.get("GITHUB_REPOSITORY_ID") == str(SOLO_REPOSITORY_ID)
            and environment.get("GITHUB_SHA") == environment.get("GITHUB_WORKFLOW_SHA") == sha
            and isinstance(ref, str) and ref.startswith(("refs/heads/", "refs/tags/"))
            and environment.get("GITHUB_WORKFLOW_REF") ==
            f"{SOLO_REPOSITORY}/.github/workflows/docker-publish.yml@{ref}")


def verify_repository_read(client, repo_path, repository, sha, *, actions_dispatch=False):
    if "permissions" in repository:
        permissions = repository["permissions"]
        if not isinstance(permissions, dict) or type(permissions.get("pull")) is not bool:
            raise CollectionError("invalid_read_permission")
        # GitHub reports the user role as false even for an installation token
        # with Contents: read. Require direct evidence on both collection passes.
        if not actions_dispatch:
            if not permissions["pull"]:
                raise CollectionError("invalid_read_permission")
            return
    verify_public_commit(client, repo_path, repository, sha)


def verify_public_commit(client, repo_path, repository, sha):
    if (repo_path != "/repos/" + SOLO_REPOSITORY or not isinstance(repository, dict)
            or repository.get("full_name") != SOLO_REPOSITORY or repository.get("id") != SOLO_REPOSITORY_ID
            or repository.get("private") is not False or repository.get("fork") is not False):
        raise CollectionError("missing_read_permission")
    commit, _ = client.get(repo_path + "/git/commits/" + sha)
    tree = subprocess.run(["git", "rev-parse", "--verify", sha + "^{tree}"],
                          check=True, capture_output=True, text=True).stdout.strip()
    if (not release_gate.SHA.fullmatch(tree) or not isinstance(commit, dict) or commit.get("sha") != sha
            or not isinstance(commit.get("tree"), dict) or commit["tree"].get("sha") != tree):
        raise CollectionError("invalid_commit_tree")


def check_contents(client, environment, sha):
    """Exercise the actual checkout read without collecting release credentials or eligibility."""
    if not actions_checkout(environment, sha) or not release_gate.SHA.fullmatch(sha):
        raise CollectionError("invalid_context")
    path = "/repos/" + SOLO_REPOSITORY
    repository, _ = client.get(path)
    verify_public_commit(client, path, repository, sha)
    roles = repository.get("permissions")
    pull = roles.get("pull") if isinstance(roles, dict) else None
    print(json.dumps({"verified_tree": True, "role_fields": isinstance(roles, dict),
                      "pull": pull if type(pull) is bool else None}, separators=(",", ":")))


def protected_default_branch(client, repo_path, repo, sha, expected_branch=None, *, actions_dispatch=False):
    repository, _ = client.get(repo_path)
    if not isinstance(repository, dict) or repository.get("full_name") != repo:
        raise CollectionError("invalid_repository")
    verify_repository_read(client, repo_path, repository, sha, actions_dispatch=actions_dispatch)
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
    verify_required_checks(checks)
    count = reviews.get("required_approving_review_count")
    if type(count) is not int or not 0 <= count <= 6:
        raise CollectionError("invalid_default_branch")
    if count == 0:
        verify_sole_owner(client, repo_path, repository)
    elif reviews.get("dismiss_stale_reviews") is not True:
        raise CollectionError("invalid_default_branch")
    bypass = reviews.get("bypass_pull_request_allowances")
    if "bypass_pull_request_allowances" not in reviews:
        verify_personal_allowances(client, repository, repo, branch_name, sha)
    elif (not isinstance(bypass, dict)
          or any(bypass.get(kind) != [] for kind in ("users", "teams", "apps"))):
        raise CollectionError("invalid_default_branch")
    for name, enabled in (("enforce_admins", True), ("required_conversation_resolution", True),
                          ("allow_force_pushes", False),
                          ("allow_deletions", False)):
        setting = protection.get(name)
        if not isinstance(setting, dict) or setting.get("enabled") is not enabled:
            raise CollectionError("invalid_default_branch")
    verify_merged_pull(client, repo_path, repo, branch_name, sha)
    return branch_name


def verify_check_sources(client, repo_path, sha, run, jobs):
    checks = client.pages(repo_path + "/commits/" + sha + "/check-runs", {"filter": "all"}, "check_runs")
    suite = run.get("check_suite_id")
    if type(suite) is not int or suite <= 0:
        raise CollectionError("invalid_check_source")
    by_url = {}
    for check in checks:
        url = check.get("url") if isinstance(check, dict) else None
        if not isinstance(url, str) or not url or url in by_url:
            raise CollectionError("invalid_check_source")
        by_url[url] = check
    for job in jobs:
        url = job.get("check_run_url")
        check = by_url.get(url) if isinstance(url, str) else None
        if (not check or job.get("head_sha") != sha or check.get("head_sha") != sha
                or check.get("name") != job.get("name") or check.get("status") != "completed"
                or check.get("conclusion") != "success" or not isinstance(check.get("check_suite"), dict)
                or check["check_suite"].get("id") != suite or not isinstance(check.get("app"), dict)
                or check["app"].get("id") != GITHUB_ACTIONS_ID or check["app"].get("slug") != "github-actions"):
            raise CollectionError("invalid_check_source")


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


def collect(client, environment, event, checkout_sha, package, *, before_tag=False):
    repo = environment.get("GITHUB_REPOSITORY")
    sha = environment.get("GITHUB_SHA")
    ref = environment.get("GITHUB_REF")
    if (not isinstance(repo, str) or not re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", repo)
            or not isinstance(sha, str) or not release_gate.SHA.fullmatch(sha)
            or not isinstance(ref, str)
            or environment.get("GITHUB_EVENT_NAME") != "workflow_dispatch" or checkout_sha != sha
            or not isinstance(event, dict) or event.get("ref") != ref
            or ("after" in event and event["after"] != sha)
            or ("deleted" in event and event["deleted"] is not False)
            or not isinstance(event.get("inputs"), dict)
            or not isinstance(event.get("repository"), dict)
            or event["repository"].get("full_name") != repo):
        raise CollectionError("invalid_context")
    version = package.get("version") if isinstance(package, dict) else None
    if not isinstance(version, str) or release_gate._version("v" + version) is None:
        raise CollectionError("invalid_version")
    tag = "v" + version
    action = event["inputs"].get("action")
    if before_tag:
        if repo != SOLO_REPOSITORY or ref != "refs/heads/main" or action != "validate":
            raise CollectionError("invalid_context")
    elif ref != "refs/tags/" + tag or action != "publish-image":
        raise CollectionError("invalid_context")
    owner, name = repo.split("/")
    repo_path = "/repos/" + parse.quote(owner, safe="") + "/" + parse.quote(name, safe="")
    actions_dispatch = actions_checkout(environment, sha)
    branch_name = protected_default_branch(client, repo_path, repo, sha, actions_dispatch=actions_dispatch)
    if not before_tag and resolve_tag(client, repo_path, tag) != sha:
        raise CollectionError("invalid_target_tag")
    runs = client.pages(repo_path + "/actions/workflows/ci.yml/runs",
                        {"event": "push", "branch": branch_name, "head_sha": sha}, "workflow_runs")
    for run in runs:
        if (not isinstance(run, dict) or type(run.get("id")) is not int or run["id"] <= 0
                or type(run.get("run_attempt")) is not int or run["run_attempt"] <= 0
                or run.get("head_sha") != sha or run.get("event") != "push"
                or run.get("head_branch") != branch_name
                or not isinstance(run.get("repository"), dict) or run["repository"].get("full_name") != repo
                or not isinstance(run.get("head_repository"), dict) or run["head_repository"].get("full_name") != repo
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
    verify_check_sources(client, repo_path, sha, run, jobs)
    tags = client.pages(repo_path + "/tags")
    releases = client.pages(repo_path + "/releases")
    for item in tags:
        if not isinstance(item, dict):
            raise CollectionError("invalid_inventory")
        if item.get("name") == tag:
            if before_tag:
                raise CollectionError("version_conflict")
            if not isinstance(item.get("commit"), dict) or item["commit"].get("sha") != sha:
                raise CollectionError("invalid_target_tag")
            item.update(canonical_sha=sha, object_type="commit")
    image = image_state(client, owner, name, tag)
    current, _ = client.get(repo_path + f"/actions/runs/{run_id}")
    if not isinstance(current, dict) or any(current.get(key) != run.get(key) for key in
            ("id", "run_attempt", "head_sha", "head_branch", "check_suite_id", "path", "event", "status", "conclusion")):
        raise CollectionError("invalid_run")
    protected_default_branch(client, repo_path, repo, sha, branch_name, actions_dispatch=actions_dispatch)
    if not before_tag and resolve_tag(client, repo_path, tag) != sha:
        raise CollectionError("invalid_target_tag")
    return {"tag": tag, "sha": sha, "package_version": package["version"], "run": run,
            "jobs": {"complete": True, "total_count": len(jobs), "jobs": jobs},
            "tags": {"complete": True, "total_count": len(tags), "items": tags},
            "releases": {"complete": True, "total_count": len(releases), "items": releases},
            "image": image}


def main():
    if sys.argv[1:] not in ([], ["--check-main"], ["--check-contents"]):
        return 1
    before_tag = sys.argv[1:] == ["--check-main"]
    try:
        env = os.environ
        protection_token = env.pop("NP_BRANCH_PROTECTION_TOKEN", None)
        sha = subprocess.run(["git", "rev-parse", "--verify", "HEAD^{commit}"],
                             check=True, capture_output=True, text=True).stdout.strip()
        if sys.argv[1:] == ["--check-contents"]:
            check_contents(GitHub(env.get("GITHUB_TOKEN")), env, sha)
            return 0
        client = GitHub(env.get("GITHUB_TOKEN"), protection_token=protection_token)
        with open(env["GITHUB_EVENT_PATH"], encoding="utf-8") as source:
            event = json.load(source, object_pairs_hook=release_gate._unique_object,
                              parse_constant=release_gate._reject_constant)
        package_text = subprocess.run(["git", "show", sha + ":package.json"],
                                      check=True, capture_output=True, text=True).stdout
        package = json.loads(package_text, object_pairs_hook=release_gate._unique_object,
                             parse_constant=release_gate._reject_constant)
        if before_tag:
            result = release_gate.check_candidate(collect(client, env, event, sha, package, before_tag=True))
            print(json.dumps(result, ensure_ascii=True, separators=(",", ":")))
            return 0 if result["ready_for_tag"] else 1
        result = release_gate.evaluate(collect(client, env, event, sha, package))
    except CollectionError as exc:
        result = {"eligible": False, "reason": str(exc)}
    except (KeyError, OSError, UnicodeError, ValueError, RecursionError, subprocess.SubprocessError):
        result = {"eligible": False, "reason": "invalid_context"}
    print(json.dumps(result, ensure_ascii=True, separators=(",", ":")))
    return 0 if result["eligible"] else 1


if __name__ == "__main__":
    sys.exit(main())
