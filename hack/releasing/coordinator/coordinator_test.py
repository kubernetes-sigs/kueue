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

"""Unit tests for coordinator.py."""

from __future__ import annotations

from contextlib import redirect_stderr
from datetime import timedelta
import io
import os
from pathlib import Path
import sys
from typing import Optional
import unittest
from unittest import mock

_COORDINATOR_DIR = Path(__file__).resolve().parent
_RELEASING_DIR = _COORDINATOR_DIR.parent
for _p in (str(_COORDINATOR_DIR), str(_RELEASING_DIR)):
    if _p not in sys.path:
        sys.path.insert(0, _p)

from cli import LocalScriptResult, parse_wait_command
import coordinator as rc
from mark_step_done import mark_step_done
from test_helpers import (
    AUTHORIZED_TEST_ACTOR,
    TEMPLATE_PATH,
    FakeCLIHandler,
    FakeReleaseAPIHandler,
    make_ready_body,
    make_result_comment,
)


class CoordinatorHelperTests(unittest.TestCase):
    def test_template_contains_all_numeric_step_ids(self) -> None:
        template = TEMPLATE_PATH.read_text()
        full_graph = rc.build_release_graph(template)
        items = rc.parse_checklist(template)
        found_ids = {item.step_id for item in items if item.step_id is not None}
        expected_ids: set[str] = set()
        for sid in full_graph:
            parts = rc.step_key(sid)
            for length in range(1, len(parts) + 1):
                expected_ids.add(".".join(str(p) for p in parts[:length]))
        self.assertEqual(found_ids, expected_ids)

    def test_verify_issue_checkmark_correctness(self) -> None:
        graph = rc.build_release_graph(TEMPLATE_PATH.read_text(), rc.parse_version("v0.20.8"))
        bad_body = mark_step_done(make_ready_body(patch=True), "tag-release")
        errors = rc.verify_issue(rc.parse_initial_issue_state(bad_body, graph), graph)
        self.assertTrue(any("[6]" in e and "[5.2]" in e for e in errors), errors)

        good_body = mark_step_done(bad_body, "prepare-pull-release").replace(
            "<!-- PREPARE_PULL_RELEASE -->", "#19201"
        )
        errors_ok = rc.verify_issue(
            rc.parse_initial_issue_state(good_body, graph),
            graph,
            pr_is_merged=lambda pr: pr.number == 19201,
        )
        self.assertEqual(errors_ok, [])

        # H1: On a non-latest release, resuming with [11.1] checked and [10] unchecked passes.
        body_11_done = make_ready_body(patch=True)
        for marker in (
            "prepare-pull-release",
            "tag-release",
            "wait-for-images",
            "create-draft-release",
            "promote-pull",
            "wait-for-prod-images",
            "publish-release",
            "prepare-pull-main",
        ):
            body_11_done = mark_step_done(body_11_done, marker)
        body_11_done = body_11_done.replace("<!-- PREPARE_PULL_RELEASE -->", "#19201").replace(
            "<!-- K8S_IO_PULL -->", "kubernetes/k8s.io#7900"
        )
        state_11 = rc.parse_initial_issue_state(body_11_done, graph)
        self.assertEqual(
            rc.verify_issue(state_11, graph, pr_is_merged=lambda _pr: True, is_latest=lambda: False),
            [],
        )
        latest_errors = rc.verify_issue(
            state_11, graph, pr_is_merged=lambda _pr: True, is_latest=lambda: True
        )
        self.assertTrue(any("[10]" in e for e in latest_errors), latest_errors)

    def test_check_readiness_patch_vs_minor(self) -> None:
        template = TEMPLATE_PATH.read_text()
        patch_graph = rc.build_release_graph(template, rc.parse_version("v0.20.8"))
        minor_graph = rc.build_release_graph(template, rc.parse_version("v0.21.0"))

        patch_ready = rc.parse_initial_issue_state(make_ready_body(patch=True), patch_graph)
        self.assertEqual(rc.check_readiness(patch_ready, patch_graph), [])

        patch_as_minor = rc.parse_initial_issue_state(make_ready_body(patch=True), minor_graph)
        missing_minor = rc.check_readiness(patch_as_minor, minor_graph)
        self.assertEqual(len(missing_minor), 1)
        self.assertIn("[4]", missing_minor[0])

    def test_extract_pr_ref_ignores_example_comment(self) -> None:
        body = TEMPLATE_PATH.read_text()
        graph = rc.build_release_graph(body, rc.parse_version("v0.20.8"))
        self.assertIsNone(rc.parse_initial_issue_state(body, graph, "kubernetes-sigs/kueue").pr_ref("5.2"))
        updated = body.replace("<!-- PREPARE_PULL_RELEASE -->", "#19201")
        self.assertEqual(
            rc.parse_initial_issue_state(updated, graph, "kubernetes-sigs/kueue").pr_ref("5.2"),
            rc.PullRequestRef("kubernetes-sigs/kueue", 19201),
        )

    def test_is_latest_semver(self) -> None:
        self.assertTrue(rc.is_latest_semver(rc.parse_version("v0.20.8"), ["v0.20.7", "v0.19.9"]))
        self.assertFalse(rc.is_latest_semver(rc.parse_version("v0.19.9"), ["v0.20.8", "v0.19.8"]))


class CoordinatorFlowTests(unittest.TestCase):
    def test_full_patch_release_parallel_step_8_startup_only_body_and_stdout_pr_capture(self) -> None:
        """Full patch release: body is read ONCE at startup, PRs are captured from script stdout,
        /create-draft-release runs in parallel with promote_pull.sh & k8s.io PR merge."""
        api = FakeReleaseAPIHandler(
            body=make_ready_body(patch=True),
            published_tags=["v0.21.0", "v0.20.7"],
        )
        api.pr_states[("kubernetes-sigs/kueue", 19201)] = ["OPEN", "MERGED"]
        api.pr_states[("kubernetes/k8s.io", 7900)] = ["OPEN", "MERGED"]
        api.pr_states[("kubernetes-sigs/kueue", 19202)] = ["MERGED"]

        draft_state = {"in_progress": False, "completed": False}
        orig_post = api.post_comment

        def post_with_async_draft(issue_number: int, body: str) -> Optional[rc.IssueComment]:
            if body == "/create-draft-release":
                api.comments_posted.append(body)
                api.events.append(f"comment:{body}")
                api.clock += timedelta(seconds=1)
                posted = rc.IssueComment(
                    id=api.next_comment_id(),
                    body=body,
                    created_at=api.clock,
                    author=AUTHORIZED_TEST_ACTOR,
                )
                api.issue_comments.append(posted)
                api.active_workflow_runs.append("9001")
                draft_state["in_progress"] = True
                return posted
            return orig_post(issue_number, body)

        api.post_comment = post_with_async_draft  # type: ignore[method-assign]

        def fake_run_script(cmd: list[str], env: dict[str, str]) -> LocalScriptResult:
            self.assertEqual(env.get("GITHUB_USER"), AUTHORIZED_TEST_ACTOR)
            api.events.append(f"script:{Path(cmd[0]).name}")
            if "prepare_pull.sh" in cmd[0] and "--target" in cmd and "release" in cmd:
                return LocalScriptResult(0, "https://github.com/kubernetes-sigs/kueue/pull/19201\n")
            if "promote_pull.sh" in cmd[0]:
                self.assertTrue(draft_state["in_progress"])
                self.assertFalse(draft_state["completed"])
                return LocalScriptResult(0, "https://github.com/kubernetes/k8s.io/pull/7900\n")
            if "prepare_pull.sh" in cmd[0] and "--target" in cmd and "main" in cmd:
                return LocalScriptResult(0, "https://github.com/kubernetes-sigs/kueue/pull/19202\n")
            return LocalScriptResult(0, "")

        def advance_async_draft(_timeout: float) -> Optional[rc.WaitCommand]:
            if (
                draft_state["in_progress"]
                and not draft_state["completed"]
                and "/wait-for-prod-images" in api.comments_posted
            ):
                draft_state["completed"] = True
                api.active_workflow_runs.clear()
                api.clock += timedelta(seconds=5)
                api.issue_comments.append(
                    make_result_comment(
                        api.next_comment_id(),
                        "create-draft-release",
                        "✅ Draft release has been successfully created.",
                        created_at=api.clock,
                    )
                )
                api.events.append("done:/create-draft-release")
            return None

        cli = FakeCLIHandler(run_script_fn=fake_run_script, wait_fn=advance_async_draft)
        coord = rc.ReleaseCoordinator(
            version=rc.parse_version("v0.20.8"),
            api=api,
            cli=cli,
            poll_interval=1,
            now_fn=lambda: api.clock,
        )
        coord.run()

        self.assertEqual(api.get_body_calls, 1)
        self.assertTrue(api.closed)
        self.assertNotIn("/update-krew-index", api.comments_posted)
        self.assertNotIn("/merge-main-into-website", api.comments_posted)

        draft_idx = api.events.index("comment:/create-draft-release")
        promote_idx = api.events.index("script:promote_pull.sh")
        wait_prod_idx = api.events.index("comment:/wait-for-prod-images")
        draft_done_idx = api.events.index("done:/create-draft-release")
        publish_idx = api.events.index("comment:/publish-release")
        self.assertLess(draft_idx, promote_idx)
        self.assertLess(promote_idx, wait_prod_idx)
        self.assertLess(wait_prod_idx, draft_done_idx)
        self.assertLess(draft_done_idx, publish_idx)

    def test_minor_release_runs_post_publish_steps(self) -> None:
        api = FakeReleaseAPIHandler(
            body=make_ready_body(patch=False),
            published_tags=["v0.20.8"],
        )

        def fake_run_script(cmd: list[str], _env: dict[str, str]) -> LocalScriptResult:
            if "prepare_pull.sh" in cmd[0] and "release" in cmd:
                return LocalScriptResult(0, "https://github.com/kubernetes-sigs/kueue/pull/20101\n")
            if "promote_pull.sh" in cmd[0]:
                return LocalScriptResult(0, "https://github.com/kubernetes/k8s.io/pull/8101\n")
            if "prepare_pull.sh" in cmd[0] and "main" in cmd:
                return LocalScriptResult(0, "https://github.com/kubernetes-sigs/kueue/pull/20102\n")
            if "milestone_pull.sh" in cmd[0]:
                return LocalScriptResult(0, "https://github.com/kubernetes/test-infra/pull/30222\n")
            if "ci_pull.sh" in cmd[0]:
                return LocalScriptResult(0, "https://github.com/kubernetes/test-infra/pull/37948\n")
            return LocalScriptResult(0, "")

        cli = FakeCLIHandler(run_script_fn=fake_run_script)
        coord = rc.ReleaseCoordinator(
            version=rc.parse_version("v0.21.0"),
            api=api,
            cli=cli,
            poll_interval=0,
            now_fn=lambda: api.clock,
        )
        coord.run()

        self.assertEqual(api.get_body_calls, 1)
        self.assertEqual(
            api.comments_posted,
            [
                "/tag-release",
                "/wait-for-images",
                "/create-draft-release",
                "/wait-for-prod-images",
                "/publish-release",
                "/update-krew-index",
                "/merge-main-into-website",
                "/create-devel-tag",
                "/create-milestone",
                "/unpin-release-issue",
            ],
        )
        self.assertTrue(api.closed)

    def test_live_wait_command_set_pr_status_help_and_quit(self) -> None:
        v = rc.parse_version("v0.20.8")
        body = make_ready_body(patch=True)
        graph = rc.build_release_graph(body, v)
        api = FakeReleaseAPIHandler(body=body)
        api.pr_states[("kubernetes-sigs/kueue", 19500)] = ["OPEN", "OPEN", "OPEN"]
        api.pr_states[("kubernetes-sigs/kueue", 19501)] = ["MERGED"]

        queued_cmds: list[Optional[rc.WaitCommand]] = [
            parse_wait_command("help"),
            parse_wait_command("status"),
            parse_wait_command("step 5.2 --set-pr #19501"),
        ]
        cli = FakeCLIHandler(wait_fn=lambda _t: queued_cmds.pop(0) if queued_cmds else None)
        coord = rc.ReleaseCoordinator(version=v, api=api, cli=cli, graph=graph, poll_interval=1)
        coord.context = rc.ReleaseContext(
            version=v,
            repo=api.repo,
            issue_number=api.issue_number,
            issue_title="📦 Release v0.20.8",
            issue_url=f"https://github.com/{api.repo}/issues/{api.issue_number}",
        )
        step_5_2 = graph["5.2"]
        assert isinstance(step_5_2, rc.PRStep)
        coord._pending_steps["5.2"] = rc.PRHandle(
            step_id="5.2",
            step=step_5_2,
            pr=rc.PullRequestRef("kubernetes-sigs/kueue", 19500),
        )
        coord._wait_for_pending_steps()
        self.assertEqual(coord._step_prs["5.2"], rc.PullRequestRef("kubernetes-sigs/kueue", 19501))
        self.assertTrue(any("Updated tracked PR to kubernetes-sigs/kueue#19501" in m for m in cli.messages))
        self.assertTrue(any("19501 is merged" in m for m in cli.messages))

        cli_quit = FakeCLIHandler(wait_fn=lambda _t: parse_wait_command("q"))
        coord_quit = rc.ReleaseCoordinator(version=v, api=api, cli=cli_quit, graph=graph, poll_interval=1)
        coord_quit.context = coord.context
        coord_quit._pending_steps["5.2"] = rc.PRHandle(
            step_id="5.2",
            step=step_5_2,
            pr=rc.PullRequestRef("kubernetes-sigs/kueue", 19500),
        )
        with self.assertRaises(rc.AbortRelease):
            coord_quit._wait_for_pending_steps()

    def test_failure_awaits_retry_signal_and_recovers(self) -> None:
        api = FakeReleaseAPIHandler(
            body=make_ready_body(patch=True),
            published_tags=["v0.21.0"],
            fail_once_commands={"tag-release"},
        )
        cli = FakeCLIHandler(
            run_script_fn=lambda cmd, _env: LocalScriptResult(
                0,
                "https://github.com/kubernetes/k8s.io/pull/7900\n"
                if "promote" in cmd[0]
                else "https://github.com/kubernetes-sigs/kueue/pull/19201\n",
            ),
            failure_actions=["retry"],
            finalize_answer=False,
        )
        coord = rc.ReleaseCoordinator(
            version=rc.parse_version("v0.20.8"),
            api=api,
            cli=cli,
            poll_interval=0,
            now_fn=lambda: api.clock,
        )
        coord.run()
        self.assertEqual(api.comments_posted.count("/tag-release"), 2)
        self.assertFalse(api.closed)

    def test_run_fails_when_issue_body_inconsistent_with_template(self) -> None:
        cli = FakeCLIHandler()
        broken_body = (
            '- [x] **[1]** A <!-- step-meta:{"kind":"prereq"} -->\n'
            '- [ ] **[3]** Gap without step 2 <!-- step-meta:{"kind":"prereq"} -->\n'
        )
        coord = rc.ReleaseCoordinator(
            version=rc.parse_version("v0.20.8"),
            api=FakeReleaseAPIHandler(body=broken_body),
            cli=cli,
        )
        with self.assertRaisesRegex(ValueError, r"Issue body inconsistent with Release template: .+"):
            coord.run()

    def test_cli_flags_and_arg_parser(self) -> None:
        parser = rc.build_arg_parser()
        args = parser.parse_args(
            ["v0.20.8", "--api-url", "http://127.0.0.1:8787", "--mock-local-scripts", "--poll-interval", "5"]
        )
        self.assertEqual(args.api_url, "http://127.0.0.1:8787")
        self.assertTrue(args.mock_local_scripts)
        self.assertFalse(args.allow_live_scripts)
        self.assertEqual(args.poll_interval, 5)

    def test_unchecked_startup_steps_prompt_fails_on_no_and_proceeds_on_yes(self) -> None:
        # Unchecked prereq [1] (even with a sync-release-notes comment) prompts confirmation.
        body = TEMPLATE_PATH.read_text().replace("- [ ] **[3]** [OWNERS]", "- [x] **[3]** [OWNERS]", 1)
        api_no = FakeReleaseAPIHandler(body=body, published_tags=["v0.21.0"])
        api_no.issue_comments.append(make_result_comment(1, "sync-release-notes", "✅ Synced"))
        cli_no = FakeCLIHandler(confirm_unchecked_answer=False)
        coord_no = rc.ReleaseCoordinator(
            version=rc.parse_version("v0.20.8"),
            api=api_no,
            cli=cli_no,
            poll_interval=0,
        )
        with self.assertRaisesRegex(rc.IssueVerificationError, "Release issue verification failed"):
            coord_no.run()
        self.assertEqual(len(cli_no.unchecked_prompts), 1)
        self.assertTrue(any("[1]" in item for item in cli_no.unchecked_prompts[0]))

        # Unchecked ManualStep [13] before checked [15]: confirming Yes skips [13] and proceeds.
        body_15 = make_ready_body(patch=True)
        for marker in (
            "prepare-pull-release",
            "tag-release",
            "wait-for-images",
            "create-draft-release",
            "promote-pull",
            "wait-for-prod-images",
            "publish-release",
            "prepare-pull-main",
            "unpin-release-issue",
        ):
            body_15 = mark_step_done(body_15, marker)
        body_15 = (
            body_15.replace("<!-- PREPARE_PULL_RELEASE -->", "#19201")
            .replace("<!-- K8S_IO_PULL -->", "kubernetes/k8s.io#7900")
            .replace("<!-- PREPARE_PULL_MAIN -->", "#19202")
        )
        api_yes = FakeReleaseAPIHandler(body=body_15, published_tags=["v0.21.0"])
        cli_yes = FakeCLIHandler(confirm_unchecked_answer=True, abort_on_manual=True)
        coord_yes = rc.ReleaseCoordinator(
            version=rc.parse_version("v0.20.8"),
            api=api_yes,
            cli=cli_yes,
            poll_interval=0,
        )
        coord_yes.run()
        self.assertEqual(len(cli_yes.unchecked_prompts), 1)
        self.assertTrue(any("[11.3]" in item for item in cli_yes.unchecked_prompts[0]))
        self.assertTrue(any("[13]" in item for item in cli_yes.unchecked_prompts[0]))
        self.assertTrue(api_yes.closed)

    def test_has_earlier_chatops_handle_uses_numeric_step_key(self) -> None:
        graph = rc.build_release_graph(TEMPLATE_PATH.read_text(), rc.parse_version("v0.21.0"))
        s8 = graph["8.1"]
        s10 = graph["10"]
        assert isinstance(s8, rc.ChatOpsStep) and isinstance(s10, rc.ChatOpsStep)
        h8 = rc.ChatOpsHandle(step_id="8.1", step=s8, command=s8.command, trigger_time=None)
        h10 = rc.ChatOpsHandle(step_id="10", step=s10, command=s10.command, trigger_time=None)
        self.assertFalse(rc.ReleaseCoordinator._has_earlier_chatops_handle(h8, [h8, h10]))
        self.assertTrue(rc.ReleaseCoordinator._has_earlier_chatops_handle(h10, [h8, h10]))

    def test_poll_pending_step_handles_pr_404_and_transient_errors(self) -> None:
        v = rc.parse_version("v0.20.8")
        body = make_ready_body(patch=True)
        graph = rc.build_release_graph(body, v)
        step_5_2 = graph["5.2"]
        assert isinstance(step_5_2, rc.PRStep)

        api = FakeReleaseAPIHandler(body=body)
        api.pr_states[("kubernetes-sigs/kueue", 19501)] = ["OPEN"]
        orig_get_pr = api.get_pr_state

        def flaky_pr_state(pr: rc.PullRequestRef) -> tuple[str, str]:
            if pr.number == 999999:
                raise RuntimeError("GitHub API GET ... failed (HTTP 404): Not Found")
            if pr.number == 888888:
                raise RuntimeError("GitHub API GET ... failed (HTTP 503): Service Unavailable")
            return orig_get_pr(pr)

        api.get_pr_state = flaky_pr_state  # type: ignore[method-assign]
        cli = FakeCLIHandler(
            failure_actions=["retry"],
            pr_inputs=[rc.PullRequestRef("kubernetes-sigs/kueue", 19501)],
        )
        coord = rc.ReleaseCoordinator(version=v, api=api, cli=cli, graph=graph, poll_interval=0)
        coord.context = rc.ReleaseContext(
            version=v,
            repo=api.repo,
            issue_number=api.issue_number,
            issue_title="📦 Release v0.20.8",
            issue_url=f"https://github.com/{api.repo}/issues/{api.issue_number}",
        )

        # Transient 503 stays pending without crashing.
        h_transient = rc.PRHandle(step_id="5.2", step=step_5_2, pr=rc.PullRequestRef("kubernetes-sigs/kueue", 888888))
        next_h, changed = coord._poll_pending_step(h_transient)
        self.assertIs(next_h, h_transient)
        self.assertFalse(changed)
        self.assertTrue(any("Transient error" in w for w in cli.warnings))

        # HTTP 404 on PR routes through prompt_on_failure -> replacement PR.
        h_404 = rc.PRHandle(step_id="5.2", step=step_5_2, pr=rc.PullRequestRef("kubernetes-sigs/kueue", 999999))
        recovered, changed = coord._poll_pending_step(h_404)
        assert isinstance(recovered, rc.PRHandle)
        self.assertEqual(recovered.pr, rc.PullRequestRef("kubernetes-sigs/kueue", 19501))
        self.assertTrue(changed)

    def test_main_handles_cli_validation_and_missing_token_cleanly(self) -> None:
        # L2: --poll-interval 0 is rejected on default GitHub API.
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as cm:
            rc.main(["v0.20.8", "--poll-interval", "0"])
        self.assertEqual(cm.exception.code, 2)

        # New-L1: Invalid --repo / --api-url exit cleanly with code 2 via parser.error.
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as cm:
            rc.main(["v0.20.8", "--repo", "../bad", "--api-url", "http://127.0.0.1:8787"])
        self.assertEqual(cm.exception.code, 2)

        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as cm:
            rc.main(["v0.20.8", "--api-url", "file:///etc/passwd"])
        self.assertEqual(cm.exception.code, 2)

        # New-L1: Missing GitHub token on default API returns 1 cleanly (no raw traceback).
        err_buf = io.StringIO()
        with (
            mock.patch.dict(os.environ, {}, clear=True),
            mock.patch("api.subprocess.run", side_effect=FileNotFoundError("gh")),
            redirect_stderr(err_buf),
        ):
            code = rc.main(["v0.20.8"])
        self.assertEqual(code, 1)
        self.assertIn("Unable to obtain GitHub token", err_buf.getvalue())


if __name__ == "__main__":
    unittest.main()
