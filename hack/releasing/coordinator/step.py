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

"""Release checklist Step models, execution logic, and pending step handles."""

from __future__ import annotations

from abc import ABC, abstractmethod
from dataclasses import dataclass, field
from datetime import datetime, timezone
from pathlib import Path
import re
import shlex
import sys
from typing import TYPE_CHECKING, Callable, Optional, Union

_RELEASING_DIR = str(Path(__file__).resolve().parent.parent)
if _RELEASING_DIR not in sys.path:
    sys.path.insert(0, _RELEASING_DIR)

from chatops_commands import parse_chatops_command

if TYPE_CHECKING:
    from coordinator import GitHubClient, ReleaseCoordinator
    from release_graph import Version

VALID_STEP_KINDS = frozenset({"prereq", "chatops", "local_script", "wait_pr", "manual"})
VALID_APPLIES_TO = frozenset({"all", "patch", "major_minor"})

# Historic release-utils.yml startup latency (comment -> first "🔄" Release Log entry)
# is ~19-39s (median ~28s). Warn at 90s (~3x median) and time out at 300s (5 min).
CHATOPS_START_WARN_SECONDS = 90
CHATOPS_START_TIMEOUT_SECONDS = 300

PR_URL_RE = re.compile(r"https://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/pull/(\d+)")
PR_REF_RE = re.compile(r"(?:([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+))?#(\d+)")
FAILURE_COMMENT_RUN_RE = re.compile(r"/actions/runs/\d+")


class AbortRelease(Exception):
    """Raised when the operator chooses to quit the coordinator."""


@dataclass
class ReleaseLogEntry:
    title: str
    timestamp: Optional[str]
    run_id: Optional[str]
    action_link: Optional[str]
    body: str


@dataclass(frozen=True)
class IssueComment:
    """Minimal representation of a GitHub issue comment."""

    id: int
    body: str
    created_at: Optional[datetime]
    author: str = ""


def parse_utc_timestamp(raw: Optional[str]) -> Optional[datetime]:
    """Parse a GitHub ISO-8601 or Release Log UTC timestamp into a timezone-aware UTC datetime."""
    if not raw:
        return None
    text = raw.strip()
    if not text:
        return None
    try:
        dt = datetime.fromisoformat(text.replace("Z", "+00:00"))
        return dt.astimezone(timezone.utc) if dt.tzinfo else dt.replace(tzinfo=timezone.utc)
    except ValueError:
        pass
    try:
        return datetime.strptime(text, "%Y-%m-%d %H:%M:%S UTC").replace(tzinfo=timezone.utc)
    except ValueError:
        return None


def comment_triggers_command(body: str, command: str) -> bool:
    """Return True if an issue comment body selects `/<command>` under release-utils.yml rules."""
    return parse_chatops_command(body) == command


def is_workflow_failure_comment(comment: IssueComment) -> bool:
    """Return True if an issue comment looks like a workflow failure report (e.g. validation failure)."""
    return "❌" in comment.body and bool(FAILURE_COMMENT_RUN_RE.search(comment.body))


def find_failure_comment_after(
    comments: list[IssueComment],
    after_comment: Optional[IssueComment] = None,
    after_time: Optional[datetime] = None,
) -> Optional[IssueComment]:
    """Return the latest workflow failure comment posted after `after_comment` or `after_time`."""
    for comment in reversed(comments):
        if after_comment is not None and comment.id and after_comment.id:
            if comment.id <= after_comment.id:
                break
        elif after_time is not None:
            if comment.created_at is None or comment.created_at < after_time:
                continue
        if is_workflow_failure_comment(comment):
            return comment
    return None


def _has_other_in_progress_chatops(state: ReleaseIssue, command: str) -> bool:
    """Return True if a different ChatOps command currently has an active 🔄 Release Log entry."""
    own_title = command_log_title(command)
    for title, entry in state.log_entries.items():
        if title == own_title:
            continue
        if "🔄" in entry.body:
            return True
    return False


def find_unlogged_command_comment(
    comments: list[IssueComment],
    command: str,
    before_entry: Optional[ReleaseLogEntry],
    before_auth: Optional[ReleaseLogEntry],
) -> Optional[IssueComment]:
    """Return the latest `/<command>` comment posted after the last logged run, if any."""
    cutoffs: list[datetime] = []
    for entry in (before_entry, before_auth):
        if entry is None:
            continue
        parsed = parse_utc_timestamp(entry.timestamp)
        if parsed is None:
            # A prior log entry exists without a parseable timestamp; cannot safely prove a comment is newer.
            return None
        cutoffs.append(parsed)
    cutoff = max(cutoffs) if cutoffs else None

    for comment in reversed(comments):
        if not comment_triggers_command(comment.body, command):
            continue
        if cutoff is None:
            return comment
        if comment.created_at is not None and comment.created_at > cutoff:
            return comment
    return None


@dataclass(frozen=True)
class PullRequestRef:
    repo: str
    number: int

    @property
    def display(self) -> str:
        return f"{self.repo}#{self.number}"


@dataclass(frozen=True)
class ParsedStepState:
    """Parsed per-step state extracted once from the release issue body."""

    checked: bool = False
    pr_ref: Optional[PullRequestRef] = None


@dataclass(frozen=True)
class ReleaseIssue:
    """Release issue metadata and parsed checklist / Release Log snapshot."""

    number: int = 0
    title: str = ""
    url: str = ""
    steps: dict[str, ParsedStepState] = field(default_factory=dict)
    log_entries: dict[str, ReleaseLogEntry] = field(default_factory=dict)

    def is_checked(self, step_id: str) -> bool:
        state = self.steps.get(step_id)
        return bool(state and state.checked)

    def pr_ref(self, step_id: str) -> Optional[PullRequestRef]:
        state = self.steps.get(step_id)
        return state.pr_ref if state else None

    def log_entry(self, title: str) -> Optional[ReleaseLogEntry]:
        return self.log_entries.get(title)


def command_log_title(command: str) -> str:
    return command.replace("-", " ").capitalize()


def parse_pr_ref_text(text: str, default_repo: str) -> Optional[PullRequestRef]:
    url_match = PR_URL_RE.search(text)
    if url_match:
        return PullRequestRef(repo=url_match.group(1), number=int(url_match.group(2)))
    ref_match = PR_REF_RE.search(text)
    if ref_match:
        repo = ref_match.group(1) or default_repo
        return PullRequestRef(repo=repo, number=int(ref_match.group(2)))
    bare_num = re.fullmatch(r"\s*(\d+)\s*", text)
    if bare_num:
        return PullRequestRef(repo=default_repo, number=int(bare_num.group(1)))
    return None


def entry_is_newer(
    current: ReleaseLogEntry, previous: Optional[ReleaseLogEntry]
) -> bool:
    if previous is None:
        return True
    if current.run_id and previous.run_id and current.run_id != previous.run_id:
        return True
    if current.timestamp and previous.timestamp and current.timestamp != previous.timestamp:
        return True
    return current.body != previous.body


def chatops_log_succeeded(release_issue: ReleaseIssue, step: Step) -> bool:
    """Return True if the active Release Log already reports success for a ChatOps-backed step."""
    if step.kind == "chatops" and isinstance(step.command, str):
        command = step.command
    elif step.kind == "prereq" and step.marker:
        command = step.marker
    else:
        return False

    entry = release_issue.log_entry(command_log_title(command))
    if entry is None:
        return False
    if any(m in entry.body for m in step.in_progress_markers):
        return False
    if any(m in entry.body for m in step.failure_markers):
        return False
    return any(m in entry.body for m in step.success_markers)


class PendingStepHandle(ABC):
    """Interface for asynchronous release steps tracked in `ReleaseCoordinator._pending_steps`."""

    step_id: str
    step: Step

    @abstractmethod
    def wait_message(self) -> str:
        """Single-operation waiting banner."""

    @abstractmethod
    def completed_message(self, detail: Optional[str] = None) -> str:
        """Completion message printed when this step finishes."""

    @abstractmethod
    def check(self, gh: GitHubClient, state: ReleaseIssue) -> tuple[str, Optional[str]]:
        """Evaluate handle status against latest issue state: ('done'|'failed'|'pending', detail)."""

    @abstractmethod
    def retry(self, coordinator: ReleaseCoordinator) -> Optional[PendingStepHandle]:
        """Handle failure interactively and return a replacement handle or None if resolved."""


@dataclass
class ChatOpsHandle(PendingStepHandle):
    step_id: str
    step: ChatOpsStep
    command: str
    before_entry: Optional[ReleaseLogEntry]
    before_auth_entry: Optional[ReleaseLogEntry]
    attached: bool = False
    trigger_comment: Optional[IssueComment] = None
    trigger_time: Optional[datetime] = None
    start_warn_seconds: float = CHATOPS_START_WARN_SECONDS
    start_timeout_seconds: float = CHATOPS_START_TIMEOUT_SECONDS
    now_fn: Callable[[], datetime] = field(default=lambda: datetime.now(timezone.utc))
    unlogged_elapsed_seconds: float = 0.0
    _last_check_time: Optional[datetime] = None
    _warned_start_delay: bool = False

    def wait_message(self) -> str:
        return f"⏳ Step [{self.step_id}]: Waiting for `/{self.command}` to complete..."

    def completed_message(self, detail: Optional[str] = None) -> str:
        return detail or f"✅ Step [{self.step_id}] (`/{self.command}`) completed."

    def check(
        self,
        gh: GitHubClient,
        state: ReleaseIssue,
        *,
        other_chatops_active: bool = False,
    ) -> tuple[str, Optional[str]]:
        """Evaluate this ChatOpsHandle against the latest ReleaseIssue state."""
        if state.is_checked(self.step_id):
            return "done", None

        auth_entry = state.log_entry("Authorization")
        if auth_entry and entry_is_newer(auth_entry, self.before_auth_entry):
            if "❌" in auth_entry.body:
                return "failed", f"{auth_entry.body}\nRun: {auth_entry.action_link or 'n/a'}"

        title = command_log_title(self.command)
        entry = state.log_entry(title)
        if not entry or (not self.attached and not entry_is_newer(entry, self.before_entry)):
            return self._check_unlogged(gh, state, other_chatops_active=other_chatops_active)

        if any(m in entry.body for m in self.step.in_progress_markers):
            if entry.run_id:
                status, conclusion = gh.get_run_status(entry.run_id)
                if status == "completed" and conclusion != "success":
                    return (
                        "failed",
                        f"Workflow run {entry.action_link or entry.run_id} ended with "
                        f"conclusion={conclusion!r}.",
                    )
            return "pending", None

        if any(m in entry.body for m in self.step.failure_markers):
            return (
                "failed",
                f"/{self.command} reported failure.\nRun: {entry.action_link or 'n/a'}\n{entry.body}",
            )

        if any(m in entry.body for m in self.step.success_markers):
            return "done", None

        return "pending", None

    def _check_unlogged(
        self,
        gh: GitHubClient,
        state: ReleaseIssue,
        *,
        other_chatops_active: bool = False,
    ) -> tuple[str, Optional[str]]:
        """Check for failure comments or startup delay/timeout when no Release Log entry exists yet."""
        if self.trigger_comment is not None or self.trigger_time is not None:
            comments = gh.list_issue_comments(state.number)
            failure_comment = find_failure_comment_after(
                comments,
                after_comment=self.trigger_comment,
                after_time=self.trigger_time,
            )
            if failure_comment is not None:
                return (
                    "failed",
                    f"/{self.command} failed before logging to Release Log:\n{failure_comment.body}",
                )

            queued_behind_other = other_chatops_active or _has_other_in_progress_chatops(state, self.command)
            now = self.now_fn()
            if self._last_check_time is None:
                if not queued_behind_other and self.trigger_time is not None:
                    self.unlogged_elapsed_seconds += max(0.0, (now - self.trigger_time).total_seconds())
                self._last_check_time = now
            else:
                delta = max(0.0, (now - self._last_check_time).total_seconds())
                self._last_check_time = now
                if not queued_behind_other:
                    self.unlogged_elapsed_seconds += delta

            if self.unlogged_elapsed_seconds >= self.start_timeout_seconds:
                return (
                    "failed",
                    f"Timed out after {int(self.unlogged_elapsed_seconds)}s waiting for "
                    f"'/{self.command}' to appear in the Release Log (no in-progress, success, "
                    "or failure entry found). Check the GitHub Actions tab before retrying.",
                )

            if not self._warned_start_delay and self.unlogged_elapsed_seconds >= self.start_warn_seconds:
                self._warned_start_delay = True
                print(
                    f"⚠️ Step [{self.step_id}]: '/{self.command}' has not appeared in the "
                    f"Release Log after {int(self.unlogged_elapsed_seconds)}s "
                    f"(normal startup is ~30s; will time out at {int(self.start_timeout_seconds)}s)."
                )

        return "pending", None

    def retry(self, coordinator: ReleaseCoordinator) -> Optional[PendingStepHandle]:
        return self.step.retry(coordinator, self.step_id)


@dataclass
class PrWaitHandle(PendingStepHandle):
    step_id: str
    step: WaitPrStep
    pr: PullRequestRef
    last_issue_pr: Optional[PullRequestRef]

    def wait_message(self) -> str:
        return f"⏳ Step [{self.step_id}]: Waiting for PR {self.pr.display} to merge..."

    def completed_message(self, detail: Optional[str] = None) -> str:
        return detail or f"✅ Step [{self.step_id}] is now checked off — continuing."

    def check(self, gh: GitHubClient, state: ReleaseIssue) -> tuple[str, Optional[str]]:
        """Evaluate this PrWaitHandle against the latest ReleaseIssue and GitHub PR state."""
        if state.is_checked(self.step_id):
            return "done", f"✅ Step [{self.step_id}] is now checked off — continuing."

        updated_issue_pr = state.pr_ref(self.step_id)
        if updated_issue_pr != self.last_issue_pr:
            old_label = self.last_issue_pr.display if self.last_issue_pr else "none"
            new_label = updated_issue_pr.display if updated_issue_pr else "none"
            return (
                "failed",
                f"PR reference in issue #{state.number} changed from "
                f"{old_label} to {new_label} (currently tracking {self.pr.display}).",
            )

        pr_state, url = gh.get_pr_state(self.pr)
        if pr_state == "MERGED":
            return "done", f"✅ Step [{self.step_id}]: PR {url} is merged."
        if pr_state == "CLOSED":
            return "failed", f"PR {url} was closed without being merged."
        return "pending", None

    def retry(self, coordinator: ReleaseCoordinator) -> Optional[PendingStepHandle]:
        return self.step.retry(coordinator, self)


@dataclass(frozen=True)
class Step:
    """Declarative definition of a single release checklist step."""

    kind: str  # "prereq" | "chatops" | "local_script" | "wait_pr" | "manual"
    description: str
    id: str = ""
    marker: Optional[str] = None
    command: Optional[Union[str, tuple[str, ...]]] = None
    pr_example_hint: Optional[str] = None
    pr_default_repo: Optional[str] = None
    text_hints: tuple[str, ...] = ()
    wait_for_user_confirm: bool = False
    confirm_message: Optional[str] = None
    applies_to: str = "all"  # "all" | "patch" | "major_minor"
    optional: bool = False
    only_if_latest: bool = False
    required_steps: tuple[str, ...] = ()
    close_issue_after: bool = False
    success_markers: tuple[str, ...] = ("✅",)
    failure_markers: tuple[str, ...] = ("❌",)
    in_progress_markers: tuple[str, ...] = ("🔄",)

    def is_applicable(self, version: Version) -> bool:
        if self.applies_to == "patch":
            return version.is_patch
        if self.applies_to == "major_minor":
            return version.is_major_or_minor
        return True

    def validate_kind(self, step_id: str) -> list[str]:
        """Validate kind-specific invariants for this step."""
        return []

    def execute(
        self, coordinator: ReleaseCoordinator, step_id: Optional[str] = None
    ) -> Optional[PendingStepHandle]:
        """Execute this step and return a pending handle if asynchronous completion must be awaited."""
        raise NotImplementedError(f"Step [{step_id or self.id}] has unsupported kind {self.kind!r}.")


@dataclass(frozen=True)
class PrereqStep(Step):
    """Pre-flight prerequisite step verified before execution starts."""

    def execute(
        self, coordinator: ReleaseCoordinator, step_id: Optional[str] = None
    ) -> Optional[PendingStepHandle]:
        return None


@dataclass(frozen=True)
class ChatOpsStep(Step):
    """ChatOps command step posted on the release issue and awaited asynchronously."""

    def validate_kind(self, step_id: str) -> list[str]:
        errors: list[str] = []
        if not isinstance(self.command, str) or not self.command.strip():
            errors.append(f"ChatOps step [{step_id}] must define a non-empty string command.")
        if not self.marker:
            errors.append(f"ChatOps step [{step_id}] must have a <!-- step:... --> marker.")
        if not self.success_markers or not self.failure_markers or not self.in_progress_markers:
            errors.append(f"ChatOps step [{step_id}] must define non-empty status markers.")
        return errors

    def is_entry_in_progress(self, gh: GitHubClient, entry: Optional[ReleaseLogEntry]) -> bool:
        if not entry or not any(m in entry.body for m in self.in_progress_markers):
            return False
        if entry.run_id:
            status, _conclusion = gh.get_run_status(entry.run_id)
            if status == "completed":
                return False
        return True

    def execute(
        self,
        coordinator: ReleaseCoordinator,
        step_id: Optional[str] = None,
        *,
        allow_attach_unlogged: bool = True,
    ) -> ChatOpsHandle:
        assert isinstance(self.command, str)
        sid = step_id or self.id
        command = self.command
        title = command_log_title(command)
        before_entry = coordinator.release_issue.log_entry(title)
        before_auth = coordinator.release_issue.log_entry("Authorization")
        if self.is_entry_in_progress(coordinator.gh, before_entry):
            run_info = f" (run #{before_entry.run_id})" if before_entry and before_entry.run_id else ""
            print(f"\nℹ️ Step [{sid}]: `/{command}` is already in progress{run_info}.")
            return ChatOpsHandle(
                step_id=sid,
                step=self,
                command=command,
                before_entry=before_entry,
                before_auth_entry=before_auth,
                attached=True,
                now_fn=coordinator.now_fn,
            )
        if allow_attach_unlogged:
            pending_comment = find_unlogged_command_comment(
                coordinator.gh.list_issue_comments(coordinator.release_issue.number),
                command,
                before_entry,
                before_auth,
            )
            if pending_comment is not None:
                when = (
                    f" at {pending_comment.created_at.strftime('%Y-%m-%d %H:%M:%S UTC')}"
                    if pending_comment.created_at
                    else ""
                )
                print(
                    f"\nℹ️ Step [{sid}]: Found pending `/{command}` comment{when} — "
                    "waiting for Release Log update instead of reposting."
                )
                return ChatOpsHandle(
                    step_id=sid,
                    step=self,
                    command=command,
                    before_entry=before_entry,
                    before_auth_entry=before_auth,
                    attached=False,
                    trigger_comment=pending_comment,
                    trigger_time=pending_comment.created_at or coordinator.now_fn(),
                    now_fn=coordinator.now_fn,
                )
        print(f"\n▶ Step [{sid}]: Posting `/{command}` on #{coordinator.release_issue.number}...")
        posted_comment = coordinator.gh.post_comment(coordinator.release_issue.number, f"/{command}")
        trigger_time = (
            posted_comment.created_at
            if posted_comment is not None and posted_comment.created_at is not None
            else coordinator.now_fn()
        )
        return ChatOpsHandle(
            step_id=sid,
            step=self,
            command=command,
            before_entry=before_entry,
            before_auth_entry=before_auth,
            trigger_comment=posted_comment,
            trigger_time=trigger_time,
            now_fn=coordinator.now_fn,
        )

    def retry(self, coordinator: ReleaseCoordinator, step_id: str) -> Optional[ChatOpsHandle]:
        state = coordinator.sync_release_issue()
        if state.is_checked(step_id):
            print(f"✅ Step [{step_id}] is already checked off on the issue — skipping.")
            return None
        if chatops_log_succeeded(state, self):
            print(f"✅ Step [{step_id}] is already succeeded in Release Log — skipping.")
            return None
        return self.execute(coordinator, step_id, allow_attach_unlogged=False)


@dataclass(frozen=True)
class LocalScriptStep(Step):
    """Local script step run interactively on the operator's machine."""

    def validate_kind(self, step_id: str) -> list[str]:
        if (
            not isinstance(self.command, tuple)
            or not self.command
            or not all(isinstance(part, str) for part in self.command)
        ):
            return [f"Local script step [{step_id}] must define a non-empty string command list."]
        return []

    def _confirm_run(
        self,
        coordinator: ReleaseCoordinator,
        step_id: str,
        message: str,
        display_cmd: str,
    ) -> str:
        """Prompt before running a local script; returns 'run', 'manual', or 'skip'."""
        prompt = (
            "[Enter] Run command | [m] Already ran manually | [s] Skip | [q] Quit: "
            if self.optional
            else "[Enter] Run command | [m] Already ran manually | [q] Quit: "
        )
        allowed = "'m', 's', or 'q'" if self.optional else "'m' or 'q'"
        while True:
            coordinator.notify(f"\n⏸ Step [{step_id}]: {message}\n  Command: {display_cmd}")
            ans = coordinator.input_fn(prompt).strip().lower()
            if ans in ("q", "quit"):
                raise AbortRelease(f"Aborted at step [{step_id}].")
            if self.optional and ans in ("s", "skip"):
                return "skip"
            if ans in ("m", "manual"):
                return "manual"
            if ans == "":
                return "run"
            print(f"Please press Enter to run, or enter {allowed}.")

    def execute(
        self, coordinator: ReleaseCoordinator, step_id: Optional[str] = None
    ) -> None:
        assert isinstance(self.command, tuple)
        sid = step_id or self.id
        cmd = [coordinator.format(part) for part in self.command]
        env = {"GITHUB_USER": coordinator.github_user}
        env_prefix = " ".join(f"{k}={shlex.quote(v)}" for k, v in env.items())
        display_cmd = f"{env_prefix} {' '.join(shlex.quote(c) for c in cmd)}"
        message = coordinator.format(self.confirm_message or self.description)

        while True:
            if self.wait_for_user_confirm:
                choice = self._confirm_run(coordinator, sid, message, display_cmd)
                if choice == "skip":
                    print(f"↪ Skipping step [{sid}].")
                    return
                if choice == "manual":
                    print(f"↪ Continuing past step [{sid}].")
                    coordinator.sync_release_issue()
                    return

            rc = coordinator.run_local_fn(cmd, env)
            if rc == 0:
                print(f"✅ Step [{sid}] command exited 0.")
                # Local scripts inject the newly opened PR reference into the issue body.
                coordinator.sync_release_issue()
                return
            action = coordinator.prompt_on_failure(
                sid,
                f"Local command exited with status {rc}.",
                allow_skip=self.optional,
            )
            if action == "skip":
                return


@dataclass(frozen=True)
class WaitPrStep(Step):
    """Pull-request merge wait step delegated as a pending handle while open."""

    def validate_kind(self, step_id: str) -> list[str]:
        if not self.pr_default_repo or not self.pr_default_repo.strip():
            return [f"PR wait step [{step_id}] must define pr_default_repo."]
        return []

    def execute(
        self, coordinator: ReleaseCoordinator, step_id: Optional[str] = None
    ) -> Optional[PrWaitHandle]:
        assert self.pr_default_repo is not None
        sid = step_id or self.id
        default_repo = coordinator.format(self.pr_default_repo)
        description = coordinator.format(self.description)
        last_issue_pr = coordinator.release_issue.pr_ref(sid)
        pr = last_issue_pr

        if pr is None:
            pr = self._prompt_for_pr(
                coordinator,
                sid,
                description,
                default_repo,
                f"\n⏸ Step [{sid}]: Could not find PR reference in issue #{coordinator.release_issue.number} "
                f"for {description}.",
            )
            if pr is None:
                return None
            last_issue_pr = coordinator.release_issue.pr_ref(sid)

        return self._resolve_pr_to_pending(coordinator, sid, pr, last_issue_pr)

    def retry(self, coordinator: ReleaseCoordinator, handle: PrWaitHandle) -> Optional[PrWaitHandle]:
        assert self.pr_default_repo is not None
        sid = handle.step_id
        default_repo = coordinator.format(self.pr_default_repo)
        description = coordinator.format(self.description)
        state = coordinator.sync_release_issue()
        if state.is_checked(sid):
            print(f"✅ Step [{sid}] is now checked off — continuing.")
            return None
        refreshed_pr = state.pr_ref(sid)
        last_issue_pr = refreshed_pr
        if (
            refreshed_pr is not None
            and refreshed_pr != handle.pr
            and refreshed_pr != handle.last_issue_pr
        ):
            print(f"ℹ️ Step [{sid}]: Switching to PR {refreshed_pr.display} from issue body.")
            pr = refreshed_pr
        else:
            new_pr = self._prompt_for_pr(
                coordinator,
                sid,
                description,
                default_repo,
                f"\n⏸ Step [{sid}]: Provide a replacement PR for {description} (previous: {handle.pr.display}).",
            )
            if new_pr is None:
                return None
            pr = new_pr
            last_issue_pr = coordinator.release_issue.pr_ref(sid)
        return self._resolve_pr_to_pending(coordinator, sid, pr, last_issue_pr)

    def _resolve_pr_to_pending(
        self,
        coordinator: ReleaseCoordinator,
        step_id: str,
        pr: PullRequestRef,
        last_issue_pr: Optional[PullRequestRef],
    ) -> Optional[PrWaitHandle]:
        """Inspect `pr` immediately: finish if merged, handle interactively if closed, else delegate as pending."""
        pr_state, url = coordinator.gh.get_pr_state(pr)
        if pr_state == "MERGED":
            print(f"✅ Step [{step_id}]: PR {url} is merged.")
            return None
        if pr_state == "CLOSED":
            action = coordinator.prompt_on_failure(
                step_id,
                f"PR {url} was closed without being merged.",
                allow_skip=self.optional,
            )
            if action == "skip":
                return None
            return self.retry(
                coordinator,
                PrWaitHandle(step_id=step_id, step=self, pr=pr, last_issue_pr=last_issue_pr),
            )
        return PrWaitHandle(step_id=step_id, step=self, pr=pr, last_issue_pr=last_issue_pr)

    def _reload_pr_from_issue(
        self,
        coordinator: ReleaseCoordinator,
        step_id: str,
        description: str,
    ) -> tuple[bool, Optional[PullRequestRef]]:
        """Reload the issue; returns `(resolved, pr_or_None)`."""
        state = coordinator.sync_release_issue()
        if state.is_checked(step_id):
            print(f"✅ Step [{step_id}] is now checked off — skipping.")
            return True, None
        pr = state.pr_ref(step_id)
        if pr is not None:
            return True, pr
        print(f"Still no PR reference found in issue #{coordinator.release_issue.number} for {description}.")
        return False, None

    def _prompt_for_pr(
        self,
        coordinator: ReleaseCoordinator,
        step_id: str,
        description: str,
        default_repo: str,
        prompt_header: str,
    ) -> Optional[PullRequestRef]:
        """Prompt the operator for a PR reference (or reload the release issue / quit)."""
        prompt = (
            f"Enter PR number/URL (default repo {default_repo}), [r]eload issue, [s]kip, or [q]uit: "
            if self.optional
            else f"Enter PR number/URL (default repo {default_repo}), [r]eload issue, or [q]uit: "
        )
        while True:
            coordinator.notify(prompt_header)
            raw = coordinator.input_fn(prompt).strip()
            low = raw.lower()
            if low in ("q", "quit"):
                raise AbortRelease(f"Aborted at step [{step_id}].")
            if self.optional and low in ("s", "skip"):
                return None
            if low in ("", "r", "reload"):
                resolved, pr = self._reload_pr_from_issue(coordinator, step_id, description)
                if resolved:
                    return pr
                continue
            pr = parse_pr_ref_text(raw, default_repo)
            if pr is not None:
                return pr
            print(f"Could not parse PR reference from {raw!r}.")


@dataclass(frozen=True)
class ManualStep(Step):
    """Manual operator step that pauses until confirmed."""

    def execute(
        self, coordinator: ReleaseCoordinator, step_id: Optional[str] = None
    ) -> None:
        sid = step_id or self.id
        instructions = coordinator.format(self.confirm_message or self.description)
        coordinator.notify(f"\n⏸ Step [{sid}]: Manual action required:\n  {instructions}")
        prompt = (
            "[Enter] Done, continue | [s] Skip | [q] Quit: "
            if self.optional
            else "[Enter] Done, continue | [q] Quit: "
        )
        while True:
            ans = coordinator.input_fn(prompt).strip().lower()
            if ans == "" or (self.optional and ans in ("s", "skip")):
                return
            if ans in ("q", "quit"):
                raise AbortRelease(f"Aborted at step [{sid}].")
            allowed = "Enter, 's', or 'q'" if self.optional else "Enter or 'q'"
            print(f"Please press {allowed}.")


STEP_CLASSES: dict[str, type[Step]] = {
    "prereq": PrereqStep,
    "chatops": ChatOpsStep,
    "local_script": LocalScriptStep,
    "wait_pr": WaitPrStep,
    "manual": ManualStep,
}
