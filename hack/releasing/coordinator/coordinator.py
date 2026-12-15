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

"""Interactive coordinator script for Kueue releases.

Reduces handoff delays during a release by:
- Reading the release issue body ONCE at startup to verify the template, check
  pre-flight readiness (steps 1-4), and pre-load any already-linked PR numbers.
- Using append-only issue comments (`<!-- release-result ... -->`) and active
  `release-utils.yml` workflow runs as the runtime source of truth for ChatOps
  steps (avoiding issue-body overwrite races).
- Capturing created/reused PR references from local script output and allowing
  live interactive commands while waiting (`step <id> --set-pr <pr>`, `status`,
  `help`, `q`).
- Running `/create-draft-release` in parallel with image promotion (`promote_pull.sh`
  and `kubernetes/k8s.io` PR merge) before joining on `/publish-release`.

Usage:
  ./hack/releasing/coordinator/coordinator.py <version> --user <github-user> [options]

Positional arguments:
  version                    Release version to process (format: vX.Y.Z, e.g. v0.20.8).

Required options:
  --user <GITHUB_USER>       GitHub username running the coordinator (must be
                             authorized in OWNERS_ALIASES).

Options:
  --poll-interval <SECONDS>  Seconds between GitHub polling checks (default: 30).
  --repo <OWNER/REPO>        GitHub repository in OWNER/REPO format
                             (default: kubernetes-sigs/kueue).
  --skip-readiness-check     Skip verifying that checklist steps 1-4 are completed
                             before starting.
  --api-url <URL>            Base URL for the GitHub REST API
                             (default: https://api.github.com; override for mock servers).
  --retry-attempts <N>       Number of retries for transient GitHub API GET errors
                             (default: 3; 0 disables retries).

Testing with a mock GitHub REST API server:
  Pass `--api-url <URL>` (e.g. `http://127.0.0.1:8787`) to point `GitHubClient` at a
  local mock server instead of `https://api.github.com`. In mock API mode, local release
  scripts are disallowed and automatically fall back to manual PR entry.
  A mock server must implement the following GitHub REST API v3 endpoints:
    - GET /repos/{repo}/issues?state=open&labels=area/release&per_page=100
        (plus `&page={page}` for page > 1)
        Returns list of issue objects (`number`, `title`, `html_url`).
    - GET /repos/{repo}/issues/{issue_number}
        Returns issue object (`body`) — called at startup and refreshed before non-skipped steps.
    - GET /repos/{repo}/issues/{issue_number}/comments?per_page=100&page={page}
        Returns paginated list of comment objects (`id`, `body`, `created_at`,
        `user.login`).
    - POST /repos/{repo}/issues/{issue_number}/comments
        Accepts `{"body": "..."}` to post a ChatOps command comment.
    - PATCH /repos/{repo}/issues/{issue_number}
        Accepts `{"state": "closed"}` to close the release issue.
    - GET /repos/{pr_repo}/pulls/{pr_number}
        Returns PR object (`state`, `merged`, `html_url`).
    - GET /repos/{repo}/actions/workflows/release-utils.yml/runs?per_page=100
        Returns `{"workflow_runs": [{"id": ..., "display_title": ..., "status": ...}]}`.
    - GET /repos/{repo}/releases?per_page=100
        Returns list of release objects (`tag_name`, `draft`, `prerelease`).
    - GET /user
        Returns authenticated user object (`login`), verified against `--user`.
"""

from __future__ import annotations

import argparse
from dataclasses import dataclass, field
from datetime import datetime, timezone
from pathlib import Path
import re
import sys
from typing import Callable, Optional

_COORDINATOR_DIR = Path(__file__).resolve().parent
_RELEASING_DIR = _COORDINATOR_DIR.parent
for _p in (str(_COORDINATOR_DIR), str(_RELEASING_DIR)):
    if _p not in sys.path:
        sys.path.insert(0, _p)

from api import (
    DEFAULT_API_URL,
    DEFAULT_REPO,
    DEFAULT_RETRY_ATTEMPTS,
    GitHubClient,
    IssueComment,
    PullRequestRef,
    ReleaseAPIHandler,
    ReleaseContext,
    Version,
    normalize_api_url,
    parse_pr_ref_text,
    parse_version,
)
from cli import (
    AbortRelease,
    CLIHandler,
    TerminalCLIHandler,
    WaitCommand,
)
from release_graph import (
    CHECKLIST_LINE_RE,
    REPO_ROOT,
    STEP_ID_RE,
    STEP_MARKER_RE,
    TEMPLATE_PATH,
    ReleaseGraph,
    build_release_graph,
    checklist_section,
    step_key,
    verify_issue_matches_template,
)
from step import (
    AUTHORIZED_RELEASE_ALIASES,
    ChatOpsHandle,
    ChatOpsStep,
    LocalScriptStep,
    PendingStepHandle,
    PrereqStep,
    PRHandle,
    PRStep,
    Step,
    command_succeeded_in_comments,
    validate_author,
)

DEFAULT_POLL_INTERVAL = 30


class IssueVerificationError(RuntimeError):
    """Raised when startup release issue verification fails."""


@dataclass
class ChecklistItem:
    checked: bool
    text: str
    step_id: Optional[str] = None
    step_marker: Optional[str] = None


@dataclass
class InitialIssueState:
    """Startup-only snapshot parsed once from the release issue body and initial comments."""

    checked_steps: set[str] = field(default_factory=set)
    body_prs: dict[str, PullRequestRef] = field(default_factory=dict)
    comments: list[IssueComment] = field(default_factory=list)

    def is_checked(self, step_id: str) -> bool:
        return step_id in self.checked_steps

    def pr_ref(self, step_id: str) -> Optional[PullRequestRef]:
        return self.body_prs.get(step_id)


def parse_checklist(issue_body: str) -> list[ChecklistItem]:
    items: list[ChecklistItem] = []
    for line in checklist_section(issue_body).splitlines():
        match = CHECKLIST_LINE_RE.match(line)
        if not match:
            continue
        checked = match.group(1).lower() == "x"
        text = match.group(2)
        id_match = STEP_ID_RE.match(text)
        step_id = id_match.group(1) if id_match else None
        marker_match = STEP_MARKER_RE.search(text)
        step_marker = marker_match.group(1) if marker_match else None
        items.append(ChecklistItem(checked=checked, text=text, step_id=step_id, step_marker=step_marker))
    return items


def find_checklist_item(items: list[ChecklistItem], step: Step) -> Optional[ChecklistItem]:
    """Find a checklist item by explicit numeric ID, falling back to Step metadata."""
    for item in items:
        if item.step_id == step.id:
            return item

    if step.marker:
        for item in items:
            if item.step_marker == step.marker:
                return item

    if isinstance(step, PRStep) and step.pr_example_hint:
        for item in items:
            if step.pr_example_hint in item.text:
                return item

    if step.text_hints:
        for item in items:
            lowered = item.text.lower()
            if all(hint.lower() in lowered for hint in step.text_hints):
                return item

    return None


def parse_initial_issue_state(
    issue_body: str,
    graph: ReleaseGraph,
    kueue_repo: str = DEFAULT_REPO,
    comments: Optional[list[IssueComment]] = None,
) -> InitialIssueState:
    """Parse startup checkboxes, linked PR references, and initial comments in a single pass."""
    items = parse_checklist(issue_body)
    checked_steps: set[str] = set()
    body_prs: dict[str, PullRequestRef] = {}
    for step_id, step in graph.items():
        item = find_checklist_item(items, step)
        if item and item.checked:
            checked_steps.add(step_id)
        if item and isinstance(step, PRStep) and step.pr_default_repo:
            text = re.split(r"<!--\s*example\b", item.text, maxsplit=1)[0]
            default_repo = step.pr_default_repo.format(kueue_repo=kueue_repo)
            pr_ref = parse_pr_ref_text(text, default_repo)
            if pr_ref is not None:
                body_prs[step_id] = pr_ref
    return InitialIssueState(
        checked_steps=checked_steps,
        body_prs=body_prs,
        comments=list(comments or ()),
    )


def local_script_completion_reason(
    state: InitialIssueState,
    graph: ReleaseGraph,
    step_id: str,
) -> Optional[str]:
    """Return a completion reason if a local_script step's downstream PRStep already has a PR."""
    for child_id, child in graph.items():
        if not isinstance(child, PRStep) or step_id not in child.required_steps:
            continue
        pr = state.pr_ref(child_id)
        if pr is not None:
            return f"already completed (PR {pr.display} linked on step [{child_id}])"
        if state.is_checked(child_id):
            return f"already completed (downstream step [{child_id}] is checked off)"
    return None


def step_completion_reason(
    state: InitialIssueState,
    graph: ReleaseGraph,
    step_id: str,
    pr_is_merged: Optional[Callable[[PullRequestRef], bool]] = None,
) -> Optional[str]:
    """Return a reason string if `step_id` is already complete at startup."""
    if state.is_checked(step_id):
        return "already checked off on the issue"

    step = graph.get(step_id)
    if step is None:
        return None

    if isinstance(step, PrereqStep):
        return None

    if isinstance(step, ChatOpsStep) and command_succeeded_in_comments(state.comments, step):
        return "already succeeded in issue comments"

    if isinstance(step, LocalScriptStep):
        return local_script_completion_reason(state, graph, step_id)

    if isinstance(step, PRStep) and pr_is_merged is not None:
        pr = state.pr_ref(step_id)
        if pr is not None and pr_is_merged(pr):
            return f"already completed (PR {pr.display} is merged)"

    return None


def check_readiness(state: InitialIssueState, graph: ReleaseGraph) -> list[str]:
    """Verify required prereq steps in `graph` are checked off at startup."""
    missing: list[str] = []
    for step_id, step in graph.items():
        if not isinstance(step, PrereqStep) or step.optional:
            continue
        if step_completion_reason(state, graph, step_id) is None:
            missing.append(f"[{step_id}] {step.description}")
    return missing


def find_unchecked_startup_steps(
    state: InitialIssueState,
    graph: ReleaseGraph,
    pr_is_merged: Optional[Callable[[PullRequestRef], bool]] = None,
    is_latest: Optional[Callable[[], bool]] = None,
) -> list[tuple[str, str]]:
    """Return `(step_id, message)` for missing prereqs and unchecked prior steps before checked items."""
    unchecked: dict[str, str] = {}

    for step_id, step in graph.items():
        if not isinstance(step, PrereqStep) or step.optional:
            continue
        if step_completion_reason(state, graph, step_id) is None:
            unchecked[step_id] = f"Missing pre-requisite: [{step_id}] {step.description}"

    pr_cache: dict[PullRequestRef, bool] = {}
    latest_cache: list[bool] = []

    def _cached_pr_is_merged(pr: PullRequestRef) -> bool:
        if pr not in pr_cache:
            pr_cache[pr] = bool(pr_is_merged(pr)) if pr_is_merged is not None else False
        return pr_cache[pr]

    def _cached_is_latest() -> bool:
        if not latest_cache:
            latest_cache.append(bool(is_latest()) if is_latest is not None else True)
        return latest_cache[0]

    for step_id, step in graph.items():
        if not state.is_checked(step_id):
            continue
        pending_reqs = list(step.required_steps)
        visited: set[str] = set()
        while pending_reqs:
            req_id = pending_reqs.pop(0)
            if req_id in visited:
                continue
            visited.add(req_id)
            req_step = graph.get(req_id)
            if req_step is not None and req_step.only_if_latest and not _cached_is_latest():
                pending_reqs.extend(req_step.required_steps)
                continue
            if step_completion_reason(state, graph, req_id, pr_is_merged=_cached_pr_is_merged) is None:
                req_desc = req_step.description if req_step else req_id
                unchecked.setdefault(
                    req_id,
                    f"Step [{step_id}] ({step.description}) is marked done, "
                    f"but required step [{req_id}] ({req_desc}) is not completed.",
                )
                if req_step is not None:
                    pending_reqs.extend(req_step.required_steps)

    return sorted(unchecked.items(), key=lambda item: step_key(item[0]))


def verify_issue(
    state: InitialIssueState,
    graph: ReleaseGraph,
    pr_is_merged: Optional[Callable[[PullRequestRef], bool]] = None,
    is_latest: Optional[Callable[[], bool]] = None,
) -> list[str]:
    """Verify startup issue consistency: required prereqs and checked-step dependencies."""
    return [
        message
        for _step_id, message in find_unchecked_startup_steps(
            state, graph, pr_is_merged=pr_is_merged, is_latest=is_latest
        )
    ]


def is_latest_semver(version: Version, published_tags: list[str]) -> bool:
    """Return True if `version` is >= every valid semver tag in `published_tags`."""
    for tag in published_tags:
        try:
            other = parse_version(tag)
        except ValueError:
            continue
        if other.tuple > version.tuple:
            return False
    return True


class ReleaseCoordinator:
    """Top-level orchestrator wiring ReleaseAPIHandler, CLIHandler, ReleaseGraph, Steps, and Handles."""

    def __init__(
        self,
        version: Version,
        github_user: str,
        api: ReleaseAPIHandler,
        cli: CLIHandler,
        poll_interval: int = DEFAULT_POLL_INTERVAL,
        skip_readiness_check: bool = False,
        graph: Optional[ReleaseGraph] = None,
        now_fn: Optional[Callable[[], datetime]] = None,
    ) -> None:
        cleaned_user = github_user.strip()
        if not cleaned_user:
            raise ValueError("GitHub user must be non-empty.")
        self.version = version
        self.github_user: str = cleaned_user
        self.api = api
        self.cli = cli
        self.poll_interval = poll_interval
        self.skip_readiness_check = skip_readiness_check
        self.graph: ReleaseGraph = graph if graph is not None else ReleaseGraph(version=version)
        self.now_fn: Callable[[], datetime] = now_fn or (lambda: datetime.now(timezone.utc))
        self.context: Optional[ReleaseContext] = None
        self._initial_state: InitialIssueState = InitialIssueState()
        self._step_prs: dict[str, PullRequestRef] = {}
        self._pending_steps: dict[str, PendingStepHandle] = {}

    def run(self) -> None:
        # --- Phase 1: Startup ---
        if not validate_author(self.github_user, allow_human=True):
            raise RuntimeError(
                f"GitHub user {self.github_user!r} is not authorized in OWNERS_ALIASES "
                f"({', '.join(AUTHORIZED_RELEASE_ALIASES)}) to run the release coordinator."
            )
        api_user = self.api.current_user()
        if api_user.lower() != self.github_user.lower():
            raise RuntimeError(
                f"Configured GitHub user {self.github_user!r} does not match the authenticated "
                f"GitHub API user {api_user!r}."
            )
        number, title, url = self.api.find_release_issue(self.version)
        self.context = ReleaseContext(
            version=self.version,
            repo=self.api.repo,
            issue_number=number,
            issue_title=title,
            issue_url=url,
        )
        self.cli.info(f"📦 Found release issue #{number}: {title}")
        self.cli.info(f"   URL: {url}")
        self.cli.info(f"   Release type: {'patch' if self.version.is_patch else 'major/minor'}")

        body = self.api.get_issue_body(number)
        if not self.graph:
            template_graph = build_release_graph(
                TEMPLATE_PATH.read_text(encoding="utf-8"), version=self.version
            )
            verify_issue_matches_template(body, template_graph, self.version)
            self.graph = template_graph

        initial_comments = self.api.list_issue_comments(number)
        self._initial_state = parse_initial_issue_state(
            body, self.graph, self.api.repo, comments=initial_comments
        )
        self._step_prs = dict(self._initial_state.body_prs)

        self.cli.print_flow(self.version.raw, self.graph.visualize())

        if not self.skip_readiness_check:
            unchecked = self._find_unchecked_startup_steps()
            if unchecked:
                descriptions = [desc for _sid, desc in unchecked]
                if self.cli.confirm_unchecked_steps(descriptions):
                    for sid, _desc in unchecked:
                        self._initial_state.checked_steps.add(sid)
                    self.cli.info("✅ Confirmed unchecked steps as done — proceeding.")
                else:
                    details = "\n".join(f"   - {desc}" for desc in descriptions)
                    raise IssueVerificationError(
                        "Release issue verification failed:\n"
                        f"{details}\n\n"
                        "Fix the above issues (or pass --skip-readiness-check) and re-run."
                    )
            else:
                self.cli.info("✅ Release issue verification passed.")

        # --- Phase 2: Runtime execution ---
        for step_id, step in self.graph.items():
            self._execute_step(step_id, step)
        self._wait_for_pending_steps()
        self.cli.info(f"\n🎉 Release {self.version.raw} complete!")

    def _find_unchecked_startup_steps(self) -> list[tuple[str, str]]:
        def _pr_is_merged(pr: PullRequestRef) -> bool:
            try:
                state, _url = self.api.get_pr_state(pr)
            except RuntimeError:
                return False
            return state == "MERGED"

        def _is_latest() -> bool:
            return is_latest_semver(self.version, self.api.list_published_release_tags())

        return find_unchecked_startup_steps(
            self._initial_state,
            self.graph,
            pr_is_merged=_pr_is_merged,
            is_latest=_is_latest,
        )

    def _execute_step(self, step_id: str, step: Step) -> None:
        assert self.context is not None
        if step.required_steps:
            self._wait_for_pending_steps(step_ids=step.required_steps, before_step_id=step_id)

        if not self._should_skip_step(step_id, step):
            if step.optional and not self.cli.confirm_optional(
                step_id, self.context.format(step.description)
            ):
                return
            handle = self._dispatch_step(step_id, step)
            if handle is not None:
                self._pending_steps[step_id] = handle

        if step.close_issue_after:
            self._wait_for_pending_steps()
            self._finalize_issue(step_id, step)

    def _dispatch_step(self, step_id: str, step: Step) -> Optional[PendingStepHandle]:
        assert self.context is not None
        handle, pr = step.execute(
            self.context,
            api=self.api,
            cli=self.cli,
            now=self.now_fn(),
            github_user=self.github_user,
            step_prs=self._step_prs,
        )
        if pr is not None:
            self._step_prs[step_id] = pr
        return handle

    def _ordered_pending_handles(self) -> list[PendingStepHandle]:
        return [self._pending_steps[sid] for sid in sorted(self._pending_steps, key=step_key)]

    def _wait_for_pending_steps(
        self,
        step_ids: Optional[tuple[str, ...]] = None,
        before_step_id: Optional[str] = None,
    ) -> None:
        target_ids = set(self._pending_steps) if step_ids is None else set(step_ids)
        if not any(sid in self._pending_steps for sid in target_ids):
            return

        self.cli.print_pending_wait(
            [h.wait_message() for h in self._ordered_pending_handles()], before_step_id
        )

        while any(sid in self._pending_steps for sid in target_ids):
            cmd = self.cli.wait_for_command(self.poll_interval)
            if cmd is not None:
                should_poll = self._handle_wait_command(
                    cmd, self._ordered_pending_handles(), before_step_id
                )
                if not should_poll:
                    continue

            handles = self._ordered_pending_handles()
            done: list[tuple[PendingStepHandle, Optional[str]]] = []
            waiting: list[PendingStepHandle] = []
            failed: list[tuple[PendingStepHandle, Optional[str]]] = []
            for handle in handles:
                status, detail = self._check_pending_step(handle, active_handles=handles)
                if status == "done":
                    done.append((handle, detail))
                elif status == "failed":
                    failed.append((handle, detail))
                else:
                    waiting.append(handle)

            changed = bool(done)
            for handle, detail in done:
                self.cli.info(handle.completed_message(detail))
            self._pending_steps = {h.step_id: h for h in waiting}

            for handle, detail in failed:
                next_handle, handle_changed = self._resolve_failed_handle(handle, detail)
                changed = changed or handle_changed
                if next_handle is not None:
                    self._pending_steps[next_handle.step_id] = next_handle

            if changed and any(sid in self._pending_steps for sid in target_ids):
                self.cli.print_pending_wait(
                    [h.wait_message() for h in self._ordered_pending_handles()], before_step_id
                )

    def _handle_wait_command(
        self,
        cmd: WaitCommand,
        pending_handles: list[PendingStepHandle],
        before_step_id: Optional[str],
    ) -> bool:
        """Process a live wait-loop command. Return True to poll immediately, False to keep waiting."""
        assert self.context is not None
        if cmd.kind == "quit":
            raise AbortRelease("Aborted by user while waiting.")
        if cmd.kind == "help":
            self.cli.info(
                "Commands while waiting:\n"
                "  step <id> --set-pr <pr>  Update the PR tracked for a PR step (e.g. step 5.2 --set-pr #1234)\n"
                "  status                   Show pending operations and poll now\n"
                "  q / quit                 Abort coordinator"
            )
            return False
        if cmd.kind == "status":
            self.cli.print_pending_wait([h.wait_message() for h in pending_handles], before_step_id)
            return True
        if cmd.kind == "set_pr":
            assert cmd.step_id is not None and cmd.raw_pr is not None
            step = self.graph.get(cmd.step_id)
            if not isinstance(step, PRStep) or not step.pr_default_repo:
                self.cli.info(f"⚠️ Step [{cmd.step_id}] is not a PR wait step.")
                return False
            default_repo = self.context.format(step.pr_default_repo)
            pr = parse_pr_ref_text(cmd.raw_pr, default_repo)
            if pr is None:
                self.cli.info(f"⚠️ Could not parse PR reference from {cmd.raw_pr!r}.")
                return False
            self._step_prs[cmd.step_id] = pr
            for handle in pending_handles:
                if isinstance(handle, PRHandle) and handle.step_id == cmd.step_id:
                    handle.set_pr(pr)
                    self.cli.info(f"ℹ️ Step [{cmd.step_id}]: Updated tracked PR to {pr.display}.")
                    return True
            self.cli.info(f"ℹ️ Step [{cmd.step_id}]: Recorded PR {pr.display} for upcoming wait.")
            return False
        self.cli.info(f"Unknown command: {cmd.raw_input!r}. Type `help` for available commands.")
        return False

    @staticmethod
    def _has_earlier_chatops_handle(
        handle: PendingStepHandle, active_handles: list[PendingStepHandle]
    ) -> bool:
        """Return True if an earlier-triggered ChatOpsHandle is still active on this issue."""
        if not isinstance(handle, ChatOpsHandle):
            return False
        handle_key = step_key(handle.step_id)
        for other in active_handles:
            if not isinstance(other, ChatOpsHandle) or other.step_id == handle.step_id:
                continue
            other_key = step_key(other.step_id)
            if other.trigger_time is not None and handle.trigger_time is not None:
                if (other.trigger_time, other_key) < (handle.trigger_time, handle_key):
                    return True
            elif other_key < handle_key:
                return True
        return False

    def _check_pending_step(
        self,
        handle: PendingStepHandle,
        *,
        active_handles: Optional[list[PendingStepHandle]] = None,
    ) -> tuple[str, Optional[str]]:
        assert self.context is not None
        other_active = self._has_earlier_chatops_handle(handle, active_handles or [])
        try:
            return handle.check(
                ctx=self.context,
                api=self.api,
                cli=self.cli,
                now=self.now_fn(),
                other_chatops_active=other_active,
            )
        except RuntimeError as err:
            if isinstance(handle, PRHandle) and "HTTP 404" in str(err):
                return "failed", str(err)
            self.cli.warn(
                f"⚠️ Step [{handle.step_id}]: Transient error while polling (will retry): {err}"
            )
            return "pending", None

    def _resolve_failed_handle(
        self,
        handle: PendingStepHandle,
        detail: Optional[str],
    ) -> tuple[Optional[PendingStepHandle], bool]:
        assert self.context is not None
        action = self.cli.prompt_on_failure(
            handle.step_id,
            detail or "Command failed.",
            allow_skip=handle.step.optional,
        )
        if action == "skip":
            return None, True

        new_handle = handle.retry(
            self.context,
            api=self.api,
            cli=self.cli,
            now=self.now_fn(),
        )
        if new_handle is None:
            return None, True
        return new_handle, new_handle.wait_message() != handle.wait_message()

    def _poll_pending_step(
        self,
        handle: PendingStepHandle,
        *,
        active_handles: Optional[list[PendingStepHandle]] = None,
    ) -> tuple[Optional[PendingStepHandle], bool]:
        """Poll a single pending handle, returning `(next_handle_or_None, wait_banner_changed)`."""
        status, detail = self._check_pending_step(handle, active_handles=active_handles)
        if status == "done":
            self.cli.info(handle.completed_message(detail))
            return None, True
        if status != "failed":
            return handle, False
        return self._resolve_failed_handle(handle, detail)

    def _refresh_issue_state(self) -> None:
        assert self.context is not None
        try:
            body = self.api.get_issue_body(self.context.issue_number)
        except RuntimeError as err:
            self.cli.warn(
                f"⚠️ Failed to refresh issue #{self.context.issue_number} body "
                f"(continuing with cached state): {err}"
            )
            return
        fresh = parse_initial_issue_state(body, self.graph, self.api.repo)
        self._initial_state.checked_steps |= fresh.checked_steps
        for sid, pr in fresh.body_prs.items():
            self._initial_state.body_prs.setdefault(sid, pr)
            self._step_prs.setdefault(sid, pr)

    def _should_skip_step(self, step_id: str, step: Step) -> bool:
        if isinstance(step, PrereqStep):
            return True
        reason = step_completion_reason(self._initial_state, self.graph, step_id)
        if reason is None:
            self._refresh_issue_state()
            reason = step_completion_reason(self._initial_state, self.graph, step_id)
        if reason is not None:
            self.cli.info(f"✅ Step [{step_id}] is {reason} — skipping.")
            return True
        if step.only_if_latest:
            published_tags = self.api.list_published_release_tags()
            if not is_latest_semver(self.version, published_tags):
                self.cli.info(
                    f"↪ Step [{step_id}]: {self.version.raw} is not the latest published release — "
                    f"skipping {step.description}."
                )
                return True
        return False

    def _finalize_issue(self, step_id: str, step: Step) -> None:
        assert self.context is not None
        msg = self.context.format(step.confirm_message or "Close release issue #{issue_number}?")
        if self.cli.confirm_finalize(step_id, msg):
            self.api.close_issue(self.context.issue_number)
            self.cli.info(f"✅ Closed issue #{self.context.issue_number}.")
        else:
            self.cli.info(f"↪ Leaving issue #{self.context.issue_number} open.")


def build_arg_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    parser.add_argument(
        "version",
        help="Release version to process (format: vX.Y.Z, e.g. v0.20.8).",
    )
    parser.add_argument(
        "--user",
        required=True,
        help="GitHub username running the release coordinator (must be authorized in OWNERS_ALIASES).",
    )
    parser.add_argument(
        "--poll-interval",
        type=int,
        default=DEFAULT_POLL_INTERVAL,
        help=f"Seconds between GitHub polling checks (default: {DEFAULT_POLL_INTERVAL}).",
    )
    parser.add_argument(
        "--repo",
        default=DEFAULT_REPO,
        help=f"GitHub repository in OWNER/REPO format (default: {DEFAULT_REPO}).",
    )
    parser.add_argument(
        "--skip-readiness-check",
        action="store_true",
        help="Skip verifying that checklist steps 1-4 are completed before starting.",
    )
    parser.add_argument(
        "--api-url",
        default=DEFAULT_API_URL,
        help=f"Base URL for the GitHub REST API (default: {DEFAULT_API_URL}).",
    )
    parser.add_argument(
        "--retry-attempts",
        type=int,
        default=DEFAULT_RETRY_ATTEMPTS,
        help=f"Number of retries for transient GitHub API GET errors (default: {DEFAULT_RETRY_ATTEMPTS}; 0 disables retries).",
    )
    return parser


def main(argv: Optional[list[str]] = None) -> int:
    parser = build_arg_parser()
    args = parser.parse_args(argv)
    try:
        normalized_api_url = normalize_api_url(args.api_url)
    except ValueError as err:
        parser.error(str(err))
    is_default_api = normalized_api_url == DEFAULT_API_URL
    if args.poll_interval < (1 if is_default_api else 0):
        if is_default_api:
            parser.error("--poll-interval must be >= 1 when using the default GitHub API.")
        parser.error("--poll-interval must be >= 0.")
    if args.retry_attempts < 0:
        parser.error("--retry-attempts must be >= 0.")
    github_user = args.user.strip()
    if not github_user:
        parser.error("--user must be a non-empty GitHub username.")
    try:
        version = parse_version(args.version)
    except ValueError as err:
        parser.error(str(err))

    try:
        api = GitHubClient(
            repo=args.repo,
            api_url=normalized_api_url,
            user=github_user,
            retry_attempts=args.retry_attempts,
        )
    except ValueError as err:
        parser.error(str(err))
    except RuntimeError as err:
        print(f"\n❌ {err}", file=sys.stderr)
        return 1
    cli = TerminalCLIHandler(
        repo_root=REPO_ROOT,
        is_mock_api=api.is_mock_api,
    )
    coordinator = ReleaseCoordinator(
        version=version,
        github_user=github_user,
        api=api,
        cli=cli,
        poll_interval=args.poll_interval,
        skip_readiness_check=args.skip_readiness_check,
    )
    try:
        coordinator.run()
    except AbortRelease as err:
        print(f"\n🛑 {err}")
        return 130
    except (KeyboardInterrupt, EOFError):
        print("\n🛑 Interrupted by user.")
        return 130
    except (RuntimeError, ValueError) as err:
        print(f"\n❌ {err}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
