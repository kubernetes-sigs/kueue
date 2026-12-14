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
from collections.abc import Collection, Mapping
from dataclasses import dataclass, fields, replace
from datetime import datetime
from enum import Enum
import functools
from pathlib import Path
import re
import sys
from typing import Any, ClassVar, Optional

_RELEASING_DIR = str(Path(__file__).resolve().parent.parent)
if _RELEASING_DIR not in sys.path:
    sys.path.insert(0, _RELEASING_DIR)

from api import (
    PR_URL_RE,
    IssueComment,
    PullRequestRef,
    ReleaseAPIHandler,
    ReleaseContext,
    Version,
    is_valid_repo_slug,
)
from chatops_commands import parse_chatops_command
from cli import CLIHandler

VALID_APPLIES_TO = frozenset({"all", "patch", "major_minor"})
REPO_ROOT = Path(__file__).resolve().parents[3]
OWNERS_ALIASES_PATH = REPO_ROOT / "OWNERS_ALIASES"
WORKFLOW_BOT_AUTHORS = frozenset({"github-actions[bot]"})
AUTHORIZED_RELEASE_ALIASES = ("release-team", "kueue-approvers")

# Historic release-utils.yml startup latency (comment -> workflow pickup) is ~19-39s
# (median ~28s). Warn at 90s (~3x median) and time out at 300s (5 min) when no active
# release-utils.yml workflow run or result comment exists.
CHATOPS_START_WARN_SECONDS = 90
CHATOPS_START_TIMEOUT_SECONDS = 300

RESULT_TAG_RE = re.compile(
    r'<!--\s*release-result\s+command="(?P<command>[^"]*)"(?:\s+result="(?P<result>[^"]*)")?(?:\s+[^>]*)?\s*-->'
)
FAILURE_COMMENT_RUN_RE = re.compile(r"/actions/runs/\d+")
REUSE_PR_RE = re.compile(r"Reusing existing open PR #(\d+)")


def _parse_owners_aliases_stdlib(owners_aliases: str, authorized_aliases: tuple[str, ...]) -> frozenset[str]:
    """Minimal stdlib fallback parser for OWNERS_ALIASES when PyYAML is unavailable."""
    members: set[str] = set()
    in_aliases = False
    current_alias: Optional[str] = None
    for raw_line in owners_aliases.splitlines():
        stripped = raw_line.split("#", 1)[0].rstrip()
        if not stripped.strip():
            continue
        indent = len(stripped) - len(stripped.lstrip(" "))
        text = stripped.strip()
        if indent == 0:
            in_aliases = text == "aliases:"
            current_alias = None
            continue
        if not in_aliases:
            continue
        if text.endswith(":") and not text.startswith("-"):
            current_alias = text[:-1].strip()
        elif text.startswith("-") and current_alias in authorized_aliases:
            member = text[1:].strip().strip("'\"")
            if member:
                members.add(member.lower())
    return frozenset(members)


@functools.lru_cache(maxsize=4)
def _load_authorized_humans(
    owners_file: Path = OWNERS_ALIASES_PATH,
    aliases: tuple[str, ...] = AUTHORIZED_RELEASE_ALIASES,
) -> frozenset[str]:
    owners_text = owners_file.read_text(encoding="utf-8")
    try:
        import yaml
    except ImportError:
        return _parse_owners_aliases_stdlib(owners_text, aliases)

    document: Any = yaml.safe_load(owners_text)
    if not isinstance(document, dict) or not isinstance(document.get("aliases"), dict):
        raise ValueError("OWNERS_ALIASES must contain an aliases mapping.")
    alias_map = document["aliases"]
    members: set[str] = set()
    for alias in aliases:
        if alias not in alias_map:
            raise ValueError(f"Alias {alias!r} not listed in OWNERS_ALIASES.")
        entries = alias_map[alias]
        if not isinstance(entries, list) or not all(isinstance(member, str) for member in entries):
            raise ValueError(f"OWNERS_ALIASES alias {alias!r} must contain a list of names.")
        members.update(member.lower() for member in entries)
    return frozenset(members)


def _is_authorized_human(
    actor: str,
    owners_file: Path = OWNERS_ALIASES_PATH,
    aliases: tuple[str, ...] = AUTHORIZED_RELEASE_ALIASES,
) -> bool:
    return actor.lower() in _load_authorized_humans(owners_file, aliases)


def validate_author(
    author: str,
    *,
    allow_bot: bool = False,
    allow_human: bool = False,
    authorized_humans: Optional[Collection[str]] = None,
) -> bool:
    """Return True if `author` is an authorized workflow bot and/or release human."""
    if not author:
        return False
    if allow_bot and author in WORKFLOW_BOT_AUTHORS:
        return True
    if allow_human:
        author_lower = author.lower()
        if authorized_humans is not None:
            return any(member.lower() == author_lower for member in authorized_humans)
        return _is_authorized_human(author_lower)
    return False


@dataclass(frozen=True)
class ParsedResultComment:
    """Structured metadata parsed from a `<!-- release-result ... -->` bot comment."""

    command: str
    result: str  # "success" | "fail" | "unauthorized" | ""
    comment: IssueComment


def comment_triggers_command(body: str, command: str) -> bool:
    """Return True if an issue comment body selects `/<command>` under release-utils.yml rules."""
    return parse_chatops_command(body) == command


def parse_result_comment(comment: IssueComment) -> Optional[ParsedResultComment]:
    """Extract `<!-- release-result ... -->` metadata from an authorized bot comment, if present."""
    if not validate_author(comment.author, allow_bot=True):
        return None
    match = RESULT_TAG_RE.search(comment.body)
    if not match:
        return None
    return ParsedResultComment(
        command=match.group("command").strip(),
        result=(match.group("result") or "").strip().lower(),
        comment=comment,
    )


def is_workflow_failure_comment(comment: IssueComment) -> bool:
    """Return True if an authorized bot comment looks like a workflow failure report."""
    return (
        validate_author(comment.author, allow_bot=True)
        and "❌" in comment.body
        and bool(FAILURE_COMMENT_RUN_RE.search(comment.body))
    )


def _is_comment_after(
    comment: IssueComment,
    after_comment: Optional[IssueComment],
    after_time: Optional[datetime],
) -> bool:
    if after_comment is not None and comment.id and after_comment.id:
        return comment.id > after_comment.id
    if after_time is not None:
        return comment.created_at is not None and comment.created_at >= after_time
    return True


def find_command_result_comment(
    comments: list[IssueComment],
    command: str,
    *,
    after_comment: Optional[IssueComment] = None,
    after_time: Optional[datetime] = None,
) -> Optional[ParsedResultComment]:
    """Return the latest non-unauthorized result or validation-failure comment for `command`."""
    for comment in reversed(comments):
        if not _is_comment_after(comment, after_comment, after_time):
            if after_comment is not None and comment.id and after_comment.id and comment.id <= after_comment.id:
                break
            continue
        parsed = parse_result_comment(comment)
        if parsed is not None:
            if parsed.command == command and parsed.result != "unauthorized":
                return parsed
            continue
        if is_workflow_failure_comment(comment):
            return ParsedResultComment(command=command, result="fail", comment=comment)
    return None


def find_pending_command_comment(
    comments: list[IssueComment],
    command: str,
    *,
    authorized_humans: Optional[Collection[str]] = None,
) -> Optional[IssueComment]:
    """Return the latest authorized `/<command>` comment with no subsequent non-unauthorized result."""
    for comment in reversed(comments):
        parsed = parse_result_comment(comment)
        if parsed is not None and parsed.command == command:
            if parsed.result == "unauthorized":
                continue
            return None
        if (
            validate_author(comment.author, allow_human=True, authorized_humans=authorized_humans)
            and comment_triggers_command(comment.body, command)
        ):
            return comment
    return None


def command_succeeded_in_comments(
    comments: list[IssueComment],
    step: ChatOpsStep,
    *,
    authorized_humans: Optional[Collection[str]] = None,
) -> bool:
    """Return True if the latest authorized run of `step.command` in issue comments succeeded."""
    for comment in reversed(comments):
        parsed = parse_result_comment(comment)
        if parsed is not None:
            if parsed.command != step.command or parsed.result == "unauthorized":
                continue
            if parsed.result == "fail":
                return False
            if parsed.result == "success":
                return True
            if any(m in comment.body for m in step.failure_markers):
                return False
            return any(m in comment.body for m in step.success_markers)
        if (
            validate_author(comment.author, allow_human=True, authorized_humans=authorized_humans)
            and comment_triggers_command(comment.body, step.command)
        ):
            return False
    return False


def extract_pr_from_script_output(stdout: str, default_repo: str) -> Optional[PullRequestRef]:
    """Extract the last valid created or reused PR reference from a local release script's stdout."""
    best: Optional[tuple[int, PullRequestRef]] = None
    for match in PR_URL_RE.finditer(stdout):
        repo = match.group(1)
        if is_valid_repo_slug(repo):
            cand = (match.start(), PullRequestRef(repo=repo, number=int(match.group(2))))
            if best is None or cand[0] > best[0]:
                best = cand
    if is_valid_repo_slug(default_repo):
        for match in REUSE_PR_RE.finditer(stdout):
            cand = (match.start(), PullRequestRef(repo=default_repo, number=int(match.group(1))))
            if best is None or cand[0] > best[0]:
                best = cand
    return best[1] if best is not None else None


class PendingStepHandle(ABC):
    """Represents an asynchronous step currently in flight."""

    step_id: str
    step: Step

    @abstractmethod
    def wait_message(self) -> str:
        """Human-readable status line while awaiting completion."""

    @abstractmethod
    def completed_message(self, detail: Optional[str] = None) -> str:
        """Human-readable confirmation line once completed."""

    @abstractmethod
    def check(self, **kwargs: Any) -> tuple[str, Optional[str]]:
        """Evaluate step progress; returns `(status, detail)` where status is 'pending'|'done'|'failed'."""

    @abstractmethod
    def retry(self, ctx: ReleaseContext, **kwargs: Any) -> Optional[PendingStepHandle]:
        """Attempt recovery after a failure and return a replacement handle, or None if resolved."""


@dataclass
class ChatOpsHandle(PendingStepHandle):
    """Tracks an in-flight ChatOps command via issue comments and active workflow runs."""

    step_id: str
    step: ChatOpsStep
    command: str
    trigger_comment: Optional[IssueComment] = None
    trigger_time: Optional[datetime] = None
    start_warn_seconds: float = CHATOPS_START_WARN_SECONDS
    start_timeout_seconds: float = CHATOPS_START_TIMEOUT_SECONDS
    unlogged_elapsed_seconds: float = 0.0
    _last_check_time: Optional[datetime] = None
    _warned_start_delay: bool = False

    def wait_message(self) -> str:
        return f"⏳ Step [{self.step_id}]: Waiting for `/{self.command}` to complete..."

    def completed_message(self, detail: Optional[str] = None) -> str:
        return detail or f"✅ Step [{self.step_id}] (`/{self.command}`) completed."

    def check(
        self,
        *,
        ctx: ReleaseContext,
        api: ReleaseAPIHandler,
        cli: CLIHandler,
        now: datetime,
        other_chatops_active: bool = False,
        **_kwargs: Any,
    ) -> tuple[str, Optional[str]]:
        """Evaluate this ChatOps command from append-only comments and active workflow runs."""
        comments = api.list_issue_comments(ctx.issue_number)
        result = find_command_result_comment(
            comments,
            self.command,
            after_comment=self.trigger_comment,
            after_time=self.trigger_time,
        )
        if result is not None:
            body = result.comment.body
            if result.result == "fail":
                return "failed", f"/{self.command} reported failure.\n{body}"
            if result.result == "success":
                return "done", None
            if any(m in body for m in self.step.failure_markers):
                return "failed", f"/{self.command} reported failure.\n{body}"
            if any(m in body for m in self.step.success_markers):
                return "done", None

        # No result comment yet: check whether release-utils.yml has an active run for this issue.
        active_runs = api.list_active_workflow_runs(ctx.issue_title)
        workflow_active = bool(active_runs) or other_chatops_active

        if self._last_check_time is None:
            if not workflow_active and self.trigger_time is not None:
                self.unlogged_elapsed_seconds += max(0.0, (now - self.trigger_time).total_seconds())
            self._last_check_time = now
        else:
            delta = max(0.0, (now - self._last_check_time).total_seconds())
            self._last_check_time = now
            if not workflow_active:
                self.unlogged_elapsed_seconds += delta

        if self.unlogged_elapsed_seconds >= self.start_timeout_seconds:
            return (
                "failed",
                f"Timed out after {int(self.unlogged_elapsed_seconds)}s waiting for "
                f"'/{self.command}' to start or post a result comment (no active "
                "release-utils.yml workflow run found). Check the GitHub Actions tab before retrying.",
            )

        if not self._warned_start_delay and self.unlogged_elapsed_seconds >= self.start_warn_seconds:
            self._warned_start_delay = True
            cli.warn(
                f"⚠️ Step [{self.step_id}]: '/{self.command}' has no active workflow run or "
                f"result comment after {int(self.unlogged_elapsed_seconds)}s "
                f"(normal startup is ~30s; will time out at {int(self.start_timeout_seconds)}s)."
            )

        return "pending", None

    def retry(
        self,
        ctx: ReleaseContext,
        *,
        api: ReleaseAPIHandler,
        cli: CLIHandler,
        now: datetime,
        **_kwargs: Any,
    ) -> Optional[ChatOpsHandle]:
        return self.step.retry(ctx, api=api, cli=cli, now=now)


@dataclass
class PRHandle(PendingStepHandle):
    """Tracks an open pull request until it is merged or closed."""

    step_id: str
    step: PRStep
    pr: PullRequestRef

    def wait_message(self) -> str:
        return f"⏳ Step [{self.step_id}]: Waiting for PR {self.pr.display} to merge..."

    def completed_message(self, detail: Optional[str] = None) -> str:
        return detail or f"✅ Step [{self.step_id}]: PR {self.pr.display} is merged."

    def set_pr(self, pr: PullRequestRef) -> None:
        self.pr = pr

    def check(self, *, api: ReleaseAPIHandler, **_kwargs: Any) -> tuple[str, Optional[str]]:
        """Poll GitHub PR merge state directly."""
        pr_state, url = api.get_pr_state(self.pr)
        if pr_state == "MERGED":
            return "done", f"✅ Step [{self.step_id}]: PR {url} is merged."
        if pr_state == "CLOSED":
            return "failed", f"PR {url} was closed without being merged."
        return "pending", None

    def retry(
        self,
        ctx: ReleaseContext,
        *,
        api: ReleaseAPIHandler,
        cli: CLIHandler,
        **_kwargs: Any,
    ) -> Optional[PRHandle]:
        return self.step.retry(ctx, api=api, cli=cli, previous_pr=self.pr)


@dataclass(frozen=True, kw_only=True)
class Step(ABC):
    """Declarative base definition shared across all release checklist steps."""

    description: str
    id: str = ""
    marker: Optional[str] = None
    text_hints: tuple[str, ...] = ()
    confirm_message: Optional[str] = None
    applies_to: str = "all"  # "all" | "patch" | "major_minor"
    optional: bool = False
    only_if_latest: bool = False
    required_steps: tuple[str, ...] = ()
    close_issue_after: bool = False

    KIND: ClassVar[str] = ""

    def normalized_for_template(self) -> Step:
        """Return a normalized copy for issue-vs-template structural comparison."""
        return self

    def is_applicable(self, version: Version) -> bool:
        if self.applies_to == "patch":
            return version.is_patch
        if self.applies_to == "major_minor":
            return version.is_major_or_minor
        return True

    def validate(self) -> list[str]:
        """Validate common and subclass-specific invariants for this step."""
        errors: list[str] = []
        for flag_name in ("optional", "only_if_latest", "close_issue_after"):
            if not isinstance(getattr(self, flag_name), bool):
                errors.append(f"Step [{self.id}] field {flag_name!r} must be a boolean.")
        for tuple_name in ("required_steps", "text_hints"):
            val = getattr(self, tuple_name)
            if not isinstance(val, tuple) or not all(
                isinstance(item, str) and item.strip() for item in val
            ):
                errors.append(
                    f"Step [{self.id}] field {tuple_name!r} must be a list of non-empty strings."
                )
        for opt_str_name in ("confirm_message", "marker"):
            val = getattr(self, opt_str_name)
            if val is not None and not isinstance(val, str):
                errors.append(f"Step [{self.id}] field {opt_str_name!r} must be a string.")
        return errors

    @abstractmethod
    def execute(
        self, ctx: ReleaseContext, **kwargs: Any
    ) -> tuple[Optional[PendingStepHandle], Optional[PullRequestRef]]:
        """Execute this step; return `(pending_handle_or_None, produced_pr_or_None)`."""


@dataclass(frozen=True, kw_only=True)
class PrereqStep(Step):
    """Pre-flight prerequisite step verified at startup."""

    def execute(
        self, ctx: ReleaseContext, **_kwargs: Any
    ) -> tuple[Optional[PendingStepHandle], Optional[PullRequestRef]]:
        return None, None


@dataclass(frozen=True, kw_only=True)
class ChatOpsStep(Step):
    """ChatOps command step posted on the release issue and verified via comments."""

    command: str
    success_markers: tuple[str, ...] = ("✅",)
    failure_markers: tuple[str, ...] = ("❌",)

    def validate(self) -> list[str]:
        errors = super().validate()
        if not isinstance(self.command, str) or not self.command.strip():
            errors.append(f"ChatOps step [{self.id}] must define a non-empty string command.")
        if not self.marker:
            errors.append(f"ChatOps step [{self.id}] must have a <!-- step:... --> marker.")
        if (
            not isinstance(self.success_markers, tuple)
            or not self.success_markers
            or not all(isinstance(m, str) and m.strip() for m in self.success_markers)
            or not isinstance(self.failure_markers, tuple)
            or not self.failure_markers
            or not all(isinstance(m, str) and m.strip() for m in self.failure_markers)
        ):
            errors.append(f"ChatOps step [{self.id}] must define non-empty status markers.")
        return errors

    def _is_already_published(self, ctx: ReleaseContext, api: ReleaseAPIHandler, cli: CLIHandler) -> bool:
        if self.command != "publish-release":
            return False
        if ctx.version.raw in api.list_published_release_tags():
            cli.info(
                f"✅ Step [{self.id}]: Release {ctx.version.raw} is already published on GitHub — "
                "skipping `/publish-release`."
            )
            return True
        return False

    def _post_command(
        self,
        ctx: ReleaseContext,
        api: ReleaseAPIHandler,
        cli: CLIHandler,
        now: datetime,
    ) -> ChatOpsHandle:
        command = self.command
        cli.info(f"\n▶ Step [{self.id}]: Posting `/{command}` on #{ctx.issue_number}...")
        posted_comment = api.post_comment(ctx.issue_number, f"/{command}")
        trigger_time = (
            posted_comment.created_at
            if posted_comment is not None and posted_comment.created_at is not None
            else now
        )
        return ChatOpsHandle(
            step_id=self.id,
            step=self,
            command=command,
            trigger_comment=posted_comment,
            trigger_time=trigger_time,
        )

    def execute(
        self,
        ctx: ReleaseContext,
        *,
        api: ReleaseAPIHandler,
        cli: CLIHandler,
        now: datetime,
        **_kwargs: Any,
    ) -> tuple[Optional[ChatOpsHandle], None]:
        command = self.command
        if self._is_already_published(ctx, api, cli):
            return None, None

        comments = api.list_issue_comments(ctx.issue_number)
        pending_comment = find_pending_command_comment(comments, command)
        if pending_comment is not None:
            when = (
                f" at {pending_comment.created_at.strftime('%Y-%m-%d %H:%M:%S UTC')}"
                if pending_comment.created_at
                else ""
            )
            cli.info(
                f"\nℹ️ Step [{self.id}]: Found pending `/{command}` comment{when} — "
                "waiting for result comment instead of reposting."
            )
            return (
                ChatOpsHandle(
                    step_id=self.id,
                    step=self,
                    command=command,
                    trigger_comment=pending_comment,
                    trigger_time=pending_comment.created_at or now,
                ),
                None,
            )

        return self._post_command(ctx, api, cli, now), None

    def retry(
        self,
        ctx: ReleaseContext,
        *,
        api: ReleaseAPIHandler,
        cli: CLIHandler,
        now: datetime,
        **_kwargs: Any,
    ) -> Optional[ChatOpsHandle]:
        if self._is_already_published(ctx, api, cli):
            return None
        comments = api.list_issue_comments(ctx.issue_number)
        if command_succeeded_in_comments(comments, self):
            cli.info(f"✅ Step [{self.id}] already succeeded in issue comments — skipping.")
            return None
        return self._post_command(ctx, api, cli, now)


@dataclass(frozen=True, kw_only=True)
class LocalScriptStep(Step):
    """Local script step run interactively on the operator's machine."""

    command: tuple[str, ...]

    def validate(self) -> list[str]:
        errors = super().validate()
        if (
            not isinstance(self.command, tuple)
            or not self.command
            or not all(isinstance(part, str) and part.strip() for part in self.command)
        ):
            errors.append(f"Local script step [{self.id}] must define a non-empty command tuple.")
        return errors

    def execute(
        self,
        ctx: ReleaseContext,
        *,
        cli: CLIHandler,
        github_user: str,
        **_kwargs: Any,
    ) -> tuple[None, Optional[PullRequestRef]]:
        cmd = [ctx.format(part) for part in self.command]
        description = ctx.format(self.description)

        while True:
            decision = cli.confirm_local_script(
                self.id, description, cmd, github_user, optional=self.optional
            )
            if decision == "skip":
                cli.info(f"↪ Skipping local script for step [{self.id}].")
                return None, None

            cli.info(f"▶ Running: {' '.join(cmd)}")
            result = cli.run_local_script(cmd, {"GITHUB_USER": github_user})
            if result.returncode == 0:
                captured_pr = extract_pr_from_script_output(result.stdout, ctx.repo)
                if captured_pr is not None:
                    cli.info(f"✅ Step [{self.id}] completed (detected PR {captured_pr.display}).")
                else:
                    cli.info(f"✅ Step [{self.id}] completed.")
                return None, captured_pr

            action = cli.prompt_on_failure(
                self.id,
                f"Local script exited with code {result.returncode}.",
                allow_skip=self.optional,
            )
            if action == "skip":
                return None, None


@dataclass(frozen=True, kw_only=True)
class PRStep(Step):
    """Step that tracks a pull request until it is merged."""

    pr_default_repo: str
    pr_example_hint: Optional[str] = None

    def normalized_for_template(self) -> PRStep:
        return replace(self, pr_example_hint=None)

    def validate(self) -> list[str]:
        errors = super().validate()
        if not isinstance(self.pr_default_repo, str) or not self.pr_default_repo.strip():
            errors.append(f"PR step [{self.id}] must define 'pr_default_repo'.")
        if self.pr_example_hint is not None and not isinstance(self.pr_example_hint, str):
            errors.append(f"PR step [{self.id}] field 'pr_example_hint' must be a string.")
        return errors

    def _lookup_pr(self, step_prs: Mapping[str, PullRequestRef]) -> Optional[PullRequestRef]:
        # Prefer an explicit PR for this step (from startup issue body or --set-pr),
        # otherwise inherit the PR produced by its parent LocalScriptStep in required_steps.
        if self.id in step_prs:
            return step_prs[self.id]
        for req_id in self.required_steps:
            if req_id in step_prs:
                return step_prs[req_id]
        return None

    def execute(
        self,
        ctx: ReleaseContext,
        *,
        api: ReleaseAPIHandler,
        cli: CLIHandler,
        step_prs: Mapping[str, PullRequestRef],
        **_kwargs: Any,
    ) -> tuple[Optional[PRHandle], None]:
        default_repo = ctx.format(self.pr_default_repo)
        description = ctx.format(self.description)
        pr = self._lookup_pr(step_prs)
        if pr is None:
            pr = cli.prompt_for_pr(
                self.id,
                f"\n⏸ Step [{self.id}]: No PR reference recorded for {description}.",
                default_repo,
                optional=self.optional,
            )
            if pr is None:
                return None, None
        return self._resolve_pr_to_pending(ctx, api, cli, pr), None

    def retry(
        self,
        ctx: ReleaseContext,
        *,
        api: ReleaseAPIHandler,
        cli: CLIHandler,
        previous_pr: PullRequestRef,
        **_kwargs: Any,
    ) -> Optional[PRHandle]:
        default_repo = ctx.format(self.pr_default_repo)
        description = ctx.format(self.description)
        new_pr = cli.prompt_for_pr(
            self.id,
            f"\n⏸ Step [{self.id}]: Provide a replacement PR for {description} "
            f"(previous: {previous_pr.display}).",
            default_repo,
            optional=self.optional,
        )
        if new_pr is None:
            return None
        return self._resolve_pr_to_pending(ctx, api, cli, new_pr)

    def _resolve_pr_to_pending(
        self,
        ctx: ReleaseContext,
        api: ReleaseAPIHandler,
        cli: CLIHandler,
        pr: PullRequestRef,
    ) -> Optional[PRHandle]:
        """Inspect `pr` immediately: finish if merged, handle interactively if closed/unreadable, else wait."""
        while True:
            try:
                pr_state, url = api.get_pr_state(pr)
            except RuntimeError as err:
                cli.warn(f"⚠️ Step [{self.id}]: Failed to inspect PR {pr.display}: {err}")
                replacement = cli.prompt_for_pr(
                    self.id,
                    f"\n⏸ Step [{self.id}]: Provide a valid PR for {ctx.format(self.description)} "
                    f"(previous: {pr.display}).",
                    ctx.format(self.pr_default_repo),
                    optional=self.optional,
                )
                if replacement is None:
                    return None
                pr = replacement
                continue
            if pr_state == "MERGED":
                cli.info(f"✅ Step [{self.id}]: PR {url} is merged.")
                return None
            if pr_state == "CLOSED":
                action = cli.prompt_on_failure(
                    self.id,
                    f"PR {url} was closed without being merged.",
                    allow_skip=self.optional,
                )
                if action == "skip":
                    return None
                return self.retry(ctx, api=api, cli=cli, previous_pr=pr)
            return PRHandle(step_id=self.id, step=self, pr=pr)


@dataclass(frozen=True, kw_only=True)
class ManualStep(Step):
    """Manual operator step that pauses until confirmed."""

    def execute(
        self, ctx: ReleaseContext, *, cli: CLIHandler, **_kwargs: Any
    ) -> tuple[None, None]:
        instructions = ctx.format(self.confirm_message or self.description)
        cli.confirm_manual(self.id, instructions, optional=self.optional)
        return None, None


class StepKind(str, Enum):
    """Supported release checklist step kinds."""

    PREREQ = "prereq"
    CHATOPS = "chatops"
    LOCAL_SCRIPT = "local_script"
    WAIT_PR = "wait_pr"
    MANUAL = "manual"


_STEP_CLASSES: dict[StepKind, type[Step]] = {
    StepKind.PREREQ: PrereqStep,
    StepKind.CHATOPS: ChatOpsStep,
    StepKind.LOCAL_SCRIPT: LocalScriptStep,
    StepKind.WAIT_PR: PRStep,
    StepKind.MANUAL: ManualStep,
}
for _kind, _step_cls in _STEP_CLASSES.items():
    _step_cls.KIND = _kind.value


def _parse_params(meta: Mapping[str, Any], **defaults: Any) -> dict[str, Any]:
    """Merge `defaults` with non-None values from `meta`, converting JSON lists to tuples."""
    params = dict(defaults)
    for key, val in meta.items():
        if val is not None:
            params[key] = tuple(val) if isinstance(val, list) else val
    return params


def create_step(kind: StepKind, id: str, meta: Mapping[str, Any], **defaults: Any) -> Step:
    """Factory that builds the concrete Step subclass for `kind` via its dataclass `__init__`."""
    step_cls = _STEP_CLASSES[kind]
    valid_fields = {f.name for f in fields(step_cls)}
    unknown = sorted(set(meta) - valid_fields - {"kind"})
    if unknown:
        raise ValueError(
            f"Step [{id}] (kind={kind.value!r}) has unsupported step-meta field(s): "
            f"{', '.join(unknown)}."
        )
    params = _parse_params(meta, **defaults)
    params["id"] = id
    params = {k: v for k, v in params.items() if k in valid_fields}
    try:
        return step_cls(**params)
    except TypeError as err:
        raise ValueError(f"Step [{id}] (kind={kind.value!r}) invalid fields: {err}") from err
