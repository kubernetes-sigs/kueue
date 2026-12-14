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

"""Shared fakes and test fixtures for release coordinator unit tests."""

from __future__ import annotations

from datetime import datetime, timedelta, timezone
from pathlib import Path
import sys
from typing import Callable, Optional

_COORDINATOR_DIR = Path(__file__).resolve().parent
_RELEASING_DIR = _COORDINATOR_DIR.parent
for _p in (str(_COORDINATOR_DIR), str(_RELEASING_DIR)):
    if _p not in sys.path:
        sys.path.insert(0, _p)

from api import IssueComment, PullRequestRef, ReleaseAPIHandler, Version
from cli import AbortRelease, CLIHandler, LocalScriptResult, WaitCommand
from mark_step_done import mark_step_done
from step import _load_authorized_humans

REPO_ROOT = Path(__file__).resolve().parents[3]
TEMPLATE_PATH = REPO_ROOT / ".github" / "ISSUE_TEMPLATE" / "NEW_RELEASE.md"
AUTHORIZED_TEST_ACTOR = sorted(_load_authorized_humans())[0]


def make_ready_body(patch: bool = True) -> str:
    body = TEMPLATE_PATH.read_text()
    body = mark_step_done(body, "sync-release-notes")
    body = body.replace(
        "- [ ] **[3]** [OWNERS]",
        "- [x] **[3]** [OWNERS]",
        1,
    )
    if not patch:
        body = mark_step_done(body, "create-release-branch")
    return body


def make_result_comment(
    comment_id: int,
    command: str,
    message: str,
    *,
    result: str = "success",
    created_at: Optional[datetime] = None,
    author: str = "github-actions[bot]",
) -> IssueComment:
    tag = f'<!-- release-result command="{command}" result="{result}" -->'
    return IssueComment(
        id=comment_id,
        body=f"{message}\n\n{tag}",
        created_at=created_at or datetime(2026, 11, 23, 10, 0, 5, tzinfo=timezone.utc),
        author=author,
    )


class FakeReleaseAPIHandler(ReleaseAPIHandler):
    """In-memory ReleaseAPIHandler fake for deterministic unit tests."""

    def __init__(
        self,
        body: str,
        issue_number: int = 19142,
        repo: str = "kubernetes-sigs/kueue",
        published_tags: Optional[list[str]] = None,
        fail_once_commands: Optional[set[str]] = None,
        auto_complete_commands: bool = True,
    ) -> None:
        self.repo = repo
        self.issue_number = issue_number
        self.body = body
        self.published_tags = list(published_tags or ())
        self.fail_once_commands = set(fail_once_commands or ())
        self.auto_complete_commands = auto_complete_commands
        self.comments_posted: list[str] = []
        self.issue_comments: list[IssueComment] = []
        self.active_workflow_runs: list[str] = []
        self.closed = False
        self.pr_states: dict[tuple[str, int], list[str]] = {}
        self.run_counter = 1000
        self.comment_id_counter = 100
        self.clock = datetime(2026, 11, 23, 10, 0, 0, tzinfo=timezone.utc)
        self.events: list[str] = []
        self.get_body_calls = 0
        self.pr_state_queries: list[PullRequestRef] = []

    def next_comment_id(self) -> int:
        self.comment_id_counter += 1
        return self.comment_id_counter

    def find_release_issue(self, version: Version) -> tuple[int, str, str]:
        return (
            self.issue_number,
            f"📦 Release {version.raw}",
            f"https://github.com/{self.repo}/issues/{self.issue_number}",
        )

    def get_issue_body(self, issue_number: int) -> str:
        assert issue_number == self.issue_number
        self.get_body_calls += 1
        return self.body

    def list_issue_comments(self, issue_number: int) -> list[IssueComment]:
        assert issue_number == self.issue_number
        return list(self.issue_comments)

    def post_comment(self, issue_number: int, body: str) -> Optional[IssueComment]:
        assert issue_number == self.issue_number
        self.comments_posted.append(body)
        self.events.append(f"comment:{body}")
        self.clock += timedelta(seconds=1)
        posted = IssueComment(
            id=self.next_comment_id(),
            body=body,
            created_at=self.clock,
            author=AUTHORIZED_TEST_ACTOR,
        )
        self.issue_comments.append(posted)
        if not self.auto_complete_commands:
            return posted

        cmd = body.lstrip("/")
        self.run_counter += 1
        self.clock += timedelta(seconds=1)
        if cmd in self.fail_once_commands:
            self.fail_once_commands.remove(cmd)
            self.issue_comments.append(
                make_result_comment(
                    self.next_comment_id(),
                    cmd,
                    f"❌ Failed `{body}`.",
                    result="fail",
                    created_at=self.clock,
                )
            )
            return posted

        self.issue_comments.append(
            make_result_comment(
                self.next_comment_id(),
                cmd,
                f"✅ `{body}` succeeded.",
                result="success",
                created_at=self.clock,
            )
        )
        return posted

    def list_active_workflow_runs(self, issue_title: str) -> list[str]:
        return list(self.active_workflow_runs)

    def get_pr_state(self, pr: PullRequestRef) -> tuple[str, str]:
        self.pr_state_queries.append(pr)
        key = (pr.repo, pr.number)
        states = self.pr_states.get(key, ["MERGED"])
        state = states.pop(0) if len(states) > 1 else states[0]
        return state, f"https://github.com/{pr.repo}/pull/{pr.number}"

    def list_published_release_tags(self) -> list[str]:
        return list(self.published_tags)

    def close_issue(self, issue_number: int) -> None:
        assert issue_number == self.issue_number
        self.closed = True

    def current_user(self) -> str:
        return AUTHORIZED_TEST_ACTOR


class FakeCLIHandler(CLIHandler):
    """In-memory CLIHandler fake for deterministic coordinator and step tests."""

    def __init__(
        self,
        *,
        run_script_fn: Optional[Callable[[list[str], dict[str, str]], LocalScriptResult]] = None,
        wait_fn: Optional[Callable[[float], Optional[WaitCommand]]] = None,
        optional_answers: Optional[list[bool]] = None,
        local_decisions: Optional[list[str]] = None,
        failure_actions: Optional[list[str]] = None,
        pr_inputs: Optional[list[Optional[PullRequestRef]]] = None,
        finalize_answer: bool = True,
        confirm_unchecked_answer: bool = False,
        abort_on_manual: bool = False,
        abort_on_finalize: bool = False,
        abort_on_unchecked: bool = False,
    ) -> None:
        self.run_script_fn = run_script_fn or (lambda _cmd, _env: LocalScriptResult(0, ""))
        self.wait_fn = wait_fn or (lambda _timeout: None)
        self.optional_answers = list(optional_answers or ())
        self.local_decisions = list(local_decisions or ())
        self.failure_actions = list(failure_actions or ())
        self.pr_inputs = list(pr_inputs or ())
        self.finalize_answer = finalize_answer
        self.confirm_unchecked_answer = confirm_unchecked_answer
        self.abort_on_manual = abort_on_manual
        self.abort_on_finalize = abort_on_finalize
        self.abort_on_unchecked = abort_on_unchecked
        self.messages: list[str] = []
        self.warnings: list[str] = []
        self.wait_banners: list[list[str]] = []
        self.scripts_run: list[tuple[list[str], dict[str, str]]] = []
        self.unchecked_prompts: list[list[str]] = []
        self.manual_confirmations: list[tuple[str, str]] = []

    def info(self, message: str) -> None:
        self.messages.append(message)

    def warn(self, message: str) -> None:
        self.warnings.append(message)
        self.messages.append(message)

    def notify(self, message: str) -> None:
        self.messages.append(message)

    def print_flow(self, version_raw: str, diagram: str) -> None:
        self.messages.append(f"flow:{version_raw}\n{diagram}")

    def print_pending_wait(
        self, wait_messages: list[str], before_step_id: Optional[str] = None
    ) -> None:
        self.wait_banners.append(list(wait_messages))
        self.messages.extend(wait_messages)

    def confirm_optional(self, step_id: str, description: str) -> bool:
        if self.optional_answers:
            return self.optional_answers.pop(0)
        return False

    def confirm_unchecked_steps(self, unchecked_descriptions: list[str]) -> bool:
        self.unchecked_prompts.append(list(unchecked_descriptions))
        if self.abort_on_unchecked:
            raise AbortRelease("Aborted during startup verification.")
        return self.confirm_unchecked_answer

    def confirm_local_script(
        self,
        step_id: str,
        description: str,
        cmd: list[str],
        github_user: str,
        *,
        optional: bool = False,
    ) -> str:
        if self.local_decisions:
            decision = self.local_decisions.pop(0)
            if decision == "quit":
                raise AbortRelease(f"Aborted at step [{step_id}].")
            return decision
        return "run"

    def confirm_manual(
        self, step_id: str, instructions: str, *, optional: bool = False
    ) -> None:
        self.manual_confirmations.append((step_id, instructions))
        if self.abort_on_manual:
            raise AbortRelease(f"Aborted at step [{step_id}].")

    def confirm_finalize(self, step_id: str, message: str) -> bool:
        if self.abort_on_finalize:
            raise AbortRelease(f"Aborted at step [{step_id}].")
        return self.finalize_answer

    def prompt_on_failure(
        self, step_id: str, reason: str, *, allow_skip: bool = False
    ) -> str:
        self.messages.append(f"FAILED [{step_id}]: {reason}")
        if self.failure_actions:
            action = self.failure_actions.pop(0)
            if action == "quit":
                raise AbortRelease(f"Aborted at step [{step_id}].")
            if action == "skip" and not allow_skip:
                raise AssertionError(f"Attempted skip on non-optional step {step_id}")
            return action
        return "retry"

    def prompt_for_pr(
        self,
        step_id: str,
        prompt_header: str,
        default_repo: str,
        *,
        optional: bool = False,
    ) -> Optional[PullRequestRef]:
        if not self.pr_inputs:
            raise AbortRelease(f"No PR input queued for step [{step_id}].")
        val = self.pr_inputs.pop(0)
        if val == "quit":  # type: ignore[comparison-overlap]
            raise AbortRelease(f"Aborted at step [{step_id}].")
        return val

    def run_local_script(self, cmd: list[str], env: dict[str, str]) -> LocalScriptResult:
        self.scripts_run.append((list(cmd), dict(env)))
        return self.run_script_fn(cmd, env)

    def wait_for_command(self, timeout_seconds: float) -> Optional[WaitCommand]:
        return self.wait_fn(timeout_seconds)
