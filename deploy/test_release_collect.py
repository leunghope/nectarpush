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
        self.protection = {
            "required_status_checks": {"contexts": sorted(release_gate.REQUIRED_JOBS)},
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
        if path.endswith("/actions/workflows/ci.yml/runs"):
            return copy.deepcopy(self.runs)
        if path.endswith("/jobs"):
            parts = path.split("/")
            run_id, attempt = int(parts[-4]), int(parts[-2])
            return [{"name": name, "run_id": run_id, "run_attempt": attempt,
                     "status": "completed", "conclusion": "success"}
                    for name in release_gate.REQUIRED_JOBS]
        if path.endswith("/tags"):
            return [{"name": "v1.2.3", "commit": {"sha": SHA}}]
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

    def test_protection_token_is_limited_to_the_rules_endpoint(self):
        branch = REPO + "/branches/release%2Fmain"
        paths = [REPO, branch, branch + "/protection", REPO + "/actions/runs/10",
                 "/users/example/packages/container/project/versions", branch + "/protection"]
        opener = FakeOpener([FakeResponse({}) for _ in paths])
        client = collector.GitHub("workflow", opener, protection_token="rules")
        for path in paths:
            client.get(path)
        self.assertEqual([req.get_header("Authorization") for req in opener.requests],
                         ["Bearer workflow", "Bearer workflow", "Bearer rules",
                          "Bearer workflow", "Bearer workflow", "Bearer rules"])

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
                with self.assertRaises(collector.CollectionError):
                    client.get("/test")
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


if __name__ == "__main__":
    unittest.main()
