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

"""Dedicated user I/O, wait-loop command input, and local shell execution handler."""

from __future__ import annotations

from abc import ABC, abstractmethod
from dataclasses import dataclass
import os
from pathlib import Path
import select
import shlex
import subprocess
import sys
import time
from typing import Callable, Optional

from api import PullRequestRef, parse_pr_ref_text


class AbortRelease(Exception):
    """Raised when the operator chooses to quit the coordinator."""


@dataclass(frozen=True)
class LocalScriptResult:
    """Outcome of running a local release script."""

    returncode: int
    stdout: str = ""
    disallowed: bool = False


@dataclass(frozen=True)
class WaitCommand:
    """Interactive operator command entered while waiting for pending steps."""

    kind: str  # "quit" | "status" | "help" | "set_pr" | "unknown"
    step_id: Optional[str] = None
    raw_pr: Optional[str] = None
    raw_input: str = ""


def parse_wait_command(raw: str) -> WaitCommand:
    """Parse an operator command entered during a pending wait interval."""
    text = raw.strip()
    if not text:
        return WaitCommand(kind="status", raw_input=text)
    try:
        tokens = shlex.split(text)
    except ValueError:
        return WaitCommand(kind="unknown", raw_input=text)
    if not tokens:
        return WaitCommand(kind="status", raw_input=text)
    head = tokens[0].lower()
    if head in ("q", "quit"):
        return WaitCommand(kind="quit", raw_input=text)
    if head == "status":
        return WaitCommand(kind="status", raw_input=text)
    if head in ("help", "?"):
        return WaitCommand(kind="help", raw_input=text)
    if head == "step" and len(tokens) == 4 and tokens[2] == "--set-pr":
        step_id = tokens[1].strip("[]")
        if step_id and tokens[3]:
            return WaitCommand(kind="set_pr", step_id=step_id, raw_pr=tokens[3], raw_input=text)
    return WaitCommand(kind="unknown", raw_input=text)


class CLIHandler(ABC):
    """Abstract handler for all user communication and local script execution."""

    @abstractmethod
    def info(self, message: str) -> None:
        """Display an informational or status message."""

    @abstractmethod
    def warn(self, message: str) -> None:
        """Display a warning message."""

    @abstractmethod
    def notify(self, message: str) -> None:
        """Alert the operator (e.g. terminal bell + message)."""

    @abstractmethod
    def print_flow(self, version_raw: str, diagram: str) -> None:
        """Render the release DAG overview."""

    @abstractmethod
    def print_pending_wait(
        self, wait_messages: list[str], before_step_id: Optional[str] = None
    ) -> None:
        """Display the currently awaited pending operations and interactive wait hint."""

    @abstractmethod
    def confirm_optional(self, step_id: str, description: str) -> bool:
        """Ask whether to run an optional step; raises AbortRelease on quit."""

    @abstractmethod
    def confirm_unchecked_steps(self, unchecked_descriptions: list[str]) -> bool:
        """List unchecked startup steps and ask whether to assume them complete; defaults to False."""

    @abstractmethod
    def confirm_local_script(
        self,
        step_id: str,
        description: str,
        cmd: list[str],
        github_user: str,
        *,
        optional: bool = False,
    ) -> str:
        """Confirm running a local script; returns 'run' or 'skip', or raises AbortRelease."""

    @abstractmethod
    def confirm_manual(
        self, step_id: str, instructions: str, *, optional: bool = False
    ) -> None:
        """Pause for manual operator action; raises AbortRelease on quit."""

    @abstractmethod
    def confirm_finalize(self, step_id: str, message: str) -> bool:
        """Ask whether to close the release issue; returns True to close, False to leave open."""

    @abstractmethod
    def prompt_on_failure(
        self, step_id: str, reason: str, *, allow_skip: bool = False
    ) -> str:
        """Report failure and ask for next action: 'retry' or 'skip', or raises AbortRelease."""

    @abstractmethod
    def prompt_for_pr(
        self,
        step_id: str,
        prompt_header: str,
        default_repo: str,
        *,
        optional: bool = False,
    ) -> Optional[PullRequestRef]:
        """Prompt the operator for a PR number/URL; returns PullRequestRef or None if optional & skipped."""

    @abstractmethod
    def run_local_script(self, cmd: list[str], env: dict[str, str]) -> LocalScriptResult:
        """Execute a local release script and return its exit code and captured stdout."""

    @abstractmethod
    def wait_for_command(self, timeout_seconds: float) -> Optional[WaitCommand]:
        """Wait up to `timeout_seconds` for a live operator command; return None on timeout."""


class TerminalCLIHandler(CLIHandler):
    """Interactive terminal implementation of CLIHandler."""

    def __init__(
        self,
        repo_root: Path,
        *,
        is_mock_api: bool = False,
        input_fn: Callable[[str], str] = input,
        sleep_fn: Callable[[float], None] = time.sleep,
    ) -> None:
        self.repo_root = repo_root
        self.is_mock_api = is_mock_api
        self.input_fn = input_fn
        self.sleep_fn = sleep_fn

    def info(self, message: str) -> None:
        print(message, flush=True)

    def warn(self, message: str) -> None:
        print(message, flush=True)

    def notify(self, message: str) -> None:
        print(f"\a{message}", flush=True)

    def print_flow(self, version_raw: str, diagram: str) -> None:
        print(f"\n📋 Release flow ({version_raw}):")
        print(diagram)
        print()

    def print_pending_wait(
        self, wait_messages: list[str], before_step_id: Optional[str] = None
    ) -> None:
        if len(wait_messages) > 1:
            context = f" before step [{before_step_id}]" if before_step_id else ""
            print(f"⏳ Waiting on {len(wait_messages)} operations{context}:")
            for msg in wait_messages:
                print(f"   - {msg}")
        elif len(wait_messages) == 1:
            print(wait_messages[0])
        if wait_messages:
            print(
                "   (While waiting: `step <id> --set-pr <pr>`, `status`, `help`, or `q` to quit)",
                flush=True,
            )

    def confirm_optional(self, step_id: str, description: str) -> bool:
        self.notify(f"\n⏸ Step [{step_id}] is optional: {description}")
        while True:
            ans = self.input_fn("Run this optional step? [y]es / [n]o (default) / [q]uit: ").strip().lower()
            if ans in ("y", "yes"):
                return True
            if ans in ("", "n", "no"):
                self.info(f"↪ Skipping optional step [{step_id}].")
                return False
            if ans in ("q", "quit"):
                raise AbortRelease(f"Aborted at step [{step_id}].")
            self.info("Please enter 'y' (yes), 'n' (no), or 'q' (quit).")

    def confirm_unchecked_steps(self, unchecked_descriptions: list[str]) -> bool:
        lines = "\n".join(f"   - {item}" for item in unchecked_descriptions)
        self.notify(
            "\n⚠️ The following prerequisite or prior steps are unchecked on the release issue:\n"
            f"{lines}"
        )
        while True:
            ans = self.input_fn(
                "Are all of these unchecked steps already done? [y]es / [N]o (default): "
            ).strip().lower()
            if ans in ("y", "yes"):
                return True
            if ans in ("", "n", "no"):
                return False
            if ans in ("q", "quit"):
                raise AbortRelease("Aborted during startup verification.")
            self.info("Please enter 'y' (yes), 'n' (no), or 'q' (quit).")

    def confirm_local_script(
        self,
        step_id: str,
        description: str,
        cmd: list[str],
        github_user: str,
        *,
        optional: bool = False,
    ) -> str:
        cmd_display = f"GITHUB_USER={shlex.quote(github_user)} " + " ".join(
            shlex.quote(part) for part in cmd
        )
        self.notify(f"\n⏸ Step [{step_id}]: {description}\n  Command: {cmd_display}")
        prompt = (
            "[Enter] Run command | [s] Skip (if already done) | [q] Quit: "
            if optional
            else "[Enter] Run command | [s] Skip (if PR already opened) | [q] Quit: "
        )
        while True:
            ans = self.input_fn(prompt).strip().lower()
            if ans == "":
                return "run"
            if ans in ("s", "skip"):
                return "skip"
            if ans in ("q", "quit"):
                raise AbortRelease(f"Aborted at step [{step_id}].")
            self.info("Please press Enter, 's', or 'q'.")

    def confirm_manual(
        self, step_id: str, instructions: str, *, optional: bool = False
    ) -> None:
        self.notify(f"\n⏸ Step [{step_id}]: Manual action required:\n  {instructions}")
        prompt = (
            "[Enter] Done, continue | [s] Skip | [q] Quit: "
            if optional
            else "[Enter] Done, continue | [q] Quit: "
        )
        while True:
            ans = self.input_fn(prompt).strip().lower()
            if ans == "" or (optional and ans in ("s", "skip")):
                return
            if ans in ("q", "quit"):
                raise AbortRelease(f"Aborted at step [{step_id}].")
            allowed = "Enter, 's', or 'q'" if optional else "Enter or 'q'"
            self.info(f"Please press {allowed}.")

    def confirm_finalize(self, step_id: str, message: str) -> bool:
        self.notify(f"\n⏸ Step [{step_id}]: {message}")
        while True:
            ans = self.input_fn(
                "[Enter] Close issue | [s]kip: Leave open & finish | [q] Quit: "
            ).strip().lower()
            if ans in ("q", "quit"):
                raise AbortRelease(f"Aborted at step [{step_id}].")
            if ans == "":
                return True
            if ans in ("s", "skip"):
                return False
            self.info("Please press Enter, 's', or 'q'.")

    def prompt_on_failure(
        self, step_id: str, reason: str, *, allow_skip: bool = False
    ) -> str:
        self.notify(f"\n❌ Step [{step_id}] failed: {reason}")
        prompt = (
            "Action? [r]etry (default) / [s]kip / [q]uit: "
            if allow_skip
            else "Action? [r]etry (default) / [q]uit: "
        )
        while True:
            ans = self.input_fn(prompt).strip().lower()
            if ans in ("", "r", "retry"):
                return "retry"
            if allow_skip and ans in ("s", "skip"):
                return "skip"
            if ans in ("q", "quit"):
                raise AbortRelease(f"Aborted at step [{step_id}].")
            allowed = "'r' (retry), 's' (skip), or 'q' (quit)" if allow_skip else "'r' (retry) or 'q' (quit)"
            self.info(f"Please enter {allowed}.")

    def prompt_for_pr(
        self,
        step_id: str,
        prompt_header: str,
        default_repo: str,
        *,
        optional: bool = False,
    ) -> Optional[PullRequestRef]:
        prompt = (
            f"Enter PR number/URL (default repo {default_repo}), [s]kip, or [q]uit: "
            if optional
            else f"Enter PR number/URL (default repo {default_repo}), or [q]uit: "
        )
        while True:
            self.notify(prompt_header)
            raw = self.input_fn(prompt).strip()
            low = raw.lower()
            if low in ("q", "quit"):
                raise AbortRelease(f"Aborted at step [{step_id}].")
            if optional and low in ("s", "skip"):
                return None
            pr = parse_pr_ref_text(raw, default_repo)
            if pr is not None:
                return pr
            self.info(f"Could not parse PR reference from {raw!r}.")

    def run_local_script(self, cmd: list[str], env: dict[str, str]) -> LocalScriptResult:
        if self.is_mock_api:
            cmd_display = " ".join(shlex.quote(part) for part in cmd)
            self.warn(
                f"❌ Running local release scripts is not allowed against a non-default --api-url "
                f"(mock API mode): {cmd_display}. Falling back to manual PR resolution."
            )
            return LocalScriptResult(returncode=1, stdout="", disallowed=True)

        merged_env = os.environ.copy()
        merged_env.update(env)
        captured: list[str] = []
        try:
            proc = subprocess.Popen(
                cmd,
                cwd=self.repo_root,
                env=merged_env,
                stdout=subprocess.PIPE,
                text=True,
                encoding="utf-8",
                errors="replace",
                bufsize=1,
            )
        except OSError as err:
            raise RuntimeError(f"Failed to launch local script {cmd[0]!r}: {err}") from err
        with proc:
            assert proc.stdout is not None
            try:
                for line in proc.stdout:
                    sys.stdout.write(line)
                    sys.stdout.flush()
                    captured.append(line)
                proc.wait()
            except BaseException:
                proc.terminate()
                try:
                    proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()
                raise
            return LocalScriptResult(returncode=proc.returncode, stdout="".join(captured))

    def wait_for_command(self, timeout_seconds: float) -> Optional[WaitCommand]:
        if timeout_seconds <= 0:
            return None
        if self.sleep_fn is not time.sleep or not sys.stdin.isatty():
            self.sleep_fn(timeout_seconds)
            return None
        deadline = time.monotonic() + timeout_seconds
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return None
            ready, _, _ = select.select([sys.stdin], [], [], remaining)
            if not ready:
                return None
            line = sys.stdin.readline()
            if line == "":
                raise AbortRelease("Interrupted by user.")
            return parse_wait_command(line)
