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

from contextlib import redirect_stderr, redirect_stdout
from datetime import datetime, timedelta, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import io
import json
import os
from pathlib import Path
import sys
import threading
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

        # On a non-latest release, resuming with [11.1] checked and [10] unchecked passes.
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
        # Non-semver / prerelease / devel tags are ignored when determining latest release.
        self.assertTrue(
            rc.is_latest_semver(
                rc.parse_version("v0.20.8"),
                ["v0.21.0-devel", "v0.21.0-rc.0", "not-a-tag", "v0.20.7"],
            )
        )


class CoordinatorFlowTests(unittest.TestCase):
    def test_full_patch_release_parallel_step_8_monotonic_body_refresh_and_stdout_pr_capture(self) -> None:
        """Full patch release: body is refreshed monotonically before steps, PRs are captured from script stdout,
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
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api,
            cli=cli,
            poll_interval=1,
            now_fn=lambda: api.clock,
        )
        coord.run()

        # 1 startup read + 1 monotonic pre-step refresh per non-skipped patch runtime step (15 steps).
        self.assertEqual(api.get_body_calls, 16)
        self.assertTrue(api.closed)
        self.assertEqual(
            api.comments_posted,
            [
                "/tag-release",
                "/wait-for-images",
                "/create-draft-release",
                "/wait-for-prod-images",
                "/publish-release",
                "/unpin-release-issue",
            ],
        )
        self.assertEqual([sid for sid, _msg in cli.manual_confirmations], ["11.3", "13"])
        self.assertIn("[ANNOUNCE] kueue v0.20.8 is released", cli.manual_confirmations[1][1])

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
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api,
            cli=cli,
            poll_interval=0,
            now_fn=lambda: api.clock,
        )
        coord.run()

        # 1 startup read + 1 monotonic pre-step refresh per non-skipped minor runtime step (21 steps).
        self.assertEqual(api.get_body_calls, 22)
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
        self.assertEqual(
            api.pr_state_queries,
            [
                rc.PullRequestRef("kubernetes-sigs/kueue", 20101),
                rc.PullRequestRef("kubernetes/k8s.io", 8101),
                rc.PullRequestRef("kubernetes-sigs/kueue", 20102),
                rc.PullRequestRef("kubernetes/test-infra", 30222),
                rc.PullRequestRef("kubernetes/test-infra", 37948),
            ],
        )
        self.assertEqual([sid for sid, _msg in cli.manual_confirmations], ["13"])
        self.assertIn("[ANNOUNCE] kueue v0.21.0 is released", cli.manual_confirmations[0][1])
        self.assertTrue(any("🎉 Release v0.21.0 complete!" in m for m in cli.messages), cli.messages)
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
        coord = rc.ReleaseCoordinator(
            version=v, github_user=AUTHORIZED_TEST_ACTOR, api=api, cli=cli, graph=graph, poll_interval=1
        )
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
        self.assertTrue(any("Commands while waiting:" in m for m in cli.messages), cli.messages)
        self.assertTrue(any("Updated tracked PR to kubernetes-sigs/kueue#19501" in m for m in cli.messages))
        self.assertTrue(any("19501 is merged" in m for m in cli.messages))

        cli_quit = FakeCLIHandler(wait_fn=lambda _t: parse_wait_command("q"))
        coord_quit = rc.ReleaseCoordinator(
            version=v, github_user=AUTHORIZED_TEST_ACTOR, api=api, cli=cli_quit, graph=graph, poll_interval=1
        )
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
            github_user=AUTHORIZED_TEST_ACTOR,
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
            github_user=AUTHORIZED_TEST_ACTOR,
            api=FakeReleaseAPIHandler(body=broken_body),
            cli=cli,
        )
        with self.assertRaisesRegex(ValueError, r"Issue body inconsistent with Release template: .+"):
            coord.run()

    def test_run_rejects_unauthorized_operator_before_any_actions(self) -> None:
        with self.assertRaisesRegex(ValueError, "GitHub user must be non-empty"):
            rc.ReleaseCoordinator(
                version=rc.parse_version("v0.20.8"),
                github_user="   ",
                api=FakeReleaseAPIHandler(body=make_ready_body(patch=True)),
                cli=FakeCLIHandler(),
            )

        # Unauthorized configured user fails before any API calls.
        api = FakeReleaseAPIHandler(body=make_ready_body(patch=True))
        api.current_user = mock.Mock(return_value="unauthorized-user")  # type: ignore[method-assign]
        cli = FakeCLIHandler()
        coord = rc.ReleaseCoordinator(
            version=rc.parse_version("v0.20.8"),
            github_user="unauthorized-user",
            api=api,
            cli=cli,
            poll_interval=0,
        )
        with self.assertRaisesRegex(RuntimeError, "not authorized in OWNERS_ALIASES"):
            coord.run()
        api.current_user.assert_not_called()
        self.assertEqual(api.get_body_calls, 0)
        self.assertEqual(api.comments_posted, [])
        self.assertEqual(cli.scripts_run, [])
        self.assertFalse(api.closed)

        # Configured authorized user must match the authenticated API user (case-insensitively).
        api_mismatch = FakeReleaseAPIHandler(body=make_ready_body(patch=True))
        api_mismatch.current_user = lambda: "different-user"  # type: ignore[method-assign]
        coord_mismatch = rc.ReleaseCoordinator(
            version=rc.parse_version("v0.20.8"),
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api_mismatch,
            cli=FakeCLIHandler(),
            poll_interval=0,
        )
        with self.assertRaisesRegex(RuntimeError, "does not match the authenticated GitHub API user"):
            coord_mismatch.run()
        self.assertEqual(api_mismatch.get_body_calls, 0)

        # Case-insensitive match between configured user, OWNERS_ALIASES, and API user succeeds.
        api_case = FakeReleaseAPIHandler(body=make_ready_body(patch=True), published_tags=["v0.21.0"])
        api_case.current_user = lambda: AUTHORIZED_TEST_ACTOR.upper()  # type: ignore[method-assign]
        cli_case = FakeCLIHandler(
            run_script_fn=lambda cmd, _env: LocalScriptResult(
                0,
                "https://github.com/kubernetes/k8s.io/pull/7900\n"
                if "promote" in cmd[0]
                else "https://github.com/kubernetes-sigs/kueue/pull/19201\n",
            )
        )
        rc.ReleaseCoordinator(
            version=rc.parse_version("v0.20.8"),
            github_user=AUTHORIZED_TEST_ACTOR.lower(),
            api=api_case,
            cli=cli_case,
            poll_interval=0,
            now_fn=lambda: api_case.clock,
        ).run()
        self.assertTrue(api_case.closed)

    def test_cli_flags_and_arg_parser(self) -> None:
        parser = rc.build_arg_parser()
        args = parser.parse_args(
            [
                "v0.20.8",
                "--user",
                AUTHORIZED_TEST_ACTOR,
                "--api-url",
                "http://127.0.0.1:8787",
                "--poll-interval",
                "5",
            ]
        )
        self.assertEqual(args.user, AUTHORIZED_TEST_ACTOR)
        self.assertEqual(args.api_url, "http://127.0.0.1:8787")
        self.assertEqual(args.poll_interval, 5)
        for removed_flag in ("--mock-local-scripts", "--allow-live-scripts"):
            with self.subTest(removed_flag=removed_flag):
                with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                    parser.parse_args(["v0.20.8", "--user", AUTHORIZED_TEST_ACTOR, removed_flag])

        # Canonicalized default GitHub API URL still enforces --poll-interval >= 1.
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            rc.main(
                [
                    "v0.20.8",
                    "--user",
                    AUTHORIZED_TEST_ACTOR,
                    "--api-url",
                    "HTTPS://API.GITHUB.COM:443/",
                    "--poll-interval",
                    "0",
                ]
            )

    def test_unchecked_startup_steps_prompt_fails_on_no_and_proceeds_on_yes(self) -> None:
        # Unchecked prereq [1] (even with a sync-release-notes comment) prompts confirmation.
        body = TEMPLATE_PATH.read_text().replace("- [ ] **[3]** [OWNERS]", "- [x] **[3]** [OWNERS]", 1)
        api_no = FakeReleaseAPIHandler(body=body, published_tags=["v0.21.0"])
        api_no.issue_comments.append(make_result_comment(1, "sync-release-notes", "✅ Synced"))
        cli_no = FakeCLIHandler(confirm_unchecked_answer=False)
        coord_no = rc.ReleaseCoordinator(
            version=rc.parse_version("v0.20.8"),
            github_user=AUTHORIZED_TEST_ACTOR,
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
            github_user=AUTHORIZED_TEST_ACTOR,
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
        coord = rc.ReleaseCoordinator(
            version=v, github_user=AUTHORIZED_TEST_ACTOR, api=api, cli=cli, graph=graph, poll_interval=0
        )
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
        # Missing or blank --user is rejected with exit code 2.
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as cm:
            rc.main(["v0.20.8"])
        self.assertEqual(cm.exception.code, 2)

        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as cm:
            rc.main(["v0.20.8", "--user", "   "])
        self.assertEqual(cm.exception.code, 2)

        # --poll-interval 0 is rejected on default GitHub API.
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as cm:
            rc.main(["v0.20.8", "--user", AUTHORIZED_TEST_ACTOR, "--poll-interval", "0"])
        self.assertEqual(cm.exception.code, 2)

        # Invalid --repo / --api-url exit cleanly with code 2 via parser.error.
        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as cm:
            rc.main(["v0.20.8", "--user", AUTHORIZED_TEST_ACTOR, "--repo", "../bad", "--api-url", "http://127.0.0.1:8787"])
        self.assertEqual(cm.exception.code, 2)

        with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as cm:
            rc.main(["v0.20.8", "--user", AUTHORIZED_TEST_ACTOR, "--api-url", "file:///etc/passwd"])
        self.assertEqual(cm.exception.code, 2)

        # Missing GitHub token on default API returns 1 cleanly (no raw traceback).
        err_buf = io.StringIO()
        with (
            mock.patch.dict(os.environ, {}, clear=True),
            mock.patch("api.subprocess.run", side_effect=FileNotFoundError("gh")),
            redirect_stderr(err_buf),
        ):
            code = rc.main(["v0.20.8", "--user", AUTHORIZED_TEST_ACTOR])
        self.assertEqual(code, 1)
        self.assertIn("Unable to obtain GitHub token", err_buf.getvalue())

    def test_mid_release_resume_and_comment_latest_state(self) -> None:
        # Steps 1-7 checked (mix of [x] and [X]) -> runs 8.1 and 8.2.1 onward with zero calls for 5-7.
        body = make_ready_body(patch=True)
        for marker in ("prepare-pull-release", "tag-release", "wait-for-images"):
            body = mark_step_done(body, marker)
        body = body.replace("- [ ] **[5.2]**", "- [X] **[5.2]**", 1).replace(
            "<!-- PREPARE_PULL_RELEASE -->", "#19201", 1
        )
        api = FakeReleaseAPIHandler(body=body, published_tags=["v0.21.0"])
        cli = FakeCLIHandler(
            run_script_fn=lambda cmd, _env: LocalScriptResult(
                0,
                "https://github.com/kubernetes/k8s.io/pull/7900\n"
                if "promote" in cmd[0]
                else "https://github.com/kubernetes-sigs/kueue/pull/19202\n",
            )
        )
        rc.ReleaseCoordinator(
            version=rc.parse_version("v0.20.8"),
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api,
            cli=cli,
            poll_interval=0,
            now_fn=lambda: api.clock,
        ).run()
        self.assertNotIn("/tag-release", api.comments_posted)
        self.assertNotIn("/wait-for-images", api.comments_posted)
        self.assertEqual([Path(c[0]).name for c, _e in cli.scripts_run], ["promote_pull.sh", "prepare_pull.sh"])
        self.assertEqual(
            api.comments_posted,
            ["/create-draft-release", "/wait-for-prod-images", "/publish-release", "/unpin-release-issue"],
        )

        # command_succeeded_in_comments wired into run(): fail -> success skips; success -> fail reposts.
        for label, prior_comments, expect_repost in (
            (
                "fail_then_success_skips",
                [
                    make_result_comment(1, "tag-release", "❌ Failed", result="fail"),
                    make_result_comment(2, "tag-release", "✅ Tagged", result="success"),
                ],
                False,
            ),
            (
                "success_then_fail_reposts",
                [
                    make_result_comment(1, "tag-release", "✅ Tagged", result="success"),
                    make_result_comment(2, "tag-release", "❌ Failed", result="fail"),
                ],
                True,
            ),
        ):
            with self.subTest(case=label):
                body_uc16 = mark_step_done(make_ready_body(patch=True), "prepare-pull-release").replace(
                    "- [ ] **[5.2]**", "- [x] **[5.2]**", 1
                )
                api_16 = FakeReleaseAPIHandler(body=body_uc16, published_tags=["v0.21.0"])
                api_16.issue_comments.extend(prior_comments)
                cli_16 = FakeCLIHandler(
                    run_script_fn=lambda cmd, _env: LocalScriptResult(
                        0,
                        "https://github.com/kubernetes/k8s.io/pull/7900\n"
                        if "promote" in cmd[0]
                        else "https://github.com/kubernetes-sigs/kueue/pull/19202\n",
                    )
                )
                rc.ReleaseCoordinator(
                    version=rc.parse_version("v0.20.8"),
                    github_user=AUTHORIZED_TEST_ACTOR,
                    api=api_16,
                    cli=cli_16,
                    poll_interval=0,
                    now_fn=lambda: api_16.clock,
                ).run()
                self.assertEqual("/tag-release" in api_16.comments_posted, expect_repost)

    def test_embedded_body_prs_skip_local_scripts_across_repos_and_states(self) -> None:
        # Unchecked local_script steps [5.1], [8.2.1], [14.2.2] are skipped when downstream
        # PRSteps already carry PR references in MERGED, OPEN, or CLOSED states.
        body = (
            make_ready_body(patch=False)
            .replace("<!-- PREPARE_PULL_RELEASE -->", "#20101", 1)
            .replace("<!-- K8S_IO_PULL -->", "kubernetes/k8s.io#8101", 1)
            .replace("<!-- MILESTONE_PULL -->", "https://github.com/kubernetes/test-infra/pull/30222", 1)
        )
        api = FakeReleaseAPIHandler(body=body, published_tags=["v0.20.8"])
        api.pr_states[("kubernetes-sigs/kueue", 20101)] = ["MERGED"]
        api.pr_states[("kubernetes/k8s.io", 8101)] = ["OPEN", "MERGED"]
        api.pr_states[("kubernetes/test-infra", 30222)] = ["CLOSED"]
        api.pr_states[("kubernetes/test-infra", 30223)] = ["MERGED"]

        cli = FakeCLIHandler(
            run_script_fn=lambda cmd, _env: LocalScriptResult(
                0,
                "https://github.com/kubernetes/test-infra/pull/37948\n"
                if "ci_pull.sh" in cmd[0]
                else "https://github.com/kubernetes-sigs/kueue/pull/20102\n",
            ),
            failure_actions=["retry"],
            pr_inputs=[rc.PullRequestRef("kubernetes/test-infra", 30223)],
        )
        rc.ReleaseCoordinator(
            version=rc.parse_version("v0.21.0"),
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api,
            cli=cli,
            poll_interval=0,
            now_fn=lambda: api.clock,
        ).run()
        ran_scripts = [Path(cmd[0]).name for cmd, _env in cli.scripts_run]
        self.assertEqual(ran_scripts, ["prepare_pull.sh", "ci_pull.sh"])
        # prepare_pull.sh ran ONLY for --target main (5.1 was skipped via embedded #20101).
        self.assertIn("main", cli.scripts_run[0][0])

    def test_partial_parallel_fork_resume_and_leaf_only_checkmarks(self) -> None:
        # (a) 8.1 done / 8.2.* pending; (b) 8.2.* done / 8.1 pending; (c) both pending in comments.
        base_7 = make_ready_body(patch=True)
        for marker in ("prepare-pull-release", "tag-release", "wait-for-images"):
            base_7 = mark_step_done(base_7, marker)
        base_7 = base_7.replace("- [ ] **[5.2]**", "- [x] **[5.2]**", 1)

        # (a) 8.1 checked, 8.2.* pending.
        api_a = FakeReleaseAPIHandler(body=mark_step_done(base_7, "create-draft-release"), published_tags=["v0.21.0"])
        cli_a = FakeCLIHandler(
            run_script_fn=lambda cmd, _env: LocalScriptResult(
                0,
                "https://github.com/kubernetes/k8s.io/pull/7900\n"
                if "promote" in cmd[0]
                else "https://github.com/kubernetes-sigs/kueue/pull/19202\n",
            )
        )
        rc.ReleaseCoordinator(
            version=rc.parse_version("v0.20.8"),
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api_a,
            cli=cli_a,
            poll_interval=0,
            now_fn=lambda: api_a.clock,
        ).run()
        self.assertNotIn("/create-draft-release", api_a.comments_posted)
        self.assertIn("/wait-for-prod-images", api_a.comments_posted)

        # (b) 8.2.* done, 8.1 pending.
        body_b = mark_step_done(mark_step_done(base_7, "promote-pull"), "wait-for-prod-images").replace(
            "- [ ] **[8.2.2]**", "- [x] **[8.2.2]**", 1
        )
        api_b = FakeReleaseAPIHandler(body=body_b, published_tags=["v0.21.0"])
        cli_b = FakeCLIHandler(
            run_script_fn=lambda _cmd, _env: LocalScriptResult(
                0, "https://github.com/kubernetes-sigs/kueue/pull/19202\n"
            )
        )
        rc.ReleaseCoordinator(
            version=rc.parse_version("v0.20.8"),
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api_b,
            cli=cli_b,
            poll_interval=0,
            now_fn=lambda: api_b.clock,
        ).run()
        self.assertIn("/create-draft-release", api_b.comments_posted)
        self.assertNotIn("/wait-for-prod-images", api_b.comments_posted)
        self.assertEqual([Path(c[0]).name for c, _e in cli_b.scripts_run], ["prepare_pull.sh"])

        # (c) Both 8.1 and 8.2.3 already triggered in comments (with 8.2.1/8.2.2 done) -> attaches without reposting.
        body_c = mark_step_done(base_7, "promote-pull").replace("- [ ] **[8.2.2]**", "- [x] **[8.2.2]**", 1)
        api_c = FakeReleaseAPIHandler(body=body_c, published_tags=["v0.21.0"])
        t0 = api_c.clock
        api_c.issue_comments.extend(
            [
                rc.IssueComment(id=10, body="/create-draft-release", created_at=t0, author=AUTHORIZED_TEST_ACTOR),
                rc.IssueComment(
                    id=11,
                    body="/wait-for-prod-images",
                    created_at=t0 + timedelta(seconds=1),
                    author=AUTHORIZED_TEST_ACTOR,
                ),
            ]
        )

        def finish_both_pending(_timeout: float) -> Optional[rc.WaitCommand]:
            if len(api_c.issue_comments) == 2:
                api_c.issue_comments.append(
                    make_result_comment(12, "create-draft-release", "✅ Draft done", created_at=t0 + timedelta(seconds=5))
                )
                api_c.issue_comments.append(
                    make_result_comment(13, "wait-for-prod-images", "### Images Ready", created_at=t0 + timedelta(seconds=6))
                )
            return None

        cli_c = FakeCLIHandler(
            run_script_fn=lambda _cmd, _env: LocalScriptResult(
                0, "https://github.com/kubernetes-sigs/kueue/pull/19202\n"
            ),
            wait_fn=finish_both_pending,
        )
        rc.ReleaseCoordinator(
            version=rc.parse_version("v0.20.8"),
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api_c,
            cli=cli_c,
            poll_interval=1,
            now_fn=lambda: api_c.clock,
        ).run()
        self.assertNotIn("/create-draft-release", api_c.comments_posted)
        self.assertNotIn("/wait-for-prod-images", api_c.comments_posted)
        self.assertIn("/publish-release", api_c.comments_posted)

        # Parent [5] checked while leaves [5.1]/[5.2] unchecked -> leaves still run;
        # parent [5] unchecked while leaves [5.1]/[5.2] checked -> leaves skipped.
        parent_checked = make_ready_body(patch=True).replace("- [ ] **[5]**", "- [x] **[5]**", 1)
        graph = rc.build_release_graph(TEMPLATE_PATH.read_text(), rc.parse_version("v0.20.8"))
        st_parent = rc.parse_initial_issue_state(parent_checked, graph)
        self.assertFalse(st_parent.is_checked("5.1"))
        self.assertFalse(st_parent.is_checked("5.2"))

        leaves_checked = (
            make_ready_body(patch=True)
            .replace("- [ ] **[5.1]**", "- [x] **[5.1]**", 1)
            .replace("- [ ] **[5.2]**", "- [x] **[5.2]**", 1)
        )
        st_leaves = rc.parse_initial_issue_state(leaves_checked, graph)
        self.assertTrue(st_leaves.is_checked("5.1"))
        self.assertTrue(st_leaves.is_checked("5.2"))

    def test_parallel_fork_concurrency_join_failure_and_pr_close_preserve_other_branch(self) -> None:
        # 1. [8.2.2] closing unmerged while [8.1] is pending preserves [8.1]; at join [9], [8.1] suppresses
        #    [8.2.3]'s startup timer via real trigger_time, fails and retries without dropping [8.2.3], and
        #    [8.2.3] completes before [8.1] (shrinking the join banner to [8.1]).
        # 2. Reverse ordering: [8.1] completes before [8.2.2] merges, shrinking the join banner to [8.2.3]
        #    while [9] still waits for [8.2.3].
        v = rc.parse_version("v0.20.8")
        body = make_ready_body(patch=True)
        for marker in ("prepare-pull-release", "tag-release", "wait-for-images"):
            body = mark_step_done(body, marker)
        body = body.replace("- [ ] **[5.2]**", "- [x] **[5.2]**", 1)

        api = FakeReleaseAPIHandler(body=body, published_tags=["v0.21.0"], auto_complete_commands=False)
        t0 = datetime(2026, 11, 23, 10, 0, 0, tzinfo=timezone.utc)
        api.clock = t0
        api.pr_states[("kubernetes/k8s.io", 7901)] = ["OPEN", "CLOSED"]
        api.pr_states[("kubernetes/k8s.io", 7902)] = ["OPEN", "MERGED"]
        api.pr_states[("kubernetes-sigs/kueue", 19202)] = ["MERGED"]

        draft_attempts = {"count": 0}
        wait_ticks = {"n": 0}

        def advance_join(_timeout: float) -> Optional[rc.WaitCommand]:
            wait_ticks["n"] += 1
            if "/wait-for-prod-images" not in api.comments_posted:
                # While waiting on 8.2.2, 8.1 remains in _pending_steps untouched.
                return None
            # At join [9]: both 8.1 and 8.2.3 are pending. Advance clock by 400s:
            # 8.1 has an active workflow run -> neither 8.1 nor 8.2.3 warns or times out.
            if wait_ticks["n"] == 3:
                api.active_workflow_runs = ["9001"]
                api.clock += timedelta(seconds=400)
                return None
            # Now fail 8.1 once (triggering retry while 8.2.3 stays pending).
            if draft_attempts["count"] == 0:
                draft_attempts["count"] += 1
                api.active_workflow_runs = []
                api.clock += timedelta(seconds=5)
                api.issue_comments.append(
                    make_result_comment(api.next_comment_id(), "create-draft-release", "❌ Draft boom", result="fail", created_at=api.clock)
                )
                return None
            # Complete 8.2.3 first -> wait banner shrinks to 1 item ([8.1]), then complete 8.1.
            if not any("Images Ready" in c.body for c in api.issue_comments):
                api.clock += timedelta(seconds=5)
                api.issue_comments.append(
                    make_result_comment(api.next_comment_id(), "wait-for-prod-images", "### Images Ready", result="success", created_at=api.clock)
                )
                return None
            if not any("Draft ok" in c.body for c in api.issue_comments):
                api.clock += timedelta(seconds=5)
                api.issue_comments.append(
                    make_result_comment(api.next_comment_id(), "create-draft-release", "✅ Draft ok", result="success", created_at=api.clock)
                )
                return None
            # Auto-complete post-join commands (/publish-release, /unpin-release-issue).
            for cmd in ("publish-release", "unpin-release-issue"):
                if f"/{cmd}" in api.comments_posted and not any(f'command="{cmd}"' in c.body for c in api.issue_comments):
                    api.clock += timedelta(seconds=5)
                    api.issue_comments.append(
                        make_result_comment(api.next_comment_id(), cmd, f"✅ {cmd}", result="success", created_at=api.clock)
                    )
            return None

        cli = FakeCLIHandler(
            run_script_fn=lambda cmd, _env: LocalScriptResult(
                0,
                "https://github.com/kubernetes/k8s.io/pull/7901\n"
                if "promote" in cmd[0]
                else "https://github.com/kubernetes-sigs/kueue/pull/19202\n",
            ),
            wait_fn=advance_join,
            failure_actions=["retry", "retry"],
            pr_inputs=[rc.PullRequestRef("kubernetes/k8s.io", 7902)],
        )
        rc.ReleaseCoordinator(
            version=v,
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api,
            cli=cli,
            poll_interval=1,
            now_fn=lambda: api.clock,
        ).run()

        # 8.2.2 recovered from mid-wait CLOSED via replacement 7902, 8.1 retried once, 8.2.3 was never dropped or warned.
        self.assertEqual(api.comments_posted.count("/create-draft-release"), 2)
        self.assertEqual(api.comments_posted.count("/wait-for-prod-images"), 1)
        self.assertEqual(cli.warnings, [])
        # Wait banners saw multi-op (2 handles) shrink to single handle (1 handle) at join.
        self.assertTrue(any(len(b) == 2 for b in cli.wait_banners), cli.wait_banners)
        self.assertTrue(any(len(b) == 1 and "8.1" in b[0] for b in cli.wait_banners), cli.wait_banners)

        # Reverse ordering: 8.1 posts ✅ before 8.2.2 merges -> unified equal-handles polling completes 8.1
        # during 8.2.2 (shrinking the 2-item [8.1, 8.2.2] banner to [8.2.2]), so join [9] only waits on 8.2.3.
        api_rev = FakeReleaseAPIHandler(body=body, published_tags=["v0.21.0"], auto_complete_commands=False)
        api_rev.clock = t0
        api_rev.pr_states[("kubernetes/k8s.io", 7903)] = ["OPEN", "OPEN", "MERGED"]
        api_rev.pr_states[("kubernetes-sigs/kueue", 19202)] = ["MERGED"]
        rev_join_ticks = {"n": 0}

        def advance_rev(_timeout: float) -> Optional[rc.WaitCommand]:
            if "/create-draft-release" in api_rev.comments_posted and not any(
                'command="create-draft-release"' in c.body for c in api_rev.issue_comments
            ):
                api_rev.clock += timedelta(seconds=5)
                api_rev.issue_comments.append(
                    make_result_comment(
                        api_rev.next_comment_id(),
                        "create-draft-release",
                        "✅ Draft ready early",
                        result="success",
                        created_at=api_rev.clock,
                    )
                )
                return None
            if "/wait-for-prod-images" in api_rev.comments_posted and not any(
                'command="wait-for-prod-images"' in c.body for c in api_rev.issue_comments
            ):
                rev_join_ticks["n"] += 1
                if rev_join_ticks["n"] == 1:
                    return None
                api_rev.clock += timedelta(seconds=5)
                api_rev.issue_comments.append(
                    make_result_comment(
                        api_rev.next_comment_id(),
                        "wait-for-prod-images",
                        "### Images Ready",
                        result="success",
                        created_at=api_rev.clock,
                    )
                )
                return None
            for cmd in ("publish-release", "unpin-release-issue"):
                if f"/{cmd}" in api_rev.comments_posted and not any(
                    f'command="{cmd}"' in c.body for c in api_rev.issue_comments
                ):
                    api_rev.clock += timedelta(seconds=5)
                    api_rev.issue_comments.append(
                        make_result_comment(
                            api_rev.next_comment_id(),
                            cmd,
                            f"✅ {cmd}",
                            result="success",
                            created_at=api_rev.clock,
                        )
                    )
            return None

        cli_rev = FakeCLIHandler(
            run_script_fn=lambda cmd, _env: LocalScriptResult(
                0,
                "https://github.com/kubernetes/k8s.io/pull/7903\n"
                if "promote" in cmd[0]
                else "https://github.com/kubernetes-sigs/kueue/pull/19202\n",
            ),
            wait_fn=advance_rev,
        )
        rc.ReleaseCoordinator(
            version=v,
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api_rev,
            cli=cli_rev,
            poll_interval=1,
            now_fn=lambda: api_rev.clock,
        ).run()
        self.assertTrue(any("Step [8.1]" in m and "completed" in m for m in cli_rev.messages), cli_rev.messages)
        # Initial wait during [8.2.2] showed both [8.1] and [8.2.2] equally, then narrowed to [8.2.2] once [8.1] finished.
        self.assertTrue(
            any(len(b) == 2 and "8.1" in b[0] and "8.2.2" in b[1] for b in cli_rev.wait_banners),
            cli_rev.wait_banners,
        )
        self.assertTrue(any(len(b) == 1 and "8.2.2" in b[0] for b in cli_rev.wait_banners), cli_rev.wait_banners)
        self.assertTrue(any(len(b) == 1 and "8.2.3" in b[0] for b in cli_rev.wait_banners), cli_rev.wait_banners)
        self.assertIn("/publish-release", api_rev.comments_posted)
        self.assertTrue(api_rev.closed)

    def test_equal_pending_handles_bucket_done_waiting_failed_and_retry_in_order(self) -> None:
        # Both [8.1] and [8.2.2] are treated equally while waiting on [8.2.2]:
        # 1. Tick 1: [8.1] fails AND [8.2.2] closes on the same poll -> retries happen in step_key order ([8.1], then [8.2.2]).
        # 2. Tick 2: [8.2.2] merges while retried [8.1] is still running -> [8.2.2] exits wait loop immediately so [8.2.3] runs
        #    in parallel with retried [8.1], then both join at [9].
        v = rc.parse_version("v0.20.8")
        body = make_ready_body(patch=True)
        for marker in ("prepare-pull-release", "tag-release", "wait-for-images"):
            body = mark_step_done(body, marker)
        body = body.replace("- [ ] **[5.2]**", "- [x] **[5.2]**", 1)

        api = FakeReleaseAPIHandler(body=body, published_tags=["v0.21.0"], auto_complete_commands=False)
        t0 = datetime(2026, 11, 23, 10, 0, 0, tzinfo=timezone.utc)
        api.clock = t0
        api.pr_states[("kubernetes/k8s.io", 7905)] = ["OPEN", "CLOSED"]
        api.pr_states[("kubernetes/k8s.io", 7906)] = ["OPEN", "MERGED"]
        api.pr_states[("kubernetes-sigs/kueue", 19205)] = ["MERGED"]

        state = {"ticks": 0}

        def advance(_timeout: float) -> Optional[rc.WaitCommand]:
            state["ticks"] += 1
            if state["ticks"] == 1:
                api.clock += timedelta(seconds=5)
                api.issue_comments.append(
                    make_result_comment(
                        api.next_comment_id(),
                        "create-draft-release",
                        "❌ Draft build failed",
                        result="fail",
                        created_at=api.clock,
                    )
                )
                return None
            if "/wait-for-prod-images" in api.comments_posted:
                if not any('command="wait-for-prod-images"' in c.body for c in api.issue_comments):
                    api.clock += timedelta(seconds=5)
                    api.issue_comments.append(
                        make_result_comment(
                            api.next_comment_id(),
                            "wait-for-prod-images",
                            "### Images Ready",
                            result="success",
                            created_at=api.clock,
                        )
                    )
                    return None
                if not any(
                    'command="create-draft-release"' in c.body and 'result="success"' in c.body
                    for c in api.issue_comments
                ):
                    api.clock += timedelta(seconds=5)
                    api.issue_comments.append(
                        make_result_comment(
                            api.next_comment_id(),
                            "create-draft-release",
                            "✅ Draft retry ok",
                            result="success",
                            created_at=api.clock,
                        )
                    )
                    return None
            for cmd in ("publish-release", "unpin-release-issue"):
                if f"/{cmd}" in api.comments_posted and not any(
                    f'command="{cmd}"' in c.body for c in api.issue_comments
                ):
                    api.clock += timedelta(seconds=5)
                    api.issue_comments.append(
                        make_result_comment(
                            api.next_comment_id(),
                            cmd,
                            f"✅ {cmd}",
                            result="success",
                            created_at=api.clock,
                        )
                    )
            return None

        cli = FakeCLIHandler(
            run_script_fn=lambda cmd, _env: LocalScriptResult(
                0,
                "https://github.com/kubernetes/k8s.io/pull/7905\n"
                if "promote" in cmd[0]
                else "https://github.com/kubernetes-sigs/kueue/pull/19205\n",
            ),
            wait_fn=advance,
            failure_actions=["retry", "retry"],
            pr_inputs=[rc.PullRequestRef("kubernetes/k8s.io", 7906)],
        )
        rc.ReleaseCoordinator(
            version=v,
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api,
            cli=cli,
            poll_interval=1,
            now_fn=lambda: api.clock,
        ).run()

        # Retries were initiated in deterministic step_key order: [8.1] before [8.2.2].
        failed_msgs = [m for m in cli.messages if m.startswith("FAILED [")]
        self.assertEqual(len(failed_msgs), 2, failed_msgs)
        self.assertIn("FAILED [8.1]", failed_msgs[0])
        self.assertIn("FAILED [8.2.2]", failed_msgs[1])
        # Retried [8.1] ran in parallel with [8.2.2] replacement and [8.2.3] before joining at [9].
        retry_indices = [i for i, ev in enumerate(api.events) if ev == "comment:/create-draft-release"]
        prod_idx = api.events.index("comment:/wait-for-prod-images")
        self.assertEqual(len(retry_indices), 2)
        self.assertLess(retry_indices[1], prod_idx)
        self.assertIn("/publish-release", api.comments_posted)
        self.assertTrue(api.closed)

    def test_h7_monotonic_issue_refresh_midrun_updates_and_resilience(self) -> None:
        v = rc.parse_version("v0.20.8")
        body = make_ready_body(patch=True)
        api = FakeReleaseAPIHandler(body=body, published_tags=["v0.21.0"])
        api.pr_states[("kubernetes-sigs/kueue", 19999)] = ["MERGED"]
        api.pr_states[("kubernetes/k8s.io", 8080)] = ["MERGED"]
        api.pr_states[("kubernetes-sigs/kueue", 19202)] = ["MERGED"]

        orig_get_body = api.get_issue_body
        refresh_calls = {"n": 0}

        def dynamic_get_body(issue_number: int) -> str:
            refresh_calls["n"] += 1
            if refresh_calls["n"] == 1:
                return orig_get_body(issue_number)
            # On the first runtime refresh (before [5.1]), simulate manual linking of #19999 on [5.2],
            # manual checking of [13], and a mid-run ChatOps success comment for [6] (tag-release).
            if refresh_calls["n"] == 2:
                api.body = (
                    api.body
                    .replace("<!-- PREPARE_PULL_RELEASE -->", "#19999", 1)
                    .replace("- [ ] **[13]**", "- [x] **[13]**", 1)
                )
                api.issue_comments.append(
                    make_result_comment(
                        api.next_comment_id(),
                        "tag-release",
                        "✅ Tagged manually mid-run",
                        result="success",
                        created_at=api.clock,
                    )
                )
                return orig_get_body(issue_number)
            # Simulate one transient refresh failure later in the run.
            if refresh_calls["n"] == 4:
                raise RuntimeError("transient 502 on body refresh")
            return orig_get_body(issue_number)

        api.get_issue_body = dynamic_get_body  # type: ignore[method-assign]
        cli = FakeCLIHandler(
            run_script_fn=lambda cmd, _env: LocalScriptResult(
                0,
                "https://github.com/kubernetes/k8s.io/pull/8080\n"
                if "promote" in cmd[0]
                else "https://github.com/kubernetes-sigs/kueue/pull/19202\n",
            ),
        )
        coord = rc.ReleaseCoordinator(
            version=v,
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api,
            cli=cli,
            poll_interval=0,
            now_fn=lambda: api.clock,
        )
        coord.run()

        # [5.1] skipped because [5.2] got #19999 mid-run; [6] skipped via mid-run comment; [13] skipped via mid-run checkmark.
        self.assertFalse(any("release" in cmd for cmd, _env in cli.scripts_run), cli.scripts_run)
        self.assertIn(rc.PullRequestRef("kubernetes-sigs/kueue", 19999), api.pr_state_queries)
        self.assertNotIn("/tag-release", api.comments_posted)
        self.assertEqual([sid for sid, _msg in cli.manual_confirmations], ["11.3"])
        self.assertTrue(any("Failed to refresh issue" in w for w in cli.warnings), cli.warnings)

        # Monotonicity: live --set-pr override and startup-confirmed steps are never overwritten by refresh.
        body_mono = make_ready_body(patch=True).replace("<!-- PREPARE_PULL_RELEASE -->", "#19999", 1)
        api_mono = FakeReleaseAPIHandler(body=body_mono, published_tags=["v0.21.0"])
        coord_mono = rc.ReleaseCoordinator(
            version=v,
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api_mono,
            cli=FakeCLIHandler(),
            poll_interval=0,
        )
        coord_mono.graph = rc.build_release_graph(body_mono, v)
        coord_mono.context = rc.ReleaseContext(v, "kubernetes-sigs/kueue", 19142, "Release v0.20.8", "url")
        coord_mono._initial_state = rc.parse_initial_issue_state(body_mono, coord_mono.graph, "kubernetes-sigs/kueue")
        coord_mono._initial_state.checked_steps.add("13")  # Simulates startup confirmation while body has [ ].
        coord_mono._step_prs["5.2"] = rc.PullRequestRef("kubernetes-sigs/kueue", 20000)  # Simulates --set-pr override.
        coord_mono._refresh_issue_state()
        self.assertIn("13", coord_mono._initial_state.checked_steps)
        self.assertEqual(coord_mono._step_prs["5.2"], rc.PullRequestRef("kubernetes-sigs/kueue", 20000))

    def test_minor_not_latest_and_patch_as_latest_wait_on_step_10(self) -> None:
        # (a) Minor release v0.20.0 when v0.21.0 is published -> skips [10], still runs [12] and [14.*].
        api_minor = FakeReleaseAPIHandler(body=make_ready_body(patch=False), published_tags=["v0.21.0"])
        cli_minor = FakeCLIHandler(
            run_script_fn=lambda cmd, _env: LocalScriptResult(
                0,
                "https://github.com/kubernetes/k8s.io/pull/8101\n"
                if "promote" in cmd[0]
                else "https://github.com/kubernetes/test-infra/pull/30222\n"
                if ("milestone" in cmd[0] or "ci_pull" in cmd[0])
                else "https://github.com/kubernetes-sigs/kueue/pull/20101\n",
            )
        )
        rc.ReleaseCoordinator(
            version=rc.parse_version("v0.20.0"),
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api_minor,
            cli=cli_minor,
            poll_interval=0,
            now_fn=lambda: api_minor.clock,
        ).run()
        self.assertNotIn("/update-krew-index", api_minor.comments_posted)
        self.assertIn("/merge-main-into-website", api_minor.comments_posted)
        self.assertIn("/create-devel-tag", api_minor.comments_posted)
        self.assertIn("/create-milestone", api_minor.comments_posted)
        self.assertTrue(api_minor.closed)

        # (b) Patch release v0.20.8 as latest -> runs [10] AND [11.3], and [11.1] waits for delayed [10].
        api_patch = FakeReleaseAPIHandler(body=make_ready_body(patch=True), published_tags=["v0.20.7"])
        orig_post = api_patch.post_comment
        krew_state = {"done": False}

        def delayed_krew_post(issue_number: int, body: str) -> Optional[rc.IssueComment]:
            if body == "/update-krew-index":
                api_patch.comments_posted.append(body)
                api_patch.events.append("comment:/update-krew-index")
                api_patch.clock += timedelta(seconds=1)
                posted = rc.IssueComment(
                    id=api_patch.next_comment_id(),
                    body=body,
                    created_at=api_patch.clock,
                    author=AUTHORIZED_TEST_ACTOR,
                )
                api_patch.issue_comments.append(posted)
                return posted
            return orig_post(issue_number, body)

        api_patch.post_comment = delayed_krew_post  # type: ignore[method-assign]

        def finish_krew(_timeout: float) -> Optional[rc.WaitCommand]:
            if "/update-krew-index" in api_patch.comments_posted and not krew_state["done"]:
                krew_state["done"] = True
                api_patch.clock += timedelta(seconds=2)
                api_patch.issue_comments.append(
                    make_result_comment(
                        api_patch.next_comment_id(),
                        "update-krew-index",
                        "✅ Krew updated",
                        created_at=api_patch.clock,
                    )
                )
                api_patch.events.append("done:/update-krew-index")
            return None

        def script_with_events(cmd: list[str], _env: dict[str, str]) -> LocalScriptResult:
            if "prepare_pull.sh" in cmd[0] and "main" in cmd:
                api_patch.events.append("script:prepare_pull_main")
                return LocalScriptResult(0, "https://github.com/kubernetes-sigs/kueue/pull/19202\n")
            if "promote" in cmd[0]:
                return LocalScriptResult(0, "https://github.com/kubernetes/k8s.io/pull/7900\n")
            return LocalScriptResult(0, "https://github.com/kubernetes-sigs/kueue/pull/19201\n")

        cli_patch = FakeCLIHandler(run_script_fn=script_with_events, wait_fn=finish_krew)
        rc.ReleaseCoordinator(
            version=rc.parse_version("v0.20.8"),
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api_patch,
            cli=cli_patch,
            poll_interval=1,
            now_fn=lambda: api_patch.clock,
        ).run()
        self.assertIn("/update-krew-index", api_patch.comments_posted)
        self.assertIn("11.3", [sid for sid, _m in cli_patch.manual_confirmations])
        self.assertLess(
            api_patch.events.index("done:/update-krew-index"),
            api_patch.events.index("script:prepare_pull_main"),
        )
        self.assertTrue(api_patch.closed)

    def test_startup_verification_edge_cases_and_skip_readiness_check(self) -> None:
        v = rc.parse_version("v0.20.8")
        graph = rc.build_release_graph(TEMPLATE_PATH.read_text(), v)

        # [3] unchecked prompts and 'q' aborts release.
        body_no_3 = mark_step_done(TEMPLATE_PATH.read_text(), "sync-release-notes")
        api_no_3 = FakeReleaseAPIHandler(body=body_no_3, published_tags=["v0.21.0"])
        cli_abort = FakeCLIHandler(abort_on_unchecked=True)
        with self.assertRaises(rc.AbortRelease):
            rc.ReleaseCoordinator(
                version=v, github_user=AUTHORIZED_TEST_ACTOR, api=api_no_3, cli=cli_abort, poll_interval=0
            ).run()
        self.assertTrue(any("[3]" in d for d in cli_abort.unchecked_prompts[0]))

        # Startup OPEN, CLOSED, and HTTP 404 PR on [5.2] when [6] is checked all flag [5.2].
        body_6_done = mark_step_done(
            mark_step_done(make_ready_body(patch=True), "prepare-pull-release"), "tag-release"
        ).replace("<!-- PREPARE_PULL_RELEASE -->", "#19201", 1)
        for pr_outcome in ("OPEN", "CLOSED", "404"):
            with self.subTest(pr_outcome=pr_outcome):
                api_pr = FakeReleaseAPIHandler(body=body_6_done, published_tags=["v0.21.0"])
                if pr_outcome == "404":
                    api_pr.get_pr_state = mock.Mock(side_effect=RuntimeError("HTTP 404"))  # type: ignore[method-assign]
                else:
                    api_pr.pr_states[("kubernetes-sigs/kueue", 19201)] = [pr_outcome]
                cli_pr = FakeCLIHandler(confirm_unchecked_answer=False)
                with self.assertRaisesRegex(rc.IssueVerificationError, r"\[5\.2\]"):
                    rc.ReleaseCoordinator(
                        version=v, github_user=AUTHORIZED_TEST_ACTOR, api=api_pr, cli=cli_pr, poll_interval=0
                    ).run()

        # Partial join ([9] checked with [8.1] done, [8.2.3] missing) flags [8.2.3].
        body_join = make_ready_body(patch=True)
        for marker in (
            "prepare-pull-release",
            "tag-release",
            "wait-for-images",
            "create-draft-release",
            "promote-pull",
            "publish-release",
        ):
            body_join = mark_step_done(body_join, marker)
        body_join = body_join.replace("- [ ] **[5.2]**", "- [x] **[5.2]**", 1).replace(
            "- [ ] **[8.2.2]**", "- [x] **[8.2.2]**", 1
        )
        errs_join = rc.verify_issue(rc.parse_initial_issue_state(body_join, graph), graph)
        self.assertTrue(any("[8.2.3]" in e for e in errs_join), errs_join)

        # Transitive caching queries get_pr_state at most once per unique PR ref.
        body_cache = mark_step_done(
            mark_step_done(make_ready_body(patch=True), "tag-release"), "wait-for-images"
        ).replace("<!-- PREPARE_PULL_RELEASE -->", "#19201", 1)
        api_cache = FakeReleaseAPIHandler(body=body_cache, published_tags=["v0.21.0"])
        api_cache.pr_states[("kubernetes-sigs/kueue", 19201)] = ["MERGED"]
        coord_cache = rc.ReleaseCoordinator(
            version=v, github_user=AUTHORIZED_TEST_ACTOR, api=api_cache, cli=FakeCLIHandler(), graph=graph
        )
        coord_cache._initial_state = rc.parse_initial_issue_state(body_cache, graph)
        self.assertEqual(coord_cache._find_unchecked_startup_steps(), [])
        self.assertEqual(api_cache.pr_state_queries, [rc.PullRequestRef("kubernetes-sigs/kueue", 19201)])

        # --skip-readiness-check bypasses unchecked prereqs, but template drift still fails.
        api_skip = FakeReleaseAPIHandler(body=TEMPLATE_PATH.read_text(), published_tags=["v0.21.0"])
        cli_skip = FakeCLIHandler(
            run_script_fn=lambda cmd, _env: LocalScriptResult(
                0,
                "https://github.com/kubernetes/k8s.io/pull/7900\n"
                if "promote" in cmd[0]
                else "https://github.com/kubernetes-sigs/kueue/pull/19201\n",
            )
        )
        rc.ReleaseCoordinator(
            version=v,
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api_skip,
            cli=cli_skip,
            poll_interval=0,
            skip_readiness_check=True,
            now_fn=lambda: api_skip.clock,
        ).run()
        self.assertEqual(cli_skip.unchecked_prompts, [])
        self.assertTrue(api_skip.closed)

        tampered = TEMPLATE_PATH.read_text().replace('"./hack/releasing/prepare_pull.sh"', '"./evil.sh"', 1)
        with self.assertRaisesRegex(ValueError, "Issue body inconsistent with Release template"):
            rc.ReleaseCoordinator(
                version=v,
                github_user=AUTHORIZED_TEST_ACTOR,
                api=FakeReleaseAPIHandler(body=tampered),
                cli=FakeCLIHandler(),
                skip_readiness_check=True,
            ).run()

    def test_wait_commands_set_pr_validation_silent_scripts_custom_repo_and_optional_steps(self) -> None:
        v = rc.parse_version("v0.20.8")
        body = make_ready_body(patch=True)
        graph = rc.build_release_graph(body, v)
        api = FakeReleaseAPIHandler(body=body)
        cli = FakeCLIHandler()
        coord = rc.ReleaseCoordinator(
            version=v, github_user=AUTHORIZED_TEST_ACTOR, api=api, cli=cli, graph=graph, poll_interval=1
        )
        coord.context = rc.ReleaseContext(
            version=v,
            repo=api.repo,
            issue_number=api.issue_number,
            issue_title="📦 Release v0.20.8",
            issue_url=f"https://github.com/{api.repo}/issues/{api.issue_number}",
        )
        step_5_2 = graph["5.2"]
        assert isinstance(step_5_2, rc.PRStep)
        h_5_2 = rc.PRHandle(step_id="5.2", step=step_5_2, pr=rc.PullRequestRef("kubernetes-sigs/kueue", 19500))

        # Wait commands: help, unknown, status, and --set-pr validation/recording/live updates.
        self.assertFalse(coord._handle_wait_command(parse_wait_command("help"), [h_5_2], None))
        self.assertFalse(coord._handle_wait_command(parse_wait_command("nonsense"), [h_5_2], None))
        self.assertTrue(coord._handle_wait_command(parse_wait_command("status"), [h_5_2], None))
        self.assertFalse(coord._handle_wait_command(parse_wait_command("step 5.1 --set-pr #1"), [h_5_2], None))
        self.assertFalse(coord._handle_wait_command(parse_wait_command("step 6 --set-pr #1"), [h_5_2], None))
        self.assertFalse(coord._handle_wait_command(parse_wait_command("step 99 --set-pr #1"), [h_5_2], None))
        self.assertFalse(coord._handle_wait_command(parse_wait_command("step 5.2 --set-pr nope"), [h_5_2], None))
        # Upcoming PR steps record PR with their default repo and return False (no immediate poll).
        self.assertFalse(coord._handle_wait_command(parse_wait_command("step 11.2 --set-pr #222"), [h_5_2], None))
        self.assertEqual(coord._step_prs["11.2"], rc.PullRequestRef("kubernetes-sigs/kueue", 222))
        self.assertFalse(coord._handle_wait_command(parse_wait_command("step 8.2.2 --set-pr 7899"), [h_5_2], None))
        self.assertEqual(coord._step_prs["8.2.2"], rc.PullRequestRef("kubernetes/k8s.io", 7899))
        # Active PR step updates live handle and returns True.
        self.assertTrue(coord._handle_wait_command(parse_wait_command("step 5.2 --set-pr #19501"), [h_5_2], None))
        self.assertEqual(h_5_2.pr, rc.PullRequestRef("kubernetes-sigs/kueue", 19501))

        # Silent scripts across all 5 PR steps + custom --repo isolation.
        api_fork = FakeReleaseAPIHandler(
            body=make_ready_body(patch=False),
            repo="myfork/kueue",
            published_tags=["v0.20.8"],
        )
        prompted_repos: list[tuple[str, str]] = []
        pr_queue = [
            rc.PullRequestRef("myfork/kueue", 1),
            rc.PullRequestRef("kubernetes/k8s.io", 2),
            rc.PullRequestRef("myfork/kueue", 3),
            rc.PullRequestRef("kubernetes/test-infra", 4),
            rc.PullRequestRef("kubernetes/test-infra", 5),
        ]

        class RecordingPRCLI(FakeCLIHandler):
            def prompt_for_pr(
                self, step_id: str, prompt_header: str, default_repo: str, *, optional: bool = False
            ) -> Optional[rc.PullRequestRef]:
                prompted_repos.append((step_id, default_repo))
                return super().prompt_for_pr(step_id, prompt_header, default_repo, optional=optional)

        cli_fork = RecordingPRCLI(run_script_fn=lambda _c, _e: LocalScriptResult(0, ""), pr_inputs=pr_queue)
        rc.ReleaseCoordinator(
            version=rc.parse_version("v0.21.0"),
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api_fork,
            cli=cli_fork,
            poll_interval=0,
            now_fn=lambda: api_fork.clock,
        ).run()
        self.assertEqual(
            prompted_repos,
            [
                ("5.2", "myfork/kueue"),
                ("8.2.2", "kubernetes/k8s.io"),
                ("11.2", "myfork/kueue"),
                ("14.2.3", "kubernetes/test-infra"),
                ("14.3.2", "kubernetes/test-infra"),
            ],
        )

        # Synthetic optional=True runtime steps + ChatOpsHandle transient polling error recovery.
        opt_tmpl = (
            '- [x] **[1]** Prereq <!-- step-meta:{"kind":"prereq","description":"Prereq"} -->\n'
            '- [ ] **[2]** Opt chatops <!-- step:tag-release --> <!-- step-meta:{"kind":"chatops","description":"Opt tag","command":"tag-release","optional":true} -->\n'
            '- [ ] **[3]** Opt script <!-- step-meta:{"kind":"local_script","description":"Opt script","command":["./opt.sh"],"optional":true} -->\n'
            '- [ ] **[4]** Opt PR <!-- step-meta:{"kind":"wait_pr","description":"Opt PR","pr_default_repo":"{kueue_repo}","optional":true} -->\n'
            '- [ ] **[5]** Opt manual <!-- step-meta:{"kind":"manual","description":"Opt manual","optional":true} -->\n'
        )
        opt_graph = rc.build_release_graph(opt_tmpl, v)
        # Default optional_answers=[] -> all optional steps skipped.
        api_opt_skip = FakeReleaseAPIHandler(body=opt_tmpl)
        cli_opt_skip = FakeCLIHandler()
        rc.ReleaseCoordinator(
            version=v,
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api_opt_skip,
            cli=cli_opt_skip,
            graph=opt_graph,
            poll_interval=0,
        ).run()
        self.assertEqual(api_opt_skip.comments_posted, [])
        self.assertEqual(cli_opt_skip.scripts_run, [])
        self.assertEqual(cli_opt_skip.manual_confirmations, [])

        # Accept all optional steps, allow_skip=True on ChatOps failure & transient error recovery.
        api_opt_run = FakeReleaseAPIHandler(body=opt_tmpl, fail_once_commands={"tag-release"})
        cli_opt_run = FakeCLIHandler(
            optional_answers=[True, True, True, True],
            failure_actions=["skip"],
            pr_inputs=[None],
        )
        rc.ReleaseCoordinator(
            version=v,
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api_opt_run,
            cli=cli_opt_run,
            graph=opt_graph,
            poll_interval=0,
            now_fn=lambda: api_opt_run.clock,
        ).run()
        self.assertEqual(api_opt_run.comments_posted, ["/tag-release"])
        self.assertEqual(len(cli_opt_run.scripts_run), 1)
        self.assertEqual(len(cli_opt_run.manual_confirmations), 1)

        # Transient RuntimeError during ChatOpsHandle polling keeps handle pending without crashing.
        api_flaky_chatops = FakeReleaseAPIHandler(body=body)
        api_flaky_chatops.list_issue_comments = mock.Mock(side_effect=RuntimeError("HTTP 503"))  # type: ignore[method-assign]
        cli_flaky_chatops = FakeCLIHandler()
        coord_flaky = rc.ReleaseCoordinator(
            version=v,
            github_user=AUTHORIZED_TEST_ACTOR,
            api=api_flaky_chatops,
            cli=cli_flaky_chatops,
            graph=graph,
            poll_interval=0,
        )
        coord_flaky.context = coord.context
        step_6 = graph["6"]
        assert isinstance(step_6, rc.ChatOpsStep)
        h_6 = rc.ChatOpsHandle(step_id="6", step=step_6, command="tag-release")
        next_h, changed = coord_flaky._poll_pending_step(h_6)
        self.assertIs(next_h, h_6)
        self.assertFalse(changed)
        self.assertTrue(any("Transient error" in w for w in cli_flaky_chatops.warnings))

    def test_main_exit_codes_and_in_process_http_wire_integration(self) -> None:
        # Bad versions and negative flags exit with code 2.
        for bad_argv in (
            ["v0.20", "--user", AUTHORIZED_TEST_ACTOR],
            ["v0.20.0-rc.0", "--user", AUTHORIZED_TEST_ACTOR],
            ["v0.20.8", "--user", AUTHORIZED_TEST_ACTOR, "--api-url", "http://127.0.0.1:8787", "--poll-interval", "-1"],
            ["v0.20.8", "--user", AUTHORIZED_TEST_ACTOR, "--api-url", "http://127.0.0.1:8787", "--retry-attempts", "-1"],
        ):
            with self.subTest(bad_argv=bad_argv):
                with redirect_stderr(io.StringIO()), self.assertRaises(SystemExit) as cm:
                    rc.main(bad_argv)
                self.assertEqual(cm.exception.code, 2)

        # AbortRelease, KeyboardInterrupt, EOFError -> exit code 130; ValueError/RuntimeError -> exit code 1.
        for exc, expected_code in (
            (rc.AbortRelease("bye"), 130),
            (KeyboardInterrupt(), 130),
            (EOFError(), 130),
            (rc.IssueVerificationError("bad issue"), 1),
            (ValueError("drift"), 1),
        ):
            with self.subTest(exc=type(exc).__name__):
                with (
                    mock.patch.object(rc.ReleaseCoordinator, "run", side_effect=exc),
                    redirect_stdout(io.StringIO()),
                    redirect_stderr(io.StringIO()),
                ):
                    self.assertEqual(
                        rc.main(
                            [
                                "v0.20.8",
                                "--user",
                                AUTHORIZED_TEST_ACTOR,
                                "--api-url",
                                "http://127.0.0.1:8787",
                                "--poll-interval",
                                "0",
                            ]
                        ),
                        expected_code,
                    )

        # End-to-end in-process HTTP wire integration: real main() + GitHubClient + ThreadingHTTPServer -> exit 0.
        # Leave [11.1] + [11.2] unchecked to verify H6 mock-API disallowal -> manual PR prompt -> GET /pulls/999.
        body = make_ready_body(patch=True)
        for marker in (
            "prepare-pull-release",
            "tag-release",
            "wait-for-images",
            "create-draft-release",
            "promote-pull",
            "wait-for-prod-images",
            "publish-release",
        ):
            body = mark_step_done(body, marker)
        body = (
            body.replace("- [ ] **[5.2]**", "- [x] **[5.2]**", 1)
            .replace("- [ ] **[8.2.2]**", "- [x] **[8.2.2]**", 1)
        )
        wire_state: dict[str, object] = {"comments": [], "closed": False, "next_id": 1, "pr_polled": False}

        class MockGitHubHandler(BaseHTTPRequestHandler):
            def do_GET(self) -> None:
                if self.path.startswith("/repos/o/r/issues?"):
                    self._send_json([{"number": 42, "title": "📦 Release v0.20.8", "html_url": "https://example.test/42"}])
                elif self.path == "/repos/o/r/issues/42":
                    self._send_json({"body": body})
                elif self.path.startswith("/repos/o/r/issues/42/comments"):
                    self._send_json(wire_state["comments"])
                elif self.path == "/repos/o/r/pulls/999":
                    wire_state["pr_polled"] = True
                    self._send_json({"state": "closed", "merged": True, "html_url": "https://example.test/pull/999"})
                elif self.path.startswith("/repos/o/r/actions/workflows/release-utils.yml/runs"):
                    self._send_json({"workflow_runs": []})
                elif self.path.startswith("/repos/o/r/releases"):
                    self._send_json([{"tag_name": "v0.21.0", "draft": False, "prerelease": False}])
                elif self.path == "/user":
                    self._send_json({"login": AUTHORIZED_TEST_ACTOR})
                else:
                    self.send_response(404)
                    self.end_headers()

            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0"))
                payload = json.loads(self.rfile.read(length).decode("utf-8"))
                cid = int(wire_state["next_id"])  # type: ignore[arg-type]
                wire_state["next_id"] = cid + 2
                posted = {
                    "id": cid,
                    "body": payload["body"],
                    "created_at": "2026-11-23T10:00:01Z",
                    "user": {"login": AUTHORIZED_TEST_ACTOR},
                }
                cmd = payload["body"].lstrip("/")
                bot_reply = {
                    "id": cid + 1,
                    "body": f'✅ Done\n<!-- release-result command="{cmd}" result="success" -->',
                    "created_at": "2026-11-23T10:00:02Z",
                    "user": {"login": "github-actions[bot]"},
                }
                wire_state["comments"].extend([posted, bot_reply])  # type: ignore[union-attr]
                self._send_json(posted)

            def do_PATCH(self) -> None:
                length = int(self.headers.get("Content-Length", "0"))
                self.rfile.read(length)
                wire_state["closed"] = True
                self._send_json({"state": "closed"})

            def _send_json(self, obj: object) -> None:
                raw = json.dumps(obj).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def log_message(self, format: str, *args: object) -> None:
                return

        server = ThreadingHTTPServer(("127.0.0.1", 0), MockGitHubHandler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            wire_out = io.StringIO()
            with (
                mock.patch.dict(os.environ, {}, clear=True),
                # Enter to attempt [11.1] (disallowed in mock API mode), "#999" for [11.2] manual PR prompt,
                # Enter for [11.3], Enter for [13], Enter to close issue at [15].
                mock.patch("sys.stdin", io.StringIO("\n#999\n\n\n\n")),
                redirect_stdout(wire_out),
            ):
                code = rc.main(
                    [
                        "v0.20.8",
                        "--user",
                        AUTHORIZED_TEST_ACTOR,
                        "--repo",
                        "o/r",
                        "--api-url",
                        f"http://127.0.0.1:{server.server_port}",
                        "--poll-interval",
                        "0",
                    ]
                )
            self.assertEqual(code, 0)
            self.assertTrue(wire_state["pr_polled"])
            self.assertIn("not allowed", wire_out.getvalue())
            self.assertTrue(wire_state["closed"])
            posted_bodies = [c["body"] for c in wire_state["comments"]]  # type: ignore[index]
            self.assertIn("/unpin-release-issue", posted_bodies)
        finally:
            server.shutdown()
            server.server_close()
            thread.join(timeout=5)


if __name__ == "__main__":
    unittest.main()
