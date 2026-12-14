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

from datetime import datetime, timedelta, timezone
from pathlib import Path
import sys
import unittest

_COORDINATOR_DIR = str(Path(__file__).resolve().parent)
if _COORDINATOR_DIR not in sys.path:
    sys.path.insert(0, _COORDINATOR_DIR)

from api import IssueComment, PullRequestRef, ReleaseContext, parse_version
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
        # Later reuse line wins over an earlier unrelated PR URL (L6).
        self.assertEqual(
            step.extract_pr_from_script_output(
                "See https://github.com/kubernetes-sigs/kueue/pull/100\n"
                "+++ Reusing existing open PR #19255 (Prepare release v0.20.8); skipping gh pr create.\n",
                "kubernetes-sigs/kueue",
            ),
            PullRequestRef("kubernetes-sigs/kueue", 19255),
        )
        # Invalid dot-segment repo URLs are ignored (New-L2).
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

        api2.issue_comments.append(
            IssueComment(
                id=3,
                body="❌ Missing required automation actions/scripts.\nSee the [failed workflow run](https://github.com/kubernetes-sigs/kueue/actions/runs/999) for details.",
                created_at=t0 + timedelta(seconds=15),
                author="github-actions[bot]",
            )
        )
        status, detail = handle.check(ctx=ctx, api=api2, cli=cli, now=t0 + timedelta(seconds=20))
        self.assertEqual(status, "failed")
        self.assertIn("Missing required automation", detail or "")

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
                created_at=t0 + timedelta(seconds=30),
            )
        )
        status, _ = handle.check(ctx=ctx, api=api, cli=cli, now=t0 + timedelta(seconds=35))
        self.assertEqual(status, "done")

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
        self.assertFalse(step.validate_author("untrusted-user", allow_human=True))
        self.assertTrue(step.validate_author("github-actions[bot]", allow_bot=True, allow_human=True))
        self.assertTrue(step.validate_author(AUTHORIZED_TEST_ACTOR, allow_bot=True, allow_human=True))
        self.assertFalse(step.validate_author("untrusted-user", allow_bot=True, allow_human=True))

        # Sync check: AUTHORIZED_RELEASE_ALIASES matches release-utils.yml (New-L3).
        workflow_text = (REPO_ROOT / ".github" / "workflows" / "release-utils.yml").read_text(encoding="utf-8")
        self.assertIn("aliases: |", workflow_text)
        for alias in step.AUTHORIZED_RELEASE_ALIASES:
            self.assertIn(f"\n            {alias}\n", workflow_text)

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

        # Spoofed result comment and human failure comment with run URL are ignored.
        spoofed_ok = make_result_comment(2, "tag-release", "✅ Fake success", author="untrusted-user")
        human_fail = IssueComment(
            id=3,
            body="❌ See https://github.com/kubernetes-sigs/kueue/actions/runs/123",
            created_at=t0 + timedelta(seconds=10),
            author=AUTHORIZED_TEST_ACTOR,
        )
        self.assertIsNone(step.parse_result_comment(spoofed_ok))
        self.assertFalse(step.is_workflow_failure_comment(human_fail))
        self.assertFalse(step.command_succeeded_in_comments([spoofed_ok], step_6))

        # Empty status markers are rejected by ChatOpsStep.validate() (New-L2).
        bad_markers = step.ChatOpsStep(
            id="6",
            description="Tag",
            marker="tag-release",
            command="tag-release",
            success_markers=("",),
        )
        self.assertTrue(any("status markers" in e for e in bad_markers.validate()))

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

        # Step [10] accepts "⚠️ Skipped" with result="success" (M1).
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


if __name__ == "__main__":
    unittest.main()
