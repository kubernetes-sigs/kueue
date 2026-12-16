#!/usr/bin/env python3

# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Unit tests for step.py."""

from __future__ import annotations

import builtins
from datetime import datetime, timedelta, timezone
from pathlib import Path
import sys
import unittest
from unittest import mock

_COORDINATOR_DIR = str(Path(__file__).resolve().parent)
if _COORDINATOR_DIR not in sys.path:
    sys.path.insert(0, _COORDINATOR_DIR)

from api import IssueComment, PullRequestRef, ReleaseContext, parse_version
from cli import AbortRelease, LocalScriptResult
import release_graph as rg
import step
from test_helpers import (
    AUTHORIZED_TEST_ACTOR,
    REPO_ROOT,
    FakeCLIHandler,
    FakeReleaseAPIHandler,
    make_ready_body,
    make_result_comment,
)


class StepTests(unittest.TestCase):
    def _make_context(self, version_str: str = "v0.20.8") -> ReleaseContext:
        v = parse_version(version_str)
        return ReleaseContext(
            version=v,
            repo="kubernetes-sigs/kueue",
            issue_number=19142,
            issue_title=f"📦 Release {v.raw}",
            issue_url="https://github.com/kubernetes-sigs/kueue/issues/19142",
        )

    def test_create_step_factory_and_step_kind_enum(self) -> None:
        cases = {
            step.StepKind.PREREQ: (step.PrereqStep, {}),
            step.StepKind.CHATOPS: (step.ChatOpsStep, {"command": "tag-release"}),
            step.StepKind.LOCAL_SCRIPT: (step.LocalScriptStep, {"command": ["./script.sh"]}),
            step.StepKind.WAIT_PR: (step.PRStep, {"pr_default_repo": "kubernetes-sigs/kueue"}),
            step.StepKind.MANUAL: (step.ManualStep, {}),
        }
        self.assertEqual(set(step.StepKind), set(cases))
        for kind, (cls, extra_meta) in cases.items():
            built = step.create_step(
                kind,
                "1",
                {"kind": kind.value, **extra_meta},
                description="Desc",
                marker="tag-release" if kind == step.StepKind.CHATOPS else None,
            )
            self.assertIsInstance(built, cls)
            self.assertEqual(built.KIND, kind.value)

        # Missing required fields fail automatically via dataclass __init__.
        with self.assertRaisesRegex(ValueError, "command"):
            step.create_step(step.StepKind.CHATOPS, "1", {"kind": "chatops"}, description="Desc")
        with self.assertRaisesRegex(ValueError, "command"):
            step.create_step(step.StepKind.LOCAL_SCRIPT, "1", {"kind": "local_script"}, description="Desc")
        with self.assertRaisesRegex(ValueError, "pr_default_repo"):
            step.create_step(step.StepKind.WAIT_PR, "1", {"kind": "wait_pr"}, description="Desc")

    def test_extract_pr_from_script_output(self) -> None:
        self.assertEqual(
            step.extract_pr_from_script_output(
                "+++ Creating PR...\nhttps://github.com/kubernetes/k8s.io/pull/7900\n",
                "kubernetes/k8s.io",
            ),
            PullRequestRef("kubernetes/k8s.io", 7900),
        )
        self.assertEqual(
            step.extract_pr_from_script_output(
                "+++ Reusing existing open PR #19255 (Prepare release v0.20.8); skipping gh pr create.\n",
                "kubernetes-sigs/kueue",
            ),
            PullRequestRef("kubernetes-sigs/kueue", 19255),
        )
        # Later reuse line wins over an earlier unrelated PR URL.
        self.assertEqual(
            step.extract_pr_from_script_output(
                "See https://github.com/kubernetes-sigs/kueue/pull/100\n"
                "+++ Reusing existing open PR #19255 (Prepare release v0.20.8); skipping gh pr create.\n",
                "kubernetes-sigs/kueue",
            ),
            PullRequestRef("kubernetes-sigs/kueue", 19255),
        )
        # Multiple PR URLs in stdout select the last valid PR URL.
        self.assertEqual(
            step.extract_pr_from_script_output(
                "Base: https://github.com/kubernetes-sigs/kueue/pull/101\n"
                "Created: https://github.com/kubernetes/k8s.io/pull/7999\n",
                "kubernetes-sigs/kueue",
            ),
            PullRequestRef("kubernetes/k8s.io", 7999),
        )
        # Invalid dot-segment repo URLs are ignored.
        self.assertIsNone(
            step.extract_pr_from_script_output(
                "https://github.com/../evil/pull/1\n",
                "kubernetes-sigs/kueue",
            )
        )
        self.assertIsNone(step.extract_pr_from_script_output("no pr here\n", "kubernetes-sigs/kueue"))

    def test_closed_pr_retry_allows_entering_replacement_pr(self) -> None:
        ctx = self._make_context()
        graph = rg.build_release_graph(make_ready_body(patch=True), ctx.version)
        api = FakeReleaseAPIHandler(body=make_ready_body(patch=True))
        api.pr_states[("kubernetes/k8s.io", 8001)] = ["CLOSED"]
        api.pr_states[("kubernetes/k8s.io", 8002)] = ["OPEN", "MERGED"]

        cli = FakeCLIHandler(
            failure_actions=["retry"],
            pr_inputs=[PullRequestRef("kubernetes/k8s.io", 8002)],
        )
        pr_step = graph["8.2.2"]
        assert isinstance(pr_step, step.PRStep)
        handle, pr = pr_step.execute(
            ctx,
            api=api,
            cli=cli,
            step_prs={"8.2.1": PullRequestRef("kubernetes/k8s.io", 8001)},
        )
        self.assertIsNone(pr)
        assert handle is not None
        self.assertEqual(handle.pr, PullRequestRef("kubernetes/k8s.io", 8002))
        self.assertEqual(handle.check(api=api)[0], "done")

    def test_chatops_ignores_unrelated_authorization_failure_comment(self) -> None:
        ctx = self._make_context()
        graph = rg.build_release_graph(make_ready_body(patch=True), ctx.version)
        step_8_1 = graph["8.1"]
        assert isinstance(step_8_1, step.ChatOpsStep)
        api = FakeReleaseAPIHandler(body=make_ready_body(patch=True), auto_complete_commands=False)
        cli = FakeCLIHandler()
        t0 = datetime(2026, 11, 23, 10, 0, 0, tzinfo=timezone.utc)
        api.clock = t0
        handle, _ = step_8_1.execute(ctx, api=api, cli=cli, now=t0)
        assert handle is not None
        api.active_workflow_runs = ["999"]

        api.issue_comments.append(
            make_result_comment(
                api.next_comment_id(),
                command="sync-release-notes",
                message="❌ Failed sync.",
                result="fail",
                created_at=t0 + timedelta(seconds=10),
            )
        )
        status, _ = handle.check(ctx=ctx, api=api, cli=cli, now=t0 + timedelta(seconds=15))
        self.assertEqual(status, "pending")

        # Unauthorized result for the SAME command is ignored so strangers cannot poison active runs.
        api.issue_comments.append(
            make_result_comment(
                api.next_comment_id(),
                command="create-draft-release",
                message="❌ Actor stranger is not authorized.",
                result="unauthorized",
                created_at=t0 + timedelta(seconds=18),
            )
        )
        status, _ = handle.check(ctx=ctx, api=api, cli=cli, now=t0 + timedelta(seconds=19))
        self.assertEqual(status, "pending")

        # Authorized failure (result="fail") for this command fails immediately.
        api.issue_comments.append(
            make_result_comment(
                api.next_comment_id(),
                command="create-draft-release",
                message="❌ Release already published.",
                result="fail",
                created_at=t0 + timedelta(seconds=20),
            )
        )
        status, detail = handle.check(ctx=ctx, api=api, cli=cli, now=t0 + timedelta(seconds=25))
        self.assertEqual(status, "failed")
        self.assertIn("already published", detail or "")

    def test_publish_release_reconciles_already_published_tag(self) -> None:
        ctx = self._make_context()
        graph = rg.build_release_graph(make_ready_body(patch=True), ctx.version)
        step_9 = graph["9"]
        assert isinstance(step_9, step.ChatOpsStep)
        now = datetime(2026, 11, 23, 10, 0, 0, tzinfo=timezone.utc)

        api_pub = FakeReleaseAPIHandler(body=make_ready_body(patch=True), published_tags=["v0.20.8"])
        cli_pub = FakeCLIHandler()
        self.assertEqual(step_9.execute(ctx, api=api_pub, cli=cli_pub, now=now), (None, None))
        self.assertIsNone(step_9.retry(ctx, api=api_pub, cli=cli_pub, now=now))
        self.assertEqual(api_pub.comments_posted, [])

        api_draft = FakeReleaseAPIHandler(body=make_ready_body(patch=True), published_tags=["v0.20.7"])
        cli_draft = FakeCLIHandler()
        handle = step_9.retry(ctx, api=api_draft, cli=cli_draft, now=now)
        self.assertIsNotNone(handle)
        self.assertEqual(api_draft.comments_posted, ["/publish-release"])

    def test_chatops_option_a_active_runs_warn_and_timeout(self) -> None:
        ctx = self._make_context()
        graph = rg.build_release_graph(make_ready_body(patch=True), ctx.version)
        wait_prod = graph["8.2.3"]
        assert isinstance(wait_prod, step.ChatOpsStep)
        api = FakeReleaseAPIHandler(body=make_ready_body(patch=True), auto_complete_commands=False)
        cli = FakeCLIHandler()
        t0 = datetime(2026, 11, 23, 10, 0, 0, tzinfo=timezone.utc)
        api.clock = t0
        handle, _ = wait_prod.execute(ctx, api=api, cli=cli, now=t0)
        assert handle is not None and handle.trigger_time is not None
        t_start = handle.trigger_time

        status, _ = handle.check(ctx=ctx, api=api, cli=cli, now=t_start + timedelta(seconds=60))
        self.assertEqual(status, "pending")
        self.assertEqual(cli.warnings, [])

        status, _ = handle.check(ctx=ctx, api=api, cli=cli, now=t_start + timedelta(seconds=90))
        self.assertEqual(status, "pending")
        self.assertEqual(len(cli.warnings), 1)
        self.assertIn("⚠️ Step [8.2.3]", cli.warnings[0])

        status, _ = handle.check(ctx=ctx, api=api, cli=cli, now=t_start + timedelta(seconds=120))
        self.assertEqual(status, "pending")
        self.assertEqual(len(cli.warnings), 1)

        api.active_workflow_runs = ["5555"]
        status, _ = handle.check(ctx=ctx, api=api, cli=cli, now=t_start + timedelta(minutes=17))
        self.assertEqual(status, "pending")

        api.active_workflow_runs = []
        status, detail = handle.check(ctx=ctx, api=api, cli=cli, now=t_start + timedelta(minutes=20))
        self.assertEqual(status, "failed")
        self.assertIn("Timed out", detail or "")

    def test_chatops_attaches_to_pending_comment_and_respects_priority(self) -> None:
        ctx = self._make_context()
        graph = rg.build_release_graph(make_ready_body(patch=True), ctx.version)
        step_6 = graph["6"]
        assert isinstance(step_6, step.ChatOpsStep)
        t0 = datetime(2026, 11, 23, 10, 0, 5, tzinfo=timezone.utc)

        api = FakeReleaseAPIHandler(body=make_ready_body(patch=True), auto_complete_commands=False)
        api.issue_comments = [
            IssueComment(id=1, body="/sync-release-notes\n/tag-release", created_at=t0, author=AUTHORIZED_TEST_ACTOR)
        ]
        cli = FakeCLIHandler()
        step_6.execute(ctx, api=api, cli=cli, now=t0 + timedelta(seconds=5))
        self.assertEqual(api.comments_posted, ["/tag-release"])

        api2 = FakeReleaseAPIHandler(body=make_ready_body(patch=True), auto_complete_commands=False)
        api2.issue_comments = [IssueComment(id=2, body="/tag-release", created_at=t0, author=AUTHORIZED_TEST_ACTOR)]
        handle, _ = step_6.execute(ctx, api=api2, cli=cli, now=t0 + timedelta(seconds=5))
        self.assertEqual(api2.comments_posted, [])
        assert handle is not None
        self.assertEqual(handle.check(ctx=ctx, api=api2, cli=cli, now=t0 + timedelta(seconds=10))[0], "pending")

        # Untagged bot validation-failure comment is ignored (H1: no cross-command poisoning).
        api2.issue_comments.append(
            IssueComment(
                id=3,
                body="❌ Missing required automation actions/scripts.\nSee the [failed workflow run](https://github.com/kubernetes-sigs/kueue/actions/runs/999) for details.",
                created_at=t0 + timedelta(seconds=15),
                author="github-actions[bot]",
            )
        )
        self.assertEqual(handle.check(ctx=ctx, api=api2, cli=cli, now=t0 + timedelta(seconds=20))[0], "pending")

        # Tagged result="fail" for this command fails immediately.
        api2.issue_comments.append(
            make_result_comment(
                4,
                "tag-release",
                "❌ Tag creation failed.",
                result="fail",
                created_at=t0 + timedelta(seconds=25),
            )
        )
        status, detail = handle.check(ctx=ctx, api=api2, cli=cli, now=t0 + timedelta(seconds=30))
        self.assertEqual(status, "failed")
        self.assertIn("Tag creation failed", detail or "")

    def test_chatops_draft_release_succeeded_but_report_success_failed(self) -> None:
        ctx = self._make_context()
        graph = rg.build_release_graph(make_ready_body(patch=True), ctx.version)
        draft_step = graph["8.1"]
        assert isinstance(draft_step, step.ChatOpsStep)
        api = FakeReleaseAPIHandler(body=make_ready_body(patch=True), auto_complete_commands=False)
        cli = FakeCLIHandler()
        t0 = datetime(2026, 11, 23, 10, 0, 0, tzinfo=timezone.utc)
        api.clock = t0
        handle, _ = draft_step.execute(ctx, api=api, cli=cli, now=t0)
        assert handle is not None
        api.issue_comments.append(
            make_result_comment(
                api.next_comment_id(),
                "create-draft-release",
                "✅ Created draft release `v0.20.8`, but failed to report success. "
                "See the [failed workflow run](https://github.com/kubernetes-sigs/kueue/actions/runs/888) for details.",
                result="fail",
                created_at=t0 + timedelta(seconds=30),
            )
        )
        status, detail = handle.check(ctx=ctx, api=api, cli=cli, now=t0 + timedelta(seconds=35))
        self.assertEqual(status, "failed")
        self.assertIn("failed to report success", detail or "")

    def test_step_execute_varargs_validation_and_parent_pr_lookup(self) -> None:
        ctx = self._make_context()
        graph = rg.build_release_graph(make_ready_body(patch=True), ctx.version)
        api = FakeReleaseAPIHandler(body=make_ready_body(patch=True))
        cli = FakeCLIHandler(pr_inputs=[PullRequestRef("kubernetes-sigs/kueue", 19999)])

        with self.assertRaises(TypeError):
            graph["6"].execute(ctx)
        with self.assertRaises(TypeError):
            graph["5.1"].execute(ctx, cli=cli)
        with self.assertRaises(TypeError):
            graph["5.2"].execute(ctx, api=api, cli=cli)

        api.pr_states[("kubernetes-sigs/kueue", 19111)] = ["OPEN"]
        api.pr_states[("kubernetes-sigs/kueue", 19222)] = ["OPEN"]
        api.pr_states[("kubernetes-sigs/kueue", 19999)] = ["OPEN"]

        h_parent, _ = graph["5.2"].execute(
            ctx,
            api=api,
            cli=cli,
            step_prs={"5.1": PullRequestRef("kubernetes-sigs/kueue", 19111)},
            unrelated_extra="ignored",
        )
        assert isinstance(h_parent, step.PRHandle)
        self.assertEqual(h_parent.pr.number, 19111)

        h_own, _ = graph["5.2"].execute(
            ctx,
            api=api,
            cli=cli,
            step_prs={
                "5.1": PullRequestRef("kubernetes-sigs/kueue", 19111),
                "5.2": PullRequestRef("kubernetes-sigs/kueue", 19222),
            },
        )
        assert isinstance(h_own, step.PRHandle)
        self.assertEqual(h_own.pr.number, 19222)

        h_prompted, _ = graph["5.2"].execute(ctx, api=api, cli=cli, step_prs={})
        assert isinstance(h_prompted, step.PRHandle)
        self.assertEqual(h_prompted.pr.number, 19999)

    def test_validate_author_rejects_spoofed_bot_and_unauthorized_human_comments(self) -> None:
        self.assertTrue(step.validate_author("github-actions[bot]", allow_bot=True))
        self.assertFalse(step.validate_author(AUTHORIZED_TEST_ACTOR, allow_bot=True))
        self.assertTrue(step.validate_author(AUTHORIZED_TEST_ACTOR, allow_human=True))
        self.assertTrue(step.validate_author(AUTHORIZED_TEST_ACTOR.upper(), allow_human=True))
        self.assertTrue(step.validate_author("Alice", allow_human=True, authorized_humans=("alice",)))
        self.assertFalse(step.validate_author("untrusted-user", allow_human=True))
        self.assertTrue(step.validate_author("github-actions[bot]", allow_bot=True, allow_human=True))
        self.assertTrue(step.validate_author(AUTHORIZED_TEST_ACTOR, allow_bot=True, allow_human=True))
        self.assertFalse(step.validate_author("untrusted-user", allow_bot=True, allow_human=True))

        # Sync check: AUTHORIZED_RELEASE_ALIASES matches release-utils.yml bidirectionally.
        import re
        import yaml

        workflow = yaml.safe_load((REPO_ROOT / ".github" / "workflows" / "release-utils.yml").read_text(encoding="utf-8"))
        parse_step = next(s for s in workflow["jobs"]["authorize"]["steps"] if s.get("id") == "parse")
        workflow_aliases = tuple(re.findall(r"--alias\s+([A-Za-z0-9_-]+)", parse_step["run"]))
        self.assertEqual(set(step.AUTHORIZED_RELEASE_ALIASES), set(workflow_aliases))

        ctx = self._make_context()
        graph = rg.build_release_graph(make_ready_body(patch=True), ctx.version)
        step_6 = graph["6"]
        assert isinstance(step_6, step.ChatOpsStep)
        t0 = datetime(2026, 11, 23, 10, 0, 0, tzinfo=timezone.utc)

        # Unauthorized human /tag-release is ignored by find_pending_command_comment.
        comments = [
            IssueComment(id=1, body="/tag-release", created_at=t0, author="untrusted-user"),
        ]
        self.assertIsNone(step.find_pending_command_comment(comments, "tag-release"))

        # Spoofed result comment and untagged failure comments (human or bot) are ignored.
        spoofed_ok = make_result_comment(2, "tag-release", "✅ Fake success", author="untrusted-user")
        human_fail = IssueComment(
            id=3,
            body="❌ See https://github.com/kubernetes-sigs/kueue/actions/runs/123",
            created_at=t0 + timedelta(seconds=10),
            author=AUTHORIZED_TEST_ACTOR,
        )
        untagged_bot_fail = IssueComment(
            id=4,
            body="❌ Automation actions validation failed.\nSee https://github.com/kubernetes-sigs/kueue/actions/runs/456",
            created_at=t0 + timedelta(seconds=11),
            author="github-actions[bot]",
        )
        self.assertIsNone(step.parse_result_comment(spoofed_ok))
        self.assertIsNone(step.find_command_result_comment([spoofed_ok, human_fail, untagged_bot_fail], "tag-release"))
        self.assertFalse(step.command_succeeded_in_comments([spoofed_ok], step_6))

    def test_command_succeeded_uses_latest_run_and_krew_skipped_succeeds(self) -> None:
        ctx = self._make_context()
        graph = rg.build_release_graph(make_ready_body(patch=True), ctx.version)
        step_6 = graph["6"]
        step_10 = graph["10"]
        assert isinstance(step_6, step.ChatOpsStep)
        assert isinstance(step_10, step.ChatOpsStep)
        t0 = datetime(2026, 11, 23, 10, 0, 0, tzinfo=timezone.utc)

        # Prior success followed by a newer authorized trigger -> latest run has NOT succeeded.
        comments = [
            make_result_comment(1, "tag-release", "✅ Tagged", created_at=t0),
            IssueComment(id=2, body="/tag-release", created_at=t0 + timedelta(seconds=5), author=AUTHORIZED_TEST_ACTOR),
        ]
        self.assertFalse(step.command_succeeded_in_comments(comments, step_6))

        # Unauthorized human commenting /tag-release + bot unauthorized reply do NOT invalidate prior success.
        comments_unauth = [
            make_result_comment(1, "tag-release", "✅ Tagged", result="success", created_at=t0),
            IssueComment(id=2, body="/tag-release", created_at=t0 + timedelta(seconds=5), author="stranger"),
            make_result_comment(
                3,
                "tag-release",
                "❌ Actor stranger is not authorized.",
                result="unauthorized",
                created_at=t0 + timedelta(seconds=6),
            ),
        ]
        self.assertTrue(step.command_succeeded_in_comments(comments_unauth, step_6))

        # Bot unauthorized reply also does NOT clear a pending authorized trigger comment.
        pending_with_unauth = [
            IssueComment(id=10, body="/tag-release", created_at=t0, author=AUTHORIZED_TEST_ACTOR),
            IssueComment(id=11, body="/tag-release", created_at=t0 + timedelta(seconds=2), author="stranger"),
            make_result_comment(
                12,
                "tag-release",
                "❌ Actor stranger is not authorized.",
                result="unauthorized",
                created_at=t0 + timedelta(seconds=3),
            ),
        ]
        pending = step.find_pending_command_comment(pending_with_unauth, "tag-release")
        self.assertIsNotNone(pending)
        assert pending is not None
        self.assertEqual(pending.id, 10)

        # Latest non-unauthorized result determines state: fail after success -> False; success after fail -> True.
        self.assertFalse(
            step.command_succeeded_in_comments(
                [
                    make_result_comment(1, "tag-release", "✅ Tagged", result="success", created_at=t0),
                    make_result_comment(2, "tag-release", "❌ Failed", result="fail", created_at=t0 + timedelta(seconds=5)),
                ],
                step_6,
            )
        )
        self.assertTrue(
            step.command_succeeded_in_comments(
                [
                    make_result_comment(1, "tag-release", "❌ Failed", result="fail", created_at=t0),
                    make_result_comment(2, "tag-release", "✅ Tagged", result="success", created_at=t0 + timedelta(seconds=5)),
                ],
                step_6,
            )
        )

        # Step [10] accepts "⚠️ Skipped" with result="success".
        krew_skip = [make_result_comment(3, "update-krew-index", "⚠️ Skipped: not latest", result="success", created_at=t0)]
        self.assertTrue(step.command_succeeded_in_comments(krew_skip, step_10))

    def test_pr_step_recovers_from_http_404_typo(self) -> None:
        ctx = self._make_context()
        graph = rg.build_release_graph(make_ready_body(patch=True), ctx.version)
        pr_step = graph["5.2"]
        assert isinstance(pr_step, step.PRStep)

        api = FakeReleaseAPIHandler(body=make_ready_body(patch=True))
        orig_get_pr = api.get_pr_state

        def get_pr_with_404(pr: PullRequestRef) -> tuple[str, str]:
            if pr.number == 999999:
                raise RuntimeError("GitHub API GET ... failed (HTTP 404): Not Found")
            return orig_get_pr(pr)

        api.get_pr_state = get_pr_with_404  # type: ignore[method-assign]
        api.pr_states[("kubernetes-sigs/kueue", 19201)] = ["OPEN"]
        cli = FakeCLIHandler(pr_inputs=[PullRequestRef("kubernetes-sigs/kueue", 19201)])

        handle, _ = pr_step.execute(
            ctx,
            api=api,
            cli=cli,
            step_prs={"5.1": PullRequestRef("kubernetes-sigs/kueue", 999999)},
        )
        assert isinstance(handle, step.PRHandle)
        self.assertEqual(handle.pr, PullRequestRef("kubernetes-sigs/kueue", 19201))
        self.assertTrue(any("HTTP 404" in w for w in cli.warnings))

    def test_chatops_strict_result_protocol_and_comment_filtering(self) -> None:
        ctx = self._make_context()
        graph = rg.build_release_graph(make_ready_body(patch=True), ctx.version)
        step_7 = graph["7"]
        step_10 = graph["10"]
        assert isinstance(step_7, step.ChatOpsStep)
        assert isinstance(step_10, step.ChatOpsStep)
        t0 = datetime(2026, 11, 23, 10, 0, 0, tzinfo=timezone.utc)
        cli = FakeCLIHandler()

        api = FakeReleaseAPIHandler(body=make_ready_body(patch=True), auto_complete_commands=False)
        api.clock = t0
        handle_7, _ = step_7.execute(ctx, api=api, cli=cli, now=t0)
        assert handle_7 is not None and handle_7.trigger_comment is not None

        # Stale bot comment, untagged bot comments (even with ❌ + run URL), unauthorized,
        # and empty result="" comments (even with ✅ / ❌ / ### Images Ready) are all ignored.
        api.issue_comments.insert(
            0,
            make_result_comment(
                handle_7.trigger_comment.id - 1,
                "wait-for-images",
                "✅ Stale prior success",
                created_at=t0 - timedelta(seconds=5),
            ),
        )
        ignored_comments = [
            IssueComment(
                id=api.next_comment_id(),
                body="✅ Looks good (no marker tag)",
                created_at=t0 + timedelta(seconds=5),
                author="github-actions[bot]",
            ),
            IssueComment(
                id=api.next_comment_id(),
                body="❌ Validation failed\nSee https://github.com/kubernetes-sigs/kueue/actions/runs/999",
                created_at=t0 + timedelta(seconds=6),
                author="github-actions[bot]",
            ),
            make_result_comment(
                api.next_comment_id(),
                "wait-for-images",
                "❌ Actor stranger is not authorized.",
                result="unauthorized",
                created_at=t0 + timedelta(seconds=7),
            ),
            make_result_comment(
                api.next_comment_id(),
                "wait-for-images",
                "✅ Step started\n❌ Image digest missing\n### Images Ready",
                result="",
                created_at=t0 + timedelta(seconds=8),
            ),
        ]
        api.issue_comments.extend(ignored_comments)
        self.assertEqual(handle_7.check(ctx=ctx, api=api, cli=cli, now=t0 + timedelta(seconds=9))[0], "pending")
        self.assertIsNotNone(step.find_pending_command_comment(api.issue_comments, "wait-for-images"))
        self.assertFalse(step.command_succeeded_in_comments(api.issue_comments, step_7))

        # Only explicit result="fail" or result="success" transitions state.
        api.issue_comments.append(
            make_result_comment(
                api.next_comment_id(),
                "wait-for-images",
                "❌ Image digest missing",
                result="fail",
                created_at=t0 + timedelta(seconds=10),
            )
        )
        self.assertEqual(handle_7.check(ctx=ctx, api=api, cli=cli, now=t0 + timedelta(seconds=11))[0], "failed")

        api.issue_comments.append(
            make_result_comment(
                api.next_comment_id(),
                "wait-for-images",
                "### Images Ready\nAll digests verified.",
                result="success",
                created_at=t0 + timedelta(seconds=12),
            )
        )
        self.assertEqual(handle_7.check(ctx=ctx, api=api, cli=cli, now=t0 + timedelta(seconds=13))[0], "done")

        # Empty result="" on step [10] is ignored even with "⚠️ Skipped"; result="success" succeeds.
        api_10 = FakeReleaseAPIHandler(body=make_ready_body(patch=True), auto_complete_commands=False)
        api_10.clock = t0
        handle_10, _ = step_10.execute(ctx, api=api_10, cli=cli, now=t0)
        assert handle_10 is not None
        api_10.issue_comments.append(
            make_result_comment(
                api_10.next_comment_id(),
                "update-krew-index",
                "⚠️ Skipped: not latest version",
                result="",
                created_at=t0 + timedelta(seconds=10),
            )
        )
        self.assertEqual(handle_10.check(ctx=ctx, api=api_10, cli=cli, now=t0 + timedelta(seconds=11))[0], "pending")
        api_10.issue_comments.append(
            make_result_comment(
                api_10.next_comment_id(),
                "update-krew-index",
                "⚠️ Skipped: not latest version",
                result="success",
                created_at=t0 + timedelta(seconds=12),
            )
        )
        self.assertEqual(handle_10.check(ctx=ctx, api=api_10, cli=cli, now=t0 + timedelta(seconds=13))[0], "done")

        # id=0 timestamp fallback ignores earlier/missing created_at and matches >= trigger_time.
        trigger_zero = IssueComment(id=0, body="/wait-for-images", created_at=t0, author=AUTHORIZED_TEST_ACTOR)
        earlier = make_result_comment(0, "wait-for-images", "✅ Early", created_at=t0 - timedelta(seconds=1))
        no_time = IssueComment(
            id=0,
            body='✅ No time\n<!-- release-result command="wait-for-images" result="success" -->',
            created_at=None,
            author="github-actions[bot]",
        )
        at_time = make_result_comment(0, "wait-for-images", "✅ On time", created_at=t0)
        self.assertIsNone(
            step.find_command_result_comment(
                [earlier, no_time], "wait-for-images", after_comment=trigger_zero, after_time=t0
            )
        )
        found = step.find_command_result_comment(
            [earlier, no_time, at_time], "wait-for-images", after_comment=trigger_zero, after_time=t0
        )
        self.assertIsNotNone(found)
        assert found is not None
        self.assertEqual(found.comment, at_time)

    def test_chatops_clock_skew_local_delta_and_midrun_skip(self) -> None:
        ctx = self._make_context()
        graph = rg.build_release_graph(make_ready_body(patch=True), ctx.version)
        step_6 = graph["6"]
        assert isinstance(step_6, step.ChatOpsStep)
        t0 = datetime(2026, 11, 23, 10, 0, 0, tzinfo=timezone.utc)
        cli = FakeCLIHandler()

        # H2: Server created_at 10 minutes behind local clock does NOT cause premature timeout.
        api = FakeReleaseAPIHandler(body=make_ready_body(patch=True), auto_complete_commands=False)
        api.clock = t0 - timedelta(minutes=10)
        handle, _ = step_6.execute(ctx, api=api, cli=cli, now=t0)
        assert handle is not None
        self.assertEqual(handle._last_check_time, t0)
        status, _ = handle.check(ctx=ctx, api=api, cli=cli, now=t0 + timedelta(seconds=30))
        self.assertEqual(status, "pending")
        self.assertEqual(handle.unlogged_elapsed_seconds, 30.0)
        self.assertEqual(cli.warnings, [])

        # Resuming a pre-existing pending comment still uses trigger_time on first check.
        api_resume = FakeReleaseAPIHandler(body=make_ready_body(patch=True), auto_complete_commands=False)
        api_resume.issue_comments.append(
            IssueComment(
                id=50,
                body="/tag-release",
                created_at=t0 - timedelta(seconds=120),
                author=AUTHORIZED_TEST_ACTOR,
            )
        )
        resumed_handle, _ = step_6.execute(ctx, api=api_resume, cli=cli, now=t0)
        assert resumed_handle is not None
        self.assertIsNone(resumed_handle._last_check_time)
        status_resume, _ = resumed_handle.check(ctx=ctx, api=api_resume, cli=cli, now=t0)
        self.assertEqual(status_resume, "pending")
        self.assertEqual(resumed_handle.unlogged_elapsed_seconds, 120.0)

        # H7: ChatOpsStep.execute() skips without reposting if command already succeeded mid-run.
        api_done = FakeReleaseAPIHandler(body=make_ready_body(patch=True), auto_complete_commands=False)
        api_done.issue_comments.append(
            make_result_comment(60, "tag-release", "✅ Tagged", result="success", created_at=t0)
        )
        done_handle, done_pr = step_6.execute(ctx, api=api_done, cli=cli, now=t0)
        self.assertIsNone(done_handle)
        self.assertIsNone(done_pr)
        self.assertEqual(api_done.comments_posted, [])

    def test_local_script_disallowed_falls_back_to_manual_pr_prompt(self) -> None:
        ctx = self._make_context()
        graph = rg.build_release_graph(make_ready_body(patch=True), ctx.version)
        script_step = graph["5.1"]
        pr_step = graph["5.2"]
        assert isinstance(script_step, step.LocalScriptStep)
        assert isinstance(pr_step, step.PRStep)

        api = FakeReleaseAPIHandler(body=make_ready_body(patch=True))
        api.pr_states[("kubernetes-sigs/kueue", 19555)] = ["OPEN"]
        cli = FakeCLIHandler(
            run_script_fn=lambda _cmd, _env: LocalScriptResult(returncode=1, stdout="", disallowed=True),
            pr_inputs=[PullRequestRef("kubernetes-sigs/kueue", 19555)],
        )

        handle, produced_pr = script_step.execute(ctx, cli=cli, github_user=AUTHORIZED_TEST_ACTOR)
        self.assertIsNone(handle)
        self.assertIsNone(produced_pr)
        self.assertFalse(any("FAILED" in msg or "completed" in msg for msg in cli.messages))

        pr_handle, _ = pr_step.execute(ctx, api=api, cli=cli, step_prs={})
        assert isinstance(pr_handle, step.PRHandle)
        self.assertEqual(pr_handle.pr, PullRequestRef("kubernetes-sigs/kueue", 19555))

    def test_chatops_other_active_first_poll_and_retry_short_circuit(self) -> None:
        ctx = self._make_context()
        graph = rg.build_release_graph(make_ready_body(patch=True), ctx.version)
        step_8_2_3 = graph["8.2.3"]
        assert isinstance(step_8_2_3, step.ChatOpsStep)
        api = FakeReleaseAPIHandler(body=make_ready_body(patch=True), auto_complete_commands=False)
        cli = FakeCLIHandler()
        t0 = datetime(2026, 11, 23, 10, 0, 0, tzinfo=timezone.utc)
        api.clock = t0
        handle, _ = step_8_2_3.execute(ctx, api=api, cli=cli, now=t0)
        assert handle is not None and handle.trigger_time is not None
        t_start = handle.trigger_time

        # Active workflow run on first poll keeps unlogged_elapsed_seconds at 0.
        api.active_workflow_runs = ["888"]
        status, _ = handle.check(ctx=ctx, api=api, cli=cli, now=t_start + timedelta(seconds=120))
        self.assertEqual(status, "pending")
        self.assertEqual(handle.unlogged_elapsed_seconds, 0.0)
        self.assertEqual(cli.warnings, [])

        # other_chatops_active=True suppresses both 90s warning and 300s timeout even with no active runs.
        api.active_workflow_runs = []
        status, _ = handle.check(
            ctx=ctx, api=api, cli=cli, now=t_start + timedelta(seconds=500), other_chatops_active=True
        )
        self.assertEqual(status, "pending")
        self.assertEqual(handle.unlogged_elapsed_seconds, 0.0)
        self.assertEqual(cli.warnings, [])

        # Once other_chatops_active clears, unlogged timer starts accumulating and times out.
        status, detail = handle.check(
            ctx=ctx, api=api, cli=cli, now=t_start + timedelta(seconds=810), other_chatops_active=False
        )
        self.assertEqual(status, "failed")
        self.assertIn("Timed out", detail or "")

        # Retry posts a fresh command with reset timer when still failed.
        retried = handle.retry(ctx, api=api, cli=cli, now=t_start + timedelta(seconds=820))
        assert retried is not None
        self.assertEqual(retried.unlogged_elapsed_seconds, 0.0)
        self.assertEqual(len(api.comments_posted), 2)

        # Retry short-circuits without reposting if command_succeeded_in_comments became True.
        api.issue_comments.append(
            make_result_comment(
                api.next_comment_id(),
                "wait-for-prod-images",
                "### Images Ready",
                result="success",
                created_at=t_start + timedelta(seconds=830),
            )
        )
        self.assertIsNone(retried.retry(ctx, api=api, cli=cli, now=t_start + timedelta(seconds=840)))
        self.assertEqual(len(api.comments_posted), 2)

    def test_chatops_attach_success_inline_ignored_prior_fail_and_stale_timeout(self) -> None:
        ctx = self._make_context()
        graph = rg.build_release_graph(make_ready_body(patch=True), ctx.version)
        step_6 = graph["6"]
        assert isinstance(step_6, step.ChatOpsStep)
        t0 = datetime(2026, 11, 23, 10, 0, 0, tzinfo=timezone.utc)
        cli = FakeCLIHandler()

        # 1. Existing pending trigger attaches without reposting and completes when bot posts result.
        api_attach = FakeReleaseAPIHandler(body=make_ready_body(patch=True), auto_complete_commands=False)
        api_attach.issue_comments = [
            IssueComment(id=10, body="/tag-release", created_at=t0, author=AUTHORIZED_TEST_ACTOR)
        ]
        handle, _ = step_6.execute(ctx, api=api_attach, cli=cli, now=t0 + timedelta(seconds=5))
        assert handle is not None
        self.assertEqual(api_attach.comments_posted, [])
        api_attach.issue_comments.append(
            make_result_comment(11, "tag-release", "✅ Tagged", result="success", created_at=t0 + timedelta(seconds=10))
        )
        self.assertEqual(handle.check(ctx=ctx, api=api_attach, cli=cli, now=t0 + timedelta(seconds=12))[0], "done")

        # 2. Inline mention of /tag-release is NOT a trigger -> posts fresh comment.
        api_inline = FakeReleaseAPIHandler(body=make_ready_body(patch=True), auto_complete_commands=False)
        api_inline.issue_comments = [
            IssueComment(id=20, body="Let's run /tag-release after CI", created_at=t0, author=AUTHORIZED_TEST_ACTOR)
        ]
        step_6.execute(ctx, api=api_inline, cli=cli, now=t0 + timedelta(seconds=5))
        self.assertEqual(api_inline.comments_posted, ["/tag-release"])

        # 3. Prior tagged failure clears pending trigger -> execute posts fresh comment immediately.
        api_failed = FakeReleaseAPIHandler(body=make_ready_body(patch=True), auto_complete_commands=False)
        api_failed.issue_comments = [
            IssueComment(id=30, body="/tag-release", created_at=t0, author=AUTHORIZED_TEST_ACTOR),
            make_result_comment(31, "tag-release", "❌ Failed", result="fail", created_at=t0 + timedelta(seconds=5)),
        ]
        step_6.execute(ctx, api=api_failed, cli=cli, now=t0 + timedelta(seconds=10))
        self.assertEqual(api_failed.comments_posted, ["/tag-release"])

        # 4. Stale (>300s) abandoned trigger attaches, times out on first check, and retry posts fresh trigger.
        api_stale = FakeReleaseAPIHandler(body=make_ready_body(patch=True), auto_complete_commands=False)
        api_stale.clock = t0 + timedelta(seconds=400)
        api_stale.issue_comments = [
            IssueComment(id=40, body="/tag-release", created_at=t0, author=AUTHORIZED_TEST_ACTOR)
        ]
        stale_handle, _ = step_6.execute(ctx, api=api_stale, cli=cli, now=t0 + timedelta(seconds=400))
        assert stale_handle is not None
        self.assertEqual(api_stale.comments_posted, [])
        status, detail = stale_handle.check(ctx=ctx, api=api_stale, cli=cli, now=t0 + timedelta(seconds=401))
        self.assertEqual(status, "failed")
        self.assertIn("Timed out", detail or "")
        fresh_handle = stale_handle.retry(ctx, api=api_stale, cli=cli, now=t0 + timedelta(seconds=405))
        assert fresh_handle is not None
        self.assertEqual(api_stale.comments_posted, ["/tag-release"])
        self.assertEqual(fresh_handle.unlogged_elapsed_seconds, 0.0)

    def test_local_script_execute_skip_retry_optional_skip_and_quit(self) -> None:
        ctx = self._make_context()
        required_step = step.LocalScriptStep(
            id="5.1",
            description="Prepare release {version}",
            command=("./hack/releasing/prepare_pull.sh", "{version}"),
        )
        optional_step = step.LocalScriptStep(
            id="99",
            description="Optional script",
            command=("./optional.sh",),
            optional=True,
        )

        # Skip decision skips running script completely.
        cli_skip = FakeCLIHandler(local_decisions=["skip"])
        self.assertEqual(required_step.execute(ctx, cli=cli_skip, github_user="alice"), (None, None))
        self.assertEqual(cli_skip.scripts_run, [])

        # Non-zero exit -> retry -> succeeds on second attempt and extracts PR.
        outcomes = [
            LocalScriptResult(1, "boom"),
            LocalScriptResult(0, "Created https://github.com/kubernetes-sigs/kueue/pull/19300\n"),
        ]
        cli_retry = FakeCLIHandler(
            run_script_fn=lambda _cmd, _env: outcomes.pop(0),
            failure_actions=["retry"],
        )
        handle, pr = required_step.execute(ctx, cli=cli_retry, github_user="alice")
        self.assertIsNone(handle)
        self.assertEqual(pr, PullRequestRef("kubernetes-sigs/kueue", 19300))
        self.assertEqual(len(cli_retry.scripts_run), 2)

        # Optional step allows skipping after non-zero exit.
        cli_opt_skip = FakeCLIHandler(
            run_script_fn=lambda _cmd, _env: LocalScriptResult(2, "err"),
            failure_actions=["skip"],
        )
        self.assertEqual(optional_step.execute(ctx, cli=cli_opt_skip, github_user="alice"), (None, None))

        # Quit at failure prompt aborts release.
        cli_quit = FakeCLIHandler(
            run_script_fn=lambda _cmd, _env: LocalScriptResult(1, "err"),
            failure_actions=["quit"],
        )
        with self.assertRaises(AbortRelease):
            required_step.execute(ctx, cli=cli_quit, github_user="alice")

    def test_pr_step_mid_wait_close_chained_closes_already_merged_and_optional_skip(self) -> None:
        ctx = self._make_context()
        graph = rg.build_release_graph(make_ready_body(patch=True), ctx.version)
        pr_step = graph["8.2.2"]
        assert isinstance(pr_step, step.PRStep)

        # Multi-poll OPEN -> OPEN -> MERGED.
        api_multi = FakeReleaseAPIHandler(body=make_ready_body(patch=True))
        api_multi.pr_states[("kubernetes/k8s.io", 8100)] = ["OPEN", "OPEN", "OPEN", "MERGED"]
        cli = FakeCLIHandler()
        handle, _ = pr_step.execute(
            ctx, api=api_multi, cli=cli, step_prs={"8.2.1": PullRequestRef("kubernetes/k8s.io", 8100)}
        )
        assert isinstance(handle, step.PRHandle)
        self.assertEqual(handle.check(api=api_multi)[0], "pending")
        self.assertEqual(handle.check(api=api_multi)[0], "pending")
        self.assertEqual(handle.check(api=api_multi)[0], "done")

        # OPEN -> CLOSED during wait loop, then retry with replacement already MERGED -> returns None.
        api_mid = FakeReleaseAPIHandler(body=make_ready_body(patch=True))
        api_mid.pr_states[("kubernetes/k8s.io", 8201)] = ["OPEN", "CLOSED"]
        api_mid.pr_states[("kubernetes/k8s.io", 8202)] = ["MERGED"]
        cli_mid = FakeCLIHandler(pr_inputs=[PullRequestRef("kubernetes/k8s.io", 8202)])
        handle_mid, _ = pr_step.execute(
            ctx, api=api_mid, cli=cli_mid, step_prs={"8.2.1": PullRequestRef("kubernetes/k8s.io", 8201)}
        )
        assert isinstance(handle_mid, step.PRHandle)
        status, detail = handle_mid.check(api=api_mid)
        self.assertEqual(status, "failed")
        self.assertIn("closed without being merged", detail or "")
        self.assertIsNone(handle_mid.retry(ctx, api=api_mid, cli=cli_mid))

        # Chained closed replacements: CLOSED -> CLOSED -> MERGED.
        api_chain = FakeReleaseAPIHandler(body=make_ready_body(patch=True))
        api_chain.pr_states[("kubernetes/k8s.io", 8301)] = ["CLOSED"]
        api_chain.pr_states[("kubernetes/k8s.io", 8302)] = ["CLOSED"]
        api_chain.pr_states[("kubernetes/k8s.io", 8303)] = ["MERGED"]
        cli_chain = FakeCLIHandler(
            failure_actions=["retry", "retry"],
            pr_inputs=[
                PullRequestRef("kubernetes/k8s.io", 8302),
                PullRequestRef("kubernetes/k8s.io", 8303),
            ],
        )
        self.assertEqual(
            pr_step.execute(
                ctx, api=api_chain, cli=cli_chain, step_prs={"8.2.1": PullRequestRef("kubernetes/k8s.io", 8301)}
            ),
            (None, None),
        )

        # Optional PRStep returns None when skipped after 404 or CLOSED.
        opt_pr_step = step.PRStep(
            id="99.1", description="Optional PR", pr_default_repo="{kueue_repo}", optional=True
        )
        api_opt = FakeReleaseAPIHandler(body=make_ready_body(patch=True))
        api_opt.pr_states[("kubernetes-sigs/kueue", 700)] = ["CLOSED"]
        cli_opt_closed = FakeCLIHandler(failure_actions=["skip"])
        self.assertEqual(
            opt_pr_step.execute(
                ctx, api=api_opt, cli=cli_opt_closed, step_prs={"99.1": PullRequestRef("kubernetes-sigs/kueue", 700)}
            ),
            (None, None),
        )

        def fail_404(_pr: PullRequestRef) -> tuple[str, str]:
            raise RuntimeError("HTTP 404: Not Found")

        api_opt.get_pr_state = fail_404  # type: ignore[method-assign]
        cli_opt_404 = FakeCLIHandler(pr_inputs=[None])
        self.assertEqual(
            opt_pr_step.execute(
                ctx, api=api_opt, cli=cli_opt_404, step_prs={"99.1": PullRequestRef("kubernetes-sigs/kueue", 701)}
            ),
            (None, None),
        )

    def test_parse_owners_aliases_stdlib_fallback(self) -> None:
        sample = """
# Top comment
other_section:
  release-team:
    - should-ignore
aliases:
  other-group:
    - not-release
  release-team:
    - alice  # inline comment
    - 'bob'
  kueue-approvers:
    - "carol"
"""
        parsed = step._parse_owners_aliases_stdlib(sample, ("release-team", "kueue-approvers"))
        self.assertEqual(parsed, frozenset({"alice", "bob", "carol"}))

        # Verify stdlib fallback path inside _load_authorized_humans matches PyYAML on real OWNERS_ALIASES.
        expected = step._load_authorized_humans()
        step._load_authorized_humans.cache_clear()
        real_import = builtins.__import__

        def block_yaml(name: str, *args: object, **kwargs: object) -> object:
            if name == "yaml":
                raise ImportError("yaml disabled for test")
            return real_import(name, *args, **kwargs)  # type: ignore[arg-type]

        try:
            with mock.patch("builtins.__import__", side_effect=block_yaml):
                fallback = step._load_authorized_humans()
        finally:
            step._load_authorized_humans.cache_clear()
        self.assertEqual(fallback, expected)


if __name__ == "__main__":
    unittest.main()
