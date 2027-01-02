#!/usr/bin/env python3
"""采集器合成响应测试，不访问网络。"""

import copy
import io
import json
import unittest
from unittest import mock
from urllib import error

import release_collect as collector
import release_gate


SHA = "a" * 40
TAG_SHA = "b" * 40
TREE = "c" * 40
REPO = "/repos/example/project"


class FakeResponse:
    def __init__(self, data, link=None, status=200):
        self.data = io.BytesIO(json.dumps(data).encode())
        self.headers = {} if link is None else {"Link": link}
        self.status = status

    def read(self, *args):
        return self.data.read(*args)

    def __enter__(self):
        return self

    def __exit__(self, *args):
        self.data.close()


class FakeOpener:
    def __init__(self, responses):
        self.responses = iter(responses)
        self.requests = []

    def open(self, req, timeout):
        self.requests.append(req)
        response = next(self.responses)
        if isinstance(response, Exception):
            raise response
        return response


def run(run_id=10, attempt=1, created="2027-01-01T00:00:00Z", conclusion="success"):
    return {"id": run_id, "run_attempt": attempt, "path": ".github/workflows/ci.yml",
            "head_branch": "main", "check_suite_id": 1234,
            "repository": {"full_name": "example/project"}, "head_repository": {"full_name": "example/project"},
            "event": "push", "head_sha": SHA, "status": "completed",
            "conclusion": conclusion, "created_at": created}


class FixtureClient:
    def __init__(self):
        self.runs = [run()]
        self.calls = []
        self.ref = {"ref": "refs/tags/v1.2.3", "object": {"type": "commit", "sha": SHA}}
        self.objects = {}
        self.repository = {"full_name": "example/project", "permissions": {"pull": True, "push": False},
                           "default_branch": "main"}
        self.branch = {"name": "main", "protected": True, "commit": {"sha": SHA}}
        self.commit = {"sha": SHA, "tree": {"sha": TREE}}
        self.collaborators = []
        self.pulls = [{"number": 1, "state": "closed", "merged_at": "2026-12-31T23:59:59Z",
                       "merge_commit_sha": SHA, "base": {"ref": "main", "repo": {"full_name": "example/project"}}}]
        self.checks = [{"url": f"{collector.API}{REPO}/check-runs/{idx}", "head_sha": SHA,
                        "check_suite": {"id": 1234}, "app": {"id": 15368, "slug": "github-actions"},
                        "name": name, "status": "completed", "conclusion": "success"}
                       for idx, name in enumerate(sorted(release_gate.REQUIRED_JOBS), 1)]
        self.tags = [{"name": "v1.2.3", "commit": {"sha": SHA}}]
        self.protection = {
            "required_status_checks": {"strict": True, "contexts": sorted(release_gate.REQUIRED_JOBS),
                                       "checks": [{"context": name, "app_id": 15368}
                                                  for name in sorted(release_gate.REQUIRED_JOBS)]},
            "required_conversation_resolution": {"enabled": True},
            "required_pull_request_reviews": {
                "required_approving_review_count": 1,
                "dismiss_stale_reviews": True,
                "bypass_pull_request_allowances": {"users": [], "teams": [], "apps": []},
            },
            "enforce_admins": {"enabled": True},
            "allow_force_pushes": {"enabled": False},
            "allow_deletions": {"enabled": False},
        }

    def get(self, path, params=None):
        self.calls.append((path, params))
        if path == REPO:
            return copy.deepcopy(self.repository), None
        if path == REPO + "/git/commits/" + SHA:
            return copy.deepcopy(self.commit), None
        if path == REPO + "/branches/" + collector.parse.quote(self.repository.get("default_branch", ""), safe="") + "/protection":
            return copy.deepcopy(self.protection), None
        if path == REPO + "/branches/" + collector.parse.quote(self.repository.get("default_branch", ""), safe=""):
            return copy.deepcopy(self.branch), None
        if path.endswith("/git/ref/tags/v1.2.3"):
            return copy.deepcopy(self.ref), None
        if "/git/tags/" in path:
            return copy.deepcopy(self.objects[path.rsplit("/", 1)[-1]]), None
        if path == "/users/example":
            return {"login": "example", "type": "User"}, None
        if "/actions/runs/" in path:
            run_id = int(path.rsplit("/", 1)[-1])
            return copy.deepcopy(next(item for item in self.runs if item["id"] == run_id)), None
        raise AssertionError(path)

    def pages(self, path, params=None, key=None):
        self.calls.append((path, params))
        if path == REPO + "/collaborators" and params == {"affiliation": "all"}:
            return copy.deepcopy(self.collaborators)
        if path == REPO + "/commits/" + SHA + "/pulls":
            return copy.deepcopy(self.pulls)
        if path == REPO + "/commits/" + SHA + "/check-runs" and params == {"filter": "all"} and key == "check_runs":
            return copy.deepcopy(self.checks)
        if path.endswith("/actions/workflows/ci.yml/runs"):
            return copy.deepcopy(self.runs)
        if path.endswith("/jobs"):
            parts = path.split("/")
            run_id, attempt = int(parts[-4]), int(parts[-2])
            return [{"name": name, "run_id": run_id, "run_attempt": attempt,
                     "head_sha": SHA, "check_run_url": f"{collector.API}{REPO}/check-runs/{idx}",
                     "status": "completed", "conclusion": "success"}
                    for idx, name in enumerate(sorted(release_gate.REQUIRED_JOBS), 1)]
        if path.endswith("/tags"):
            return copy.deepcopy(self.tags)
        if path.endswith("/releases"):
            return []
        if path.endswith("/versions"):
            return [{"id": 1, "metadata": {"package_type": "container",
                    "container": {"tags": ["latest", "1.2.2"]}}}]
        raise AssertionError(path)


def context():
    env = {"GITHUB_REPOSITORY": "example/project", "GITHUB_SHA": SHA,
           "GITHUB_REF": "refs/tags/v1.2.3", "GITHUB_EVENT_NAME": "workflow_dispatch"}
    event = {"ref": env["GITHUB_REF"], "inputs": {"action": "publish-image"},
             "repository": {"full_name": env["GITHUB_REPOSITORY"]}}
    return env, event


def personal_rules():
    return {"data": {"repository": {
        "nameWithOwner": "example/project", "isInOrganization": False, "owner": {"__typename": "User"},
        "defaultBranchRef": {"name": "main", "target": {"oid": SHA}, "branchProtectionRule": {
            "pattern": "main", "bypassPullRequestAllowances": {
                "totalCount": 0, "nodes": [], "pageInfo": {"hasNextPage": False},
            },
        }},
    }}}


class PaginationTests(unittest.TestCase):
    def test_full_last_page_without_next_is_checked(self):
        path = "/repos/example/project/tags"
        opener = FakeOpener([FakeResponse(list(range(100))), FakeResponse([])])
        self.assertEqual(collector.GitHub("synthetic-token", opener).pages(path), list(range(100)))
        self.assertEqual(len(opener.requests), 2)

    def test_full_last_page_with_matching_count_needs_no_extra_request(self):
        path = "/repos/example/project/jobs"
        opener = FakeOpener([FakeResponse({"total_count": 100, "jobs": list(range(100))})])
        self.assertEqual(collector.GitHub("synthetic-token", opener).pages(path, key="jobs"), list(range(100)))
        self.assertEqual(len(opener.requests), 1)

    def test_full_page_without_next_rejects_inconsistent_followup_or_error(self):
        path = "/repos/example/project/tags"
        opener = FakeOpener([FakeResponse(list(range(100))), FakeResponse([100])])
        with self.assertRaises(collector.CollectionError):
            collector.GitHub("synthetic-token", opener).pages(path)
        failure = error.HTTPError("https://api.github.com", 403, "error", {}, None)
        client = collector.GitHub("synthetic-token", FakeOpener([FakeResponse(list(range(100))), failure]))
        with self.assertRaises(collector.CollectionError):
            client.pages(path)

    def test_complete_pages_and_bound_query(self):
        path = "/repos/example/project/tags"
        link = '<https://api.github.com' + path + '?per_page=100&page=2>; rel="next"'
        opener = FakeOpener([FakeResponse(list(range(100)), link), FakeResponse([100])])
        client = collector.GitHub("synthetic-token", opener)
        self.assertEqual(client.pages(path), list(range(101)))
        self.assertEqual(len(opener.requests), 2)

    def test_count_mismatch_or_changes_are_rejected(self):
        path = "/repos/example/project/jobs"
        link = '<https://api.github.com' + path + '?per_page=100&page=2>; rel="next"'
        cases = [
            [FakeResponse({"total_count": 2, "jobs": [1]})],
            [FakeResponse({"total_count": 101, "jobs": list(range(100))}, link),
             FakeResponse({"total_count": 102, "jobs": [100]})],
        ]
        for responses in cases:
            with self.subTest(responses=responses):
                client = collector.GitHub("synthetic-token", FakeOpener(responses))
                with self.assertRaises(collector.CollectionError):
                    client.pages(path, key="jobs")

    def test_malformed_or_foreign_pagination_rejected(self):
        for link in ('<https://evil.invalid/repos/example/project/tags?per_page=100&page=2>; rel="next"',
                     '<https://api.github.com/repos/example/project/tags?per_page=100&page=3>; rel="next"',
                     'malformed'):
            with self.subTest(link=link):
                client = collector.GitHub("synthetic-token", FakeOpener([FakeResponse(list(range(100)), link)]))
                with self.assertRaises(collector.CollectionError):
                    client.pages("/repos/example/project/tags")

    def test_jobs_tags_and_releases_all_use_complete_pagination(self):
        for suffix, key in (("jobs", "jobs"), ("tags", None), ("releases", None)):
            with self.subTest(suffix=suffix):
                path = "/repos/example/project/" + suffix
                link = '<https://api.github.com' + path + '?per_page=100&page=2>; rel="next"'
                first, second = list(range(100)), [100]
                if key:
                    first = {"total_count": 101, key: first}
                    second = {"total_count": 101, key: second}
                client = collector.GitHub("synthetic-token", FakeOpener(
                    [FakeResponse(first, link), FakeResponse(second)]))
                self.assertEqual(client.pages(path, key=key), list(range(101)))

    def test_protection_token_is_limited_to_rules_and_pinned_collaborators(self):
        branch = REPO + "/branches/release%2Fmain"
        paths = [REPO, branch, branch + "/protection", REPO + "/actions/runs/10",
                 "/users/example/packages/container/project/versions", branch + "/protection",
                 REPO + "/collaborators", "/repos/leunghope/nectarpush/collaborators",
                 "/repos/leunghope/nectarpush/commits/" + SHA + "/pulls"]
        opener = FakeOpener([FakeResponse({}) for _ in paths])
        client = collector.GitHub("workflow", opener, protection_token="rules")
        for path in paths:
            client.get(path)
        self.assertEqual([req.get_header("Authorization") for req in opener.requests],
                         ["Bearer workflow", "Bearer workflow", "Bearer rules",
                          "Bearer workflow", "Bearer workflow", "Bearer rules",
                          "Bearer workflow", "Bearer rules", "Bearer workflow"])

    def test_protection_read_error_does_not_retry_or_skip_validation(self):
        for token in (None, "", "rules"):
            with self.subTest(token=token):
                opener = FakeOpener([error.HTTPError(collector.API, 403, "error", {}, None)])
                client = collector.GitHub("workflow", opener, protection_token=token)
                with self.assertRaises(collector.CollectionError):
                    client.get(REPO + "/branches/main/protection")
                self.assertEqual(len(opener.requests), 1)
                self.assertEqual(opener.requests[0].get_header("Authorization"), "Bearer " + (token or "workflow"))
        for token in ("invalid\nvalue", "invalid\rvalue"):
            with self.assertRaises(collector.CollectionError):
                collector.GitHub("workflow", protection_token=token)

    def test_http_errors_and_invalid_json_are_rejected(self):
        for status in (403, 404, 500):
            with self.subTest(status=status):
                failure = error.HTTPError("https://api.github.com", status, "error", {}, None)
                client = collector.GitHub("synthetic-token", FakeOpener([failure]))
                with self.assertRaisesRegex(collector.CollectionError, f"^api_error_repository_{status}$"):
                    client.get("/test")
                self.assertTrue(failure.closed)
        response = FakeResponse({})
        response.data = io.BytesIO(b'{invalid')
        with self.assertRaises(collector.CollectionError):
            collector.GitHub("synthetic-token", FakeOpener([response])).get("/test")


class TagTests(unittest.TestCase):
    def setUp(self):
        self.client = FixtureClient()

    def test_lightweight_and_annotated_tags(self):
        self.assertEqual(collector.resolve_tag(self.client, REPO, "v1.2.3"), SHA)
        self.client.ref["object"] = {"type": "tag", "sha": TAG_SHA}
        self.client.objects[TAG_SHA] = {"sha": TAG_SHA, "object": {"type": "commit", "sha": SHA}}
        self.assertEqual(collector.resolve_tag(self.client, REPO, "v1.2.3"), SHA)

    def test_cycles_depth_and_non_commit_rejected(self):
        self.client.ref["object"] = {"type": "tag", "sha": TAG_SHA}
        self.client.objects[TAG_SHA] = {"sha": TAG_SHA, "object": {"type": "tag", "sha": TAG_SHA}}
        with self.assertRaises(collector.CollectionError):
            collector.resolve_tag(self.client, REPO, "v1.2.3")
        self.client.ref["object"] = {"type": "tree", "sha": SHA}
        with self.assertRaises(collector.CollectionError):
            collector.resolve_tag(self.client, REPO, "v1.2.3")
        shas = [f'{number:040x}' for number in range(collector.MAX_TAG_DEPTH + 1)]
        self.client.ref["object"] = {"type": "tag", "sha": shas[0]}
        for index in range(collector.MAX_TAG_DEPTH):
            self.client.objects[shas[index]] = {"sha": shas[index],
                "object": {"type": "tag", "sha": shas[index + 1]}}
        with self.assertRaises(collector.CollectionError):
            collector.resolve_tag(self.client, REPO, "v1.2.3")


class CollectionTests(unittest.TestCase):
    def setUp(self):
        self.client = FixtureClient()
        self.env, self.event = context()

    def snapshot(self):
        return collector.collect(self.client, self.env, self.event, SHA, {"version": "1.2.3"})

    def test_gate_and_latest_attempt(self):
        self.client.runs = [run(10), run(11, 3, "2027-01-02T00:00:00Z")]
        data = self.snapshot()
        self.assertEqual(data["run"]["id"], 11)
        self.assertEqual(data["run"]["run_attempt"], 3)
        self.assertTrue(all(job["run_attempt"] == 3 for job in data["jobs"]["jobs"]))
        self.assertIn((REPO + "/actions/runs/11/attempts/3/jobs", None), self.client.calls)
        self.assertEqual(release_gate.evaluate(data), {"eligible": True, "reason": "eligible"})

    def test_only_default_branch_pushes_from_this_repository(self):
        for key, value in (("head_branch", "ci/go-candidate-test"), ("head_repository", None),
                           ("repository", {"full_name": "other/project"}), ("check_suite_id", True)):
            with self.subTest(field=key), mock.patch.dict(self.client.runs[0], {key: value}):
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()

    def test_merged_pull_must_introduce_this_default_branch_commit(self):
        valid = self.client.pulls[0]
        for pulls in ([], [valid, valid], [None], [dict(valid, merged_at=None)], [dict(valid, state="open")],
                      [dict(valid, merge_commit_sha=TAG_SHA)], [dict(valid, number=False)],
                      [dict(valid, base={"ref": "dev", "repo": {"full_name": "example/project"}})],
                      [dict(valid, base={"ref": "main", "repo": {"full_name": "other/project"}})]):
            with self.subTest(pulls=pulls), mock.patch.object(self.client, "pulls", pulls):
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()

    def test_strict_checks_conversations_and_pinned_bindings(self):
        rules = self.client.protection
        checks = rules["required_status_checks"]
        bindings = checks["checks"]
        for target, key, value in ((rules, "required_conversation_resolution", {"enabled": False}),
                                   (checks, "strict", False), (checks, "strict", 1), (checks, "checks", None),
                                   (checks, "checks", bindings[1:]), (checks, "checks", bindings + bindings[:1]),
                                   (bindings[0], "app_id", -1), (bindings[0], "app_id", None)):
            with self.subTest(key=key, value=value), mock.patch.dict(target, {key: value}):
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()

    def test_checks_must_match_jobs_and_the_selected_suite(self):
        check = self.client.checks[0]
        for key, value in (("url", "unrelated"), ("name", "unrelated"), ("head_sha", TAG_SHA),
                           ("status", "queued"), ("conclusion", "skipped"), ("check_suite", {"id": 4321}),
                           ("app", None), ("app", {"id": 1, "slug": "github-actions"}),
                           ("app", {"id": 15368, "slug": "other"})):
            with self.subTest(field=key), mock.patch.dict(check, {key: value}):
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()
        self.client.checks.append(check)
        with self.assertRaises(collector.CollectionError):
            self.snapshot()

    def test_failed_or_incomplete_latest_run_never_falls_back(self):
        for status, conclusion in (("completed", "failure"), ("in_progress", None)):
            with self.subTest(status=status):
                latest = run(11, 2, "2027-01-02T00:00:00Z", conclusion)
                latest["status"] = status
                self.client.runs = [run(10), latest]
                data = self.snapshot()
                self.assertEqual(data["run"]["id"], 11)
                self.assertEqual(release_gate.evaluate(data)["reason"], "invalid_run")

    def test_ambiguous_latest_runs_rejected(self):
        self.client.runs = [run(10), run(11)]
        with self.assertRaises(collector.CollectionError):
            self.snapshot()

    def test_wrong_job_attempt_rejected(self):
        original = self.client.pages
        def pages(path, params=None, key=None):
            items = original(path, params, key)
            if path.endswith("/jobs"):
                items[0]["run_attempt"] = 2
            return items
        self.client.pages = pages
        with self.assertRaises(collector.CollectionError):
            self.snapshot()

    def test_context_sha_and_package_are_bound(self):
        self.event["ref"] = "refs/tags/v1.2.4"
        with self.assertRaises(collector.CollectionError):
            self.snapshot()
        self.event["ref"] = self.env["GITHUB_REF"]
        with self.assertRaises(collector.CollectionError):
            collector.collect(self.client, self.env, self.event, TAG_SHA, {"version": "1.2.3"})
        with self.assertRaises(collector.CollectionError):
            collector.collect(self.client, self.env, self.event, SHA, {"version": "1.2.4"})

    def test_dispatch_action_and_tag_ref_required(self):
        for event_name, ref, inputs in (
                ("push", "refs/tags/v1.2.3", {"action": "publish-image"}),
                ("workflow_dispatch", "refs/heads/main", {"action": "publish-image"}),
                ("workflow_dispatch", "refs/tags/v1.2.3", {}),
                ("workflow_dispatch", "refs/tags/v1.2.3", {"action": "release"}),
                ("workflow_dispatch", "refs/tags/v1.2.3", None)):
            with self.subTest(event_name=event_name, ref=ref, inputs=inputs):
                self.env["GITHUB_EVENT_NAME"] = event_name
                self.env["GITHUB_REF"] = ref
                self.event["ref"] = ref
                self.event["inputs"] = inputs
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()

    def test_optional_event_fields_are_checked_when_present(self):
        for field, value in (("after", TAG_SHA), ("deleted", True), ("deleted", None)):
            with self.subTest(field=field, value=value):
                self.event[field] = value
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()
                del self.event[field]
        self.event.update(after=SHA, deleted=False)
        self.snapshot()

    def test_repository_and_branch_fail_closed(self):
        repositories = [None, {}, {"full_name": "other/project", "permissions": {"pull": True},
                                   "default_branch": "main"},
                        {"full_name": "example/project", "permissions": {"pull": False, "push": True},
                         "default_branch": "main"},
                        {"full_name": "example/project", "default_branch": "main"},
                        {"full_name": "example/project", "permissions": {"pull": True}},
                        {"full_name": "example/project", "permissions": {"pull": True},
                         "default_branch": ""}]
        for repository in repositories:
            with self.subTest(repository=repository):
                self.client.repository = repository
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()
        self.client.repository = FixtureClient().repository
        for branch in (None, {}, {"name": "other", "protected": True, "commit": {"sha": SHA}},
                       {"name": "main", "protected": False, "commit": {"sha": SHA}},
                       {"name": "main", "protected": 1, "commit": {"sha": SHA}},
                       {"name": "main", "protected": True},
                       {"name": "main", "protected": True, "commit": {"sha": TAG_SHA}}):
            with self.subTest(branch=branch):
                self.client.branch = branch
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()

    def test_read_only_repository_permission_is_sufficient(self):
        self.snapshot()
        del self.client.repository["permissions"]["push"]
        self.snapshot()

    def personal_client(self, *responses):
        self.client.repository["owner"] = {"type": "User", "login": "example"}
        del self.client.protection["required_pull_request_reviews"]["bypass_pull_request_allowances"]
        opener = FakeOpener(responses)
        api = collector.GitHub("workflow", opener, protection_token="rules")
        self.client.branch_allowances = api.branch_allowances
        return opener

    def test_personal_repo_verifies_omitted_allowances_twice(self):
        opener = self.personal_client(FakeResponse(personal_rules()), FakeResponse(personal_rules()))
        self.assertTrue(release_gate.evaluate(self.snapshot())["eligible"])
        self.assertEqual(len(opener.requests), 2)
        for req in opener.requests:
            self.assertEqual(req.full_url, collector.API + "/graphql")
            self.assertEqual(req.get_method(), "POST")
            self.assertEqual(req.get_header("Authorization"), "Bearer rules")
            body = json.loads(req.data)
            self.assertEqual(body["variables"], {"owner": "example", "name": "project"})
            self.assertIn("bypassPullRequestAllowances", body["query"])
            self.assertNotIn("mutation", body["query"])

    def test_personal_fallback_never_overrides_rest_evidence(self):
        opener = self.personal_client()
        reviews = self.client.protection["required_pull_request_reviews"]
        for value in (None, {}, {"users": [], "teams": []}, {"users": [1], "teams": [], "apps": []}):
            reviews["bypass_pull_request_allowances"] = value
            with self.assertRaises(collector.CollectionError):
                self.snapshot()
        del reviews["bypass_pull_request_allowances"]
        for owner in (None, {"type": "Organization", "login": "example"}, {"type": "User", "login": "other"}):
            self.client.repository["owner"] = owner
            with self.assertRaises(collector.CollectionError):
                self.snapshot()
        self.assertEqual(opener.requests, [])

    def test_personal_graphql_rejects_partial_or_changed_evidence(self):
        for path, value in (
            ("nameWithOwner", "other/project"), ("isInOrganization", True), ("owner.__typename", "Organization"),
            ("defaultBranchRef.name", "dev"), ("defaultBranchRef.target.oid", TAG_SHA),
            ("defaultBranchRef.branchProtectionRule.pattern", "other"),
            ("defaultBranchRef.branchProtectionRule", None),
            ("defaultBranchRef.branchProtectionRule.bypassPullRequestAllowances", None),
            ("defaultBranchRef.branchProtectionRule.bypassPullRequestAllowances.totalCount", 1),
            ("defaultBranchRef.branchProtectionRule.bypassPullRequestAllowances.totalCount", False),
            ("defaultBranchRef.branchProtectionRule.bypassPullRequestAllowances.nodes", [{"id": "actor"}]),
            ("defaultBranchRef.branchProtectionRule.bypassPullRequestAllowances.pageInfo.hasNextPage", True),
            ("defaultBranchRef.branchProtectionRule.bypassPullRequestAllowances.pageInfo", {}),
        ):
            with self.subTest(path=path, value=value):
                self.client = FixtureClient()
                data = personal_rules()
                item = data["data"]["repository"]
                *keys, field = path.split(".")
                for key in keys:
                    item = item[key]
                item[field] = value
                self.personal_client(FakeResponse(personal_rules()), FakeResponse(data))
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()
        for response in (FakeResponse({**personal_rules(), "errors": [{"message": "denied"}]}),
                         FakeResponse({"data": None}), FakeResponse({}), FakeResponse(None),
                         error.HTTPError(collector.API, 403, "error", {}, None)):
            self.client = FixtureClient()
            self.personal_client(response)
            with self.assertRaises(collector.CollectionError):
                self.snapshot()

    def test_branch_protection_fields_fail_closed(self):
        changes = (
            ("required_status_checks", None),
            ("required_status_checks", {"contexts": []}),
            ("required_status_checks", {"contexts": [""]}),
            ("required_status_checks", {"contexts": ["CI"]}),
            ("required_pull_request_reviews", None),
            ("required_pull_request_reviews", {"required_approving_review_count": 0}),
            ("required_pull_request_reviews", {"required_approving_review_count": 1}),
            ("required_pull_request_reviews", {"required_approving_review_count": 1,
                "dismiss_stale_reviews": True,
                "bypass_pull_request_allowances": {"users": ["someone"], "teams": [], "apps": []}}),
            ("required_pull_request_reviews", {"required_approving_review_count": 1,
                "dismiss_stale_reviews": True,
                "bypass_pull_request_allowances": {"users": [], "teams": []}}),
            ("enforce_admins", {"enabled": False}),
            ("allow_force_pushes", {"enabled": True}),
            ("allow_deletions", {"enabled": True}),
        )
        for field, value in changes:
            with self.subTest(field=field, value=value):
                self.client.protection = copy.deepcopy(FixtureClient().protection)
                self.client.protection[field] = value
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()
        for field in FixtureClient().protection:
            with self.subTest(missing=field):
                self.client.protection = copy.deepcopy(FixtureClient().protection)
                del self.client.protection[field]
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()

    def test_required_checks_and_stale_review_dismissal_fail_closed(self):
        for missing_job in release_gate.REQUIRED_JOBS:
            with self.subTest(missing_job=missing_job):
                self.client.protection = copy.deepcopy(FixtureClient().protection)
                self.client.protection["required_status_checks"]["contexts"].remove(missing_job)
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()

        for value in (False, None, 1, "true"):
            with self.subTest(dismiss_stale_reviews=value):
                self.client.protection = copy.deepcopy(FixtureClient().protection)
                self.client.protection["required_pull_request_reviews"]["dismiss_stale_reviews"] = value
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()
        self.client.protection = copy.deepcopy(FixtureClient().protection)
        del self.client.protection["required_pull_request_reviews"]["dismiss_stale_reviews"]
        with self.assertRaises(collector.CollectionError):
            self.snapshot()

    def test_review_count_must_be_a_positive_integer(self):
        for value in (0, -1, True, None, "1"):
            with self.subTest(review_count=value):
                self.client.protection = copy.deepcopy(FixtureClient().protection)
                self.client.protection["required_pull_request_reviews"]["required_approving_review_count"] = value
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()

    def test_additional_required_check_is_accepted(self):
        self.client.protection["required_status_checks"]["contexts"].append("additional check")
        self.snapshot()

    def test_each_review_bypass_allowance_is_rejected(self):
        for kind in ("users", "teams", "apps"):
            with self.subTest(kind=kind):
                self.client.protection = copy.deepcopy(FixtureClient().protection)
                self.client.protection["required_pull_request_reviews"]["bypass_pull_request_allowances"][kind] = [{"id": 1}]
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()

    def test_branch_name_is_encoded(self):
        self.client.repository["default_branch"] = "release/main"
        self.client.branch["name"] = "release/main"
        self.client.pulls[0]["base"]["ref"] = "release/main"
        self.client.runs[0]["head_branch"] = "release/main"
        self.snapshot()
        self.assertEqual(self.client.calls.count((REPO + "/branches/release%2Fmain", None)), 2)

    def test_revalidation_rejects_changed_state_or_api_error(self):
        for target, change in (("repository", "identity"), ("repository", "branch"),
                               ("repository", "permission"), ("branch", "protection"),
                               ("rules", "rules"), ("rules", "stale_reviews"),
                               ("rules", "checks"), ("rules", "error"),
                               ("branch", "sha"), ("tag", "sha"),
                               ("repository", "error"), ("branch", "error"),
                               ("tag", "error")):
            with self.subTest(target=target, change=change):
                self.client = FixtureClient()
                original = self.client.get
                counts = {"repository": 0, "branch": 0, "rules": 0, "tag": 0}

                def get(path, params=None):
                    kind = ("repository" if path == REPO else
                            "rules" if path.endswith("/protection") else
                            "branch" if "/branches/" in path else
                            "tag" if "/git/ref/tags/" in path else None)
                    if kind:
                        counts[kind] += 1
                    if kind == target and counts[kind] == 2:
                        if change == "error":
                            raise collector.CollectionError("api_error")
                        if change == "identity":
                            self.client.repository["full_name"] = "other/project"
                        elif change == "branch":
                            self.client.repository["default_branch"] = "other"
                        elif change == "permission":
                            self.client.repository["permissions"]["pull"] = False
                        elif change == "rules":
                            self.client.protection["allow_force_pushes"]["enabled"] = True
                        elif change == "stale_reviews":
                            self.client.protection["required_pull_request_reviews"]["dismiss_stale_reviews"] = False
                        elif change == "checks":
                            self.client.protection["required_status_checks"]["contexts"] = ["CI"]
                        elif change == "protection":
                            self.client.branch["protected"] = False
                        elif kind == "branch":
                            self.client.branch["commit"]["sha"] = TAG_SHA
                        else:
                            self.client.ref["object"]["sha"] = TAG_SHA
                    return original(path, params)

                self.client.get = get
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()

    def test_initial_repository_branch_and_tag_errors_fail_closed(self):
        for target in (REPO, REPO + "/branches/main", REPO + "/branches/main/protection",
                       REPO + "/git/ref/tags/v1.2.3"):
            for status in (403, 404, 500):
                with self.subTest(target=target, status=status):
                    original = self.client.get
                    def get(path, params=None):
                        if path == target:
                            raise collector.CollectionError("api_error")
                        return original(path, params)
                    with mock.patch.object(self.client, "get", side_effect=get):
                        with self.assertRaises(collector.CollectionError):
                            self.snapshot()

    def test_unknown_latest_image_and_403_fail_closed(self):
        original = self.client.pages
        def pages(path, params=None, key=None):
            if path.endswith("/versions"):
                return [{"id": 1, "metadata": {"package_type": "container",
                         "container": {"tags": ["latest"]}}}]
            return original(path, params, key)
        self.client.pages = pages
        with self.assertRaises(collector.CollectionError):
            self.snapshot()
        with mock.patch.object(self.client, "pages", side_effect=collector.CollectionError("api_error")):
            with self.assertRaises(collector.CollectionError):
                self.snapshot()


class SoloReleaseTests(unittest.TestCase):
    def setUp(self):
        patch = mock.patch.object(collector, "SOLO_REPOSITORY", "example/project")
        patch.start()
        self.addCleanup(patch.stop)
        self.env, self.event = context()
        self.client = FixtureClient()
        owner = {"type": "User", "login": "example", "id": 31916850}
        self.client.repository.update(id=1456563979, owner=owner, fork=False)
        self.client.collaborators = [dict(owner, permissions={"push": True, "maintain": True, "admin": True})]
        self.reviews = self.client.protection["required_pull_request_reviews"]
        self.reviews.update(required_approving_review_count=0, dismiss_stale_reviews=False)

    def snapshot(self, before_tag=False):
        return collector.collect(self.client, self.env, self.event, SHA, {"version": "1.2.3"}, before_tag=before_tag)

    def actions_checkout(self):
        self.client.repository.update(private=False, permissions={"pull": False})
        self.env.update(GITHUB_ACTIONS="true", GITHUB_REPOSITORY_ID="1456563979",
                        GITHUB_WORKFLOW_SHA=SHA, GITHUB_WORKFLOW_REF=(
                            "example/project/.github/workflows/docker-publish.yml@" + self.env["GITHUB_REF"]))

    def test_actions_read_proof_requires_the_exact_dispatch_and_two_tree_reads(self):
        with mock.patch.object(collector.subprocess, "run") as git:
            git.return_value.stdout = TREE
            self.actions_checkout()
            self.assertTrue(release_gate.evaluate(self.snapshot())["eligible"])
            self.env["GITHUB_REF"] = self.event["ref"] = "refs/heads/main"
            self.event["inputs"]["action"] = "validate"
            self.client.tags = []
            self.actions_checkout()
            self.assertTrue(release_gate.check_candidate(self.snapshot(True))["ready_for_tag"])
            self.assertEqual(self.client.calls.count((REPO + "/git/commits/" + SHA, None)), 4)
            git.side_effect = [mock.Mock(stdout=TREE), mock.Mock(stdout=TAG_SHA)]
            with self.assertRaisesRegex(collector.CollectionError, "invalid_commit_tree"):
                self.snapshot(True)

    def test_false_pull_outside_actions_and_invalid_role_or_identity_still_fail(self):
        self.actions_checkout()
        with mock.patch.object(collector.subprocess, "run") as git:
            for key, value in (("GITHUB_ACTIONS", "false"), ("GITHUB_REPOSITORY_ID", "123"),
                               ("GITHUB_WORKFLOW_SHA", TAG_SHA), ("GITHUB_EVENT_NAME", "push"),
                               ("GITHUB_WORKFLOW_REF", "example/project/.github/workflows/ci.yml@refs/tags/v1.2.3"),
                               ("GITHUB_WORKFLOW_REF", "example/project/.github/workflows/docker-publish.yml@refs/heads/main")):
                with self.subTest(key=key), mock.patch.dict(self.env, {key: value}):
                    with self.assertRaises(collector.CollectionError):
                        self.snapshot()
            for fields in ({"fork": True}, {"private": True}, {"id": 2},
                           *({"permissions": v} for v in (None, {}, {"pull": 0}, {"pull": "false"}))):
                with self.subTest(fields=fields), mock.patch.dict(self.client.repository, fields):
                    with self.assertRaises(collector.CollectionError):
                        self.snapshot()
            git.assert_not_called()

    def test_contents_probe_checks_the_actual_tree_even_when_pull_is_true(self):
        self.actions_checkout()
        self.client.repository['permissions']['pull'] = True
        with mock.patch.object(collector.subprocess, 'run') as git:
            git.return_value.stdout = TREE
            collector.check_contents(self.client, self.env, SHA)
            self.assertEqual(self.client.calls, [(REPO, None), (REPO + '/git/commits/' + SHA, None)])
            git.return_value.stdout = TAG_SHA
            with self.assertRaisesRegex(collector.CollectionError, 'invalid_commit_tree'):
                collector.check_contents(self.client, self.env, SHA)
            for fields in ({'GITHUB_REPOSITORY': 'other/project'}, {'GITHUB_SHA': TAG_SHA}):
                with mock.patch.dict(self.env, fields), self.assertRaises(collector.CollectionError):
                    collector.check_contents(self.client, self.env, SHA)

    def test_omitted_permissions_require_reading_the_checked_out_commit_twice(self):
        del self.client.repository["permissions"]
        self.client.repository["private"] = False
        with mock.patch.object(collector.subprocess, "run") as git:
            git.return_value.stdout = TREE + "\n"
            self.assertTrue(release_gate.evaluate(self.snapshot())["eligible"])
            self.env["GITHUB_REF"] = self.event["ref"] = "refs/heads/main"
            self.event["inputs"]["action"] = "validate"
            self.client.tags = []
            self.assertTrue(release_gate.check_candidate(self.snapshot(True))["ready_for_tag"])
            self.assertEqual(self.client.calls.count((REPO + "/git/commits/" + SHA, None)), 4)
            self.assertEqual(git.call_args.args[0], ["git", "rev-parse", "--verify", SHA + "^{tree}"])

    def test_omitted_permissions_reject_incomplete_or_changed_proof(self):
        del self.client.repository["permissions"]
        with mock.patch.object(collector.subprocess, "run") as git:
            git.return_value.stdout = TREE
            for fields in ({}, {"private": True}, {"private": False, "id": 2},
                           *({"private": False, "permissions": value} for value in
                             (None, {}, {"pull": 1}, {"pull": False}))):
                with self.subTest(fields=fields), mock.patch.dict(self.client.repository, fields):
                    with self.assertRaises(collector.CollectionError):
                        self.snapshot()
            git.assert_not_called()
            self.client.repository["private"] = False
            for commit in (None, {}, {"sha": TAG_SHA, "tree": {"sha": TREE}}, {"sha": SHA},
                           {"sha": SHA, "tree": {}}, {"sha": SHA, "tree": {"sha": TAG_SHA}}):
                with self.subTest(commit=commit), mock.patch.object(self.client, "commit", commit):
                    with self.assertRaises(collector.CollectionError):
                        self.snapshot()
            git.side_effect = [mock.Mock(stdout=TREE), mock.Mock(stdout=TAG_SHA)]
            with self.assertRaises(collector.CollectionError):
                self.snapshot()

    def test_owner_only_is_verified_twice_and_never_waives_pull_or_bypass_checks(self):
        del self.reviews["bypass_pull_request_allowances"]
        self.client.branch_allowances = mock.Mock(return_value=personal_rules()["data"]["repository"])
        self.assertTrue(release_gate.evaluate(self.snapshot())["eligible"])
        self.assertEqual(self.client.branch_allowances.call_count, 2)
        self.assertEqual(self.client.calls.count((REPO + "/collaborators", {"affiliation": "all"})), 2)
        self.assertEqual(self.client.calls.count((REPO + "/commits/" + SHA + "/pulls", None)), 2)
        self.reviews["bypass_pull_request_allowances"] = {"users": [1], "teams": [], "apps": []}
        with self.assertRaises(collector.CollectionError):
            self.snapshot()
        del self.client.protection["required_pull_request_reviews"]
        with self.assertRaises(collector.CollectionError):
            self.snapshot()

    def test_solo_mode_is_not_inherited_by_other_repositories_or_owners(self):
        repo = self.client.repository
        owner = repo["owner"]
        for target, field, value in ((repo, "id", 2), (repo, "fork", True), (repo, "owner", None),
                                     (owner, "type", "Organization"), (owner, "login", "other"), (owner, "id", 2)):
            with self.subTest(field=field), mock.patch.dict(target, {field: value}):
                with self.assertRaisesRegex(collector.CollectionError, "invalid_solo_repository"):
                    self.snapshot()
        with mock.patch.object(collector, "SOLO_REPOSITORY", "example/other"):
            with self.assertRaisesRegex(collector.CollectionError, "invalid_solo_repository"):
                self.snapshot()

    def test_missing_ambiguous_or_additional_writers_block_release(self):
        owner, = self.client.collaborators
        reader = {"id": 3, "login": "reviewer", "permissions": {"push": False, "maintain": False, "admin": False}}
        self.client.collaborators.append(reader)
        self.snapshot()
        for group in ([], [reader], [owner, owner], [None], [dict(owner, login="other")],
                      [dict(owner, permissions={"push": True})], [owner, dict(reader, permissions={"push": 0})],
                      *([owner, dict(reader, permissions={**reader["permissions"], key: True})]
                        for key in ("push", "maintain", "admin"))):
            with self.subTest(group=group), mock.patch.object(self.client, "collaborators", group):
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()

    def test_no_fallback_if_access_or_pr_changes_mid_collection(self):
        original = self.client.pages
        for suffix in ("/collaborators", "/pulls"):
            calls = 0
            def pages(path, params=None, key=None):
                nonlocal calls
                if path.endswith(suffix):
                    calls += 1
                    if calls == 2:
                        return []
                return original(path, params, key)
            with self.subTest(suffix=suffix), mock.patch.object(self.client, "pages", side_effect=pages):
                with self.assertRaises(collector.CollectionError):
                    self.snapshot()
                self.assertEqual(calls, 2)

    def test_only_main_validate_can_request_the_pre_tag_check(self):
        with self.assertRaises(collector.CollectionError):
            self.snapshot(before_tag=True)
        self.env["GITHUB_REF"] = self.event["ref"] = "refs/heads/main"
        self.event["inputs"]["action"] = "validate"
        with self.assertRaisesRegex(collector.CollectionError, "version_conflict"):
            self.snapshot(before_tag=True)
        self.client.tags = []
        data = self.snapshot(before_tag=True)
        self.assertTrue(release_gate.check_candidate(data)["ready_for_tag"])
        self.assertFalse(release_gate.evaluate(data)["eligible"])
        with self.assertRaises(collector.CollectionError):
            self.snapshot()
        self.event["inputs"]["action"] = "publish-image"
        with self.assertRaises(collector.CollectionError):
            self.snapshot(before_tag=True)


if __name__ == "__main__":
    unittest.main()
