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
- Locating the release issue and verifying pre-flight readiness (steps 1-4).
- Posting ChatOps commands and polling GitHub Actions / Release Log for completion.
- Pausing for local PR-creation scripts (running them on Enter) and polling until
  the resulting PRs are merged (allowing replacement PR selection on retry).
- Running `/create-draft-release` in parallel with image promotion (`promote_pull.sh`
  and `kubernetes/k8s.io` PR merge) before joining on `/publish-release`.
- Treating checklist checkboxes as soft enablers: if checked `[x]`, the step is
  treated as already done; if unchecked `[ ]`, it never hard-blocks execution.

Usage:
  ./hack/releasing/coordinator/coordinator.py <version> [options]

Positional arguments:
  version                    Release version to process (format: vX.Y.Z, e.g. v0.20.8).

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
  Pass `--api-url <URL>` (e.g. `http://127.0.0.1:8787`) to point `GitHubClient`
  at a local mock server instead of `https://api.github.com`. A mock server must
  implement the following GitHub REST API v3 endpoints:
    - GET /repos/{repo}/issues?state=open&labels=area/release&per_page=100
        Returns list of issue objects (`number`, `title`, `html_url`).
    - GET /repos/{repo}/issues/{issue_number}
        Returns issue object (`body`).
    - GET /repos/{repo}/issues/{issue_number}/comments?per_page=100&page={page}
        Returns paginated list of comment objects (`id`, `body`, `created_at`,
        `user.login`).
    - POST /repos/{repo}/issues/{issue_number}/comments
        Accepts `{"body": "..."}` to post a ChatOps command comment.
    - PATCH /repos/{repo}/issues/{issue_number}
        Accepts `{"state": "closed"}` to close the release issue.
    - GET /repos/{pr_repo}/pulls/{pr_number}
        Returns PR object (`state`, `merged`, `html_url`).
    - GET /repos/{repo}/actions/runs/{run_id}
        Returns workflow run object (`status`, `conclusion`).
    - GET /repos/{repo}/releases?per_page=50
        Returns list of release objects (`tag_name`, `draft`, `prerelease`).
    - GET /user
        Returns user object (`login`), used when `GITHUB_USER` is unset.
"""

from __future__ import annotations

import argparse
from dataclasses import dataclass
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time
from typing import Any, Callable, Optional
import urllib.error
import urllib.parse
import urllib.request

_COORDINATOR_DIR = Path(__file__).resolve().parent
_RELEASING_DIR = _COORDINATOR_DIR.parent
for _p in (str(_COORDINATOR_DIR), str(_RELEASING_DIR)):
    if _p not in sys.path:
        sys.path.insert(0, _p)

from mark_step_done import LOG_MARKER_START
from release_graph import (
    CHECKLIST_LINE_RE,
    REPO_ROOT,
    STEP_ID_RE,
    STEP_MARKER_RE,
    TEMPLATE_PATH,
    ReleaseGraph,
    Version,
    build_release_graph,
    checklist_section,
    parse_version,
    step_key,
    verify_issue_matches_template,
)
from step import (
    CHATOPS_START_TIMEOUT_SECONDS,
    CHATOPS_START_WARN_SECONDS,
    PR_REF_RE,
    PR_URL_RE,
    AbortRelease,
    ChatOpsHandle,
    ChatOpsStep,
    IssueComment,
    LocalScriptStep,
    ManualStep,
    ParsedStepState,
    PendingStepHandle,
    PrereqStep,
    PrWaitHandle,
    PullRequestRef,
    ReleaseIssue,
    ReleaseLogEntry,
    Step,
    WaitPrStep,
    chatops_log_succeeded,
    command_log_title,
    comment_triggers_command,
    entry_is_newer,
    find_failure_comment_after,
    parse_pr_ref_text,
    parse_utc_timestamp,
)

DEFAULT_REPO = "kubernetes-sigs/kueue"
DEFAULT_API_URL = "https://api.github.com"
DEFAULT_POLL_INTERVAL = 30
DEFAULT_RETRY_ATTEMPTS = 3
RETRY_ON_GET_RESPONSE = frozenset({429, 500, 502, 503, 504})

ENTRY_RE = re.compile(
    r'<!--\s*entry-start\s+title="(?P<title>[^"]+)"(?:\s+keep[-_]in[-_]history="[^"]*")?\s*-->'
    r"(?P<body>.*?)"
    r"<!--\s*entry-end\s*-->",
    re.DOTALL,
)
ACTION_RUN_RE = re.compile(r"Action link:\s*\S+/actions/runs/(\d+)")
TIMESTAMP_RE = re.compile(r"Timestamp:\s*(.+)")


@dataclass
class ChecklistItem:
    checked: bool
    text: str
    step_id: Optional[str] = None
    step_marker: Optional[str] = None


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

    if step.pr_example_hint:
        for item in items:
            if step.pr_example_hint in item.text:
                return item

    if step.text_hints:
        for item in items:
            lowered = item.text.lower()
            if all(hint.lower() in lowered for hint in step.text_hints):
                return item

    return None


def local_script_completion_reason(
    release_issue: ReleaseIssue,
    graph: ReleaseGraph,
    step_id: str,
) -> Optional[str]:
    """Return a completion reason if a local_script step's downstream wait_pr step already has a PR."""
    for child_id, child in graph.items():
        if child.kind != "wait_pr" or step_id not in child.required_steps:
            continue
        pr = release_issue.pr_ref(child_id)
        if pr is not None:
            return f"already completed (PR {pr.display} linked on step [{child_id}])"
        if release_issue.is_checked(child_id):
            return f"already completed (downstream step [{child_id}] is checked off)"
    return None


def step_completion_reason(
    release_issue: ReleaseIssue,
    graph: ReleaseGraph,
    step_id: str,
    pr_is_merged: Optional[Callable[[PullRequestRef], bool]] = None,
) -> Optional[str]:
    """Return a reason string if `step_id` is already complete (via checkbox or met requirements)."""
    if release_issue.is_checked(step_id):
        return "already checked off on the issue"

    step = graph.get(step_id)
    if step is None:
        return None

    if step.kind in ("chatops", "prereq") and chatops_log_succeeded(release_issue, step):
        return "already succeeded in Release Log"

    if step.kind == "local_script":
        return local_script_completion_reason(release_issue, graph, step_id)

    if step.kind == "wait_pr" and pr_is_merged is not None:
        pr = release_issue.pr_ref(step_id)
        if pr is not None and pr_is_merged(pr):
            return f"already completed (PR {pr.display} is merged)"

    return None


def check_readiness(release_issue: ReleaseIssue, graph: ReleaseGraph) -> list[str]:
    """Verify required prereq steps in `graph` are completed. Returns unmet requirement descriptions."""
    missing: list[str] = []

    for step_id, step in graph.items():
        if step.kind != "prereq" or step.optional:
            continue
        if step_completion_reason(release_issue, graph, step_id) is None:
            missing.append(f"[{step_id}] {step.description}")

    return missing


def verify_issue(
    release_issue: ReleaseIssue,
    graph: ReleaseGraph,
    pr_is_merged: Optional[Callable[[PullRequestRef], bool]] = None,
) -> list[str]:
    """Verify that step requirements are fulfilled on the release issue:

    1. Required pre-requisite steps in `graph` are completed.
    2. No checked `[x]` step has an unfulfilled required step
       (a step cannot be marked ok while its required parent step is not ok).
    """
    errors: list[str] = []

    for missing in check_readiness(release_issue, graph):
        errors.append(f"Missing pre-requisite: {missing}")

    pr_cache: dict[PullRequestRef, bool] = {}

    def _cached_pr_is_merged(pr: PullRequestRef) -> bool:
        assert pr_is_merged is not None
        if pr not in pr_cache:
            pr_cache[pr] = pr_is_merged(pr)
        return pr_cache[pr]

    pr_check = _cached_pr_is_merged if pr_is_merged is not None else None

    for step_id, step in graph.items():
        if not release_issue.is_checked(step_id):
            continue
        for req_id in step.required_steps:
            if step_completion_reason(release_issue, graph, req_id, pr_is_merged=pr_check) is None:
                errors.append(
                    f"Invalid checkmark: step [{step_id}] is checked off, "
                    f"but required step [{req_id}] is not completed."
                )

    return errors


def parse_release_log_entries(issue_body: str) -> dict[str, ReleaseLogEntry]:
    """Parse all active entries from the issue body's Release Log into a title -> entry map."""
    log_idx = issue_body.find(LOG_MARKER_START)
    if log_idx == -1:
        return {}
    log_section = issue_body[log_idx:]
    # Only search the active details section (before history).
    hist_idx = log_section.find("<!-- history-section-start -->")
    if hist_idx != -1:
        log_section = log_section[:hist_idx]

    entries: dict[str, ReleaseLogEntry] = {}
    for match in ENTRY_RE.finditer(log_section):
        title = match.group("title")
        if title in entries:
            continue
        body = match.group("body").strip()
        ts_match = TIMESTAMP_RE.search(body)
        run_match = ACTION_RUN_RE.search(body)
        action_link = None
        link_match = re.search(r"Action link:\s*(\S+)", body)
        if link_match:
            action_link = link_match.group(1)
        entries[title] = ReleaseLogEntry(
            title=title,
            timestamp=ts_match.group(1).strip() if ts_match else None,
            run_id=run_match.group(1) if run_match else None,
            action_link=action_link,
            body=body,
        )
    return entries


def parse_release_issue(
    issue_body: str,
    graph: ReleaseGraph,
    kueue_repo: str = DEFAULT_REPO,
    *,
    number: int = 0,
    title: str = "",
    url: str = "",
) -> ReleaseIssue:
    """Parse checklist checkboxes, PR references, and Release Log entries in a single pass."""
    items = parse_checklist(issue_body)
    steps: dict[str, ParsedStepState] = {}
    for step_id, step in graph.items():
        item = find_checklist_item(items, step)
        checked = bool(item and item.checked)
        pr_ref = None
        if item and step.pr_default_repo:
            # Strip trailing example comment so example PR numbers (#211, etc.) are ignored.
            text = re.split(r"<!--\s*example\b", item.text, maxsplit=1)[0]
            default_repo = step.pr_default_repo.format(kueue_repo=kueue_repo)
            pr_ref = parse_pr_ref_text(text, default_repo)
        steps[step_id] = ParsedStepState(checked=checked, pr_ref=pr_ref)
    return ReleaseIssue(
        number=number,
        title=title,
        url=url,
        steps=steps,
        log_entries=parse_release_log_entries(issue_body),
    )


def extract_pr_ref(
    issue_body: str, step_id: str, kueue_repo: str, graph: ReleaseGraph
) -> Optional[PullRequestRef]:
    """Extract a PR reference from a 'Wait for PR to merge' checklist line."""
    return parse_release_issue(issue_body, graph, kueue_repo).pr_ref(step_id)


def is_latest_semver(version: Version, published_tags: list[str]) -> bool:
    highest = version.tuple
    for tag in published_tags:
        try:
            parsed = parse_version(tag)
        except ValueError:
            continue
        if parsed.tuple > highest:
            return False
    return True


class GitHubClient:
    """GitHub REST API v3 client using stdlib urllib.request."""

    def __init__(
        self,
        repo: str,
        api_url: str = DEFAULT_API_URL,
        token: Optional[str] = None,
        timeout: int = 30,
        retry_attempts: int = DEFAULT_RETRY_ATTEMPTS,
        sleep_fn: Callable[[float], None] = time.sleep,
    ) -> None:
        self.repo = repo
        self.api_url = api_url.rstrip("/")
        self.timeout = timeout
        self.retry_attempts = retry_attempts
        self.sleep_fn = sleep_fn
        self.token = token if token is not None else self._resolve_token()

    def _resolve_token(self) -> Optional[str]:
        if self.api_url != DEFAULT_API_URL:
            return None
        for env_var in ("GITHUB_TOKEN", "GH_TOKEN"):
            val = os.environ.get(env_var, "").strip()
            if val:
                return val
        try:
            proc = subprocess.run(
                ["gh", "auth", "token"],
                capture_output=True,
                text=True,
                check=False,
            )
            if proc.returncode == 0 and proc.stdout.strip():
                return proc.stdout.strip()
        except FileNotFoundError:
            pass
        return None

    def _url(self, path: str, query: Optional[dict[str, str]] = None) -> str:
        url = f"{self.api_url}{path}"
        if query:
            url = f"{url}?{urllib.parse.urlencode(query)}"
        return url

    @staticmethod
    def _retry_delay(attempt: int, headers: Any) -> float:
        delay = float(2**attempt)
        retry_after = headers.get("Retry-After") if headers else None
        if not retry_after:
            return delay
        try:
            return max(0.0, float(retry_after))
        except ValueError:
            return delay

    def _request(
        self,
        method: str,
        url: str,
        payload: Optional[dict[str, Any]] = None,
    ) -> Any:
        headers = {
            "Accept": "application/vnd.github+json",
            "User-Agent": "kueue-release-coordinator",
            "X-GitHub-Api-Version": "2022-11-28",
        }
        if self.token:
            headers["Authorization"] = f"Bearer {self.token}"
        data = None
        if payload is not None:
            data = json.dumps(payload).encode("utf-8")
            headers["Content-Type"] = "application/json"

        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        host = urllib.parse.urlparse(url).hostname
        opener = (
            urllib.request.build_opener(urllib.request.ProxyHandler({}))
            if host in ("127.0.0.1", "localhost", "::1")
            else urllib.request.build_opener()
        )
        max_retries = max(0, self.retry_attempts) if method == "GET" else 0
        for attempt in range(max_retries + 1):
            try:
                with opener.open(req, timeout=self.timeout) as resp:
                    raw = resp.read().decode("utf-8")
                    return json.loads(raw) if raw.strip() else None
            except urllib.error.HTTPError as err:
                detail = err.read().decode("utf-8", errors="replace").strip()
                if attempt < max_retries and err.code in RETRY_ON_GET_RESPONSE:
                    self.sleep_fn(self._retry_delay(attempt, err.headers))
                    continue
                raise RuntimeError(f"GitHub API {method} {url} failed (HTTP {err.code}): {detail}") from err
            except (urllib.error.URLError, TimeoutError) as err:
                if attempt < max_retries:
                    self.sleep_fn(float(2**attempt))
                    continue
                reason = err.reason if isinstance(err, urllib.error.URLError) else err
                raise RuntimeError(f"GitHub API {method} {url} connection error: {reason}") from err

    def find_release_issue(self, version: Version) -> tuple[int, str, str]:
        url = self._url(
            f"/repos/{self.repo}/issues",
            query={"state": "open", "labels": "area/release", "per_page": "100"},
        )
        issues = self._request("GET", url) or []
        exact = re.compile(rf"^(?:📦\s+)?Release\s+{re.escape(version.raw)}$")
        matches = [
            issue
            for issue in issues
            if "pull_request" not in issue and exact.match(issue.get("title", "").strip())
        ]
        if not matches:
            raise RuntimeError(
                f"No open release issue found in {self.repo} with title 'Release {version.raw}'."
            )
        if len(matches) > 1:
            nums = ", ".join(f"#{m['number']}" for m in matches)
            raise RuntimeError(f"Multiple open release issues match {version.raw}: {nums}")
        match = matches[0]
        return int(match["number"]), match["title"], match.get("html_url") or match.get("url", "")

    def get_issue_body(self, issue_number: int) -> str:
        data = self._request("GET", self._url(f"/repos/{self.repo}/issues/{issue_number}"))
        return data.get("body") or ""

    def list_issue_comments(self, issue_number: int) -> list[IssueComment]:
        comments: list[IssueComment] = []
        page = 1
        while True:
            items = self._request(
                "GET",
                self._url(
                    f"/repos/{self.repo}/issues/{issue_number}/comments",
                    query={"per_page": "100", "page": str(page)},
                ),
            ) or []
            for item in items:
                comments.append(
                    IssueComment(
                        id=int(item.get("id", 0)),
                        body=str(item.get("body") or ""),
                        created_at=parse_utc_timestamp(item.get("created_at")),
                        author=str((item.get("user") or {}).get("login") or ""),
                    )
                )
            if len(items) < 100:
                break
            page += 1
        return comments

    def post_comment(self, issue_number: int, body: str) -> Optional[IssueComment]:
        data = self._request(
            "POST",
            self._url(f"/repos/{self.repo}/issues/{issue_number}/comments"),
            payload={"body": body},
        )
        if isinstance(data, dict) and data:
            return IssueComment(
                id=int(data.get("id", 0)),
                body=str(data.get("body") or body),
                created_at=parse_utc_timestamp(data.get("created_at")),
                author=str((data.get("user") or {}).get("login") or ""),
            )
        return None

    def close_issue(self, issue_number: int) -> None:
        self._request(
            "PATCH",
            self._url(f"/repos/{self.repo}/issues/{issue_number}"),
            payload={"state": "closed"},
        )

    def get_pr_state(self, pr: PullRequestRef) -> tuple[str, str]:
        data = self._request("GET", self._url(f"/repos/{pr.repo}/pulls/{pr.number}"))
        state = "MERGED" if data.get("merged") else str(data.get("state", "")).upper()
        return state, data.get("html_url") or data.get("url") or pr.display

    def get_run_status(self, run_id: str) -> tuple[str, str]:
        data = self._request("GET", self._url(f"/repos/{self.repo}/actions/runs/{run_id}"))
        return data.get("status", ""), data.get("conclusion") or ""

    def list_published_release_tags(self) -> list[str]:
        releases = self._request(
            "GET",
            self._url(f"/repos/{self.repo}/releases", query={"per_page": "50"}),
        ) or []
        return [
            r["tag_name"]
            for r in releases
            if not r.get("draft") and not r.get("prerelease") and r.get("tag_name")
        ]

    def current_user(self) -> str:
        env_user = os.environ.get("GITHUB_USER", "").strip()
        if env_user:
            return env_user
        try:
            data = self._request("GET", self._url("/user"))
        except RuntimeError as err:
            raise RuntimeError(
                f"Unable to identify GitHub user via GET /user ({err}). "
                "Set the GITHUB_USER environment variable and re-run."
            ) from err
        login = str((data or {}).get("login", "")).strip()
        if not login:
            raise RuntimeError(
                "Unable to identify GitHub user: GET /user returned no 'login'. "
                "Set the GITHUB_USER environment variable and re-run."
            )
        return login


class ReleaseCoordinator:
    def __init__(
        self,
        version: Version,
        gh: GitHubClient,
        repo_root: Path,
        poll_interval: int = DEFAULT_POLL_INTERVAL,
        skip_readiness_check: bool = False,
        graph: Optional[ReleaseGraph] = None,
        input_fn: Callable[[str], str] = input,
        sleep_fn: Callable[[float], None] = time.sleep,
        run_local_fn: Optional[Callable[[list[str], dict[str, str]], int]] = None,
        now_fn: Optional[Callable[[], datetime]] = None,
    ) -> None:
        self.version = version
        self.gh = gh
        self.repo_root = repo_root
        self.poll_interval = poll_interval
        self.skip_readiness_check = skip_readiness_check
        self.graph: ReleaseGraph = graph if graph is not None else ReleaseGraph(version=version)
        self.input_fn = input_fn
        self.sleep_fn = sleep_fn
        self.run_local_fn = run_local_fn or self._default_run_local
        self.now_fn: Callable[[], datetime] = now_fn or (lambda: datetime.now(timezone.utc))
        self.github_user: str = ""
        self.release_issue: ReleaseIssue = ReleaseIssue()
        self._pending_steps: dict[str, PendingStepHandle] = {}

    def run(self) -> None:
        number, title, url = self.gh.find_release_issue(self.version)
        self.release_issue = ReleaseIssue(number=number, title=title, url=url)
        self.github_user = self.gh.current_user()
        print(f"📦 Found release issue #{self.release_issue.number}: {self.release_issue.title}")
        print(f"   URL: {self.release_issue.url}")
        print(f"   Release type: {'patch' if self.version.is_patch else 'major/minor'}")

        body = self.gh.get_issue_body(self.release_issue.number)
        if not self.graph:
            template_graph = build_release_graph(
                TEMPLATE_PATH.read_text(encoding="utf-8"), version=self.version
            )
            verify_issue_matches_template(body, template_graph, self.version)
            self.graph = template_graph
        self.release_issue = parse_release_issue(
            body,
            self.graph,
            self.gh.repo,
            number=self.release_issue.number,
            title=self.release_issue.title,
            url=self.release_issue.url,
        )

        print(f"\n📋 Release flow ({self.version.raw}):")
        print(self.graph.visualize())
        print()

        if not self.skip_readiness_check:
            errors = self._verify_release_issue()
            if errors:
                print("\n❌ Release issue verification failed:")
                for item in errors:
                    print(f"   - {item}")
                print("\nFix the above issues (or pass --skip-readiness-check) and re-run.")
                sys.exit(1)
            print("✅ Release issue verification passed.")

        for step_id, step in self.graph.items():
            self._execute_step(step_id, step)
        self._wait_for_pending_steps()
        print(f"\n🎉 Release {self.version.raw} complete!")

    def _verify_release_issue(self) -> list[str]:
        def _pr_is_merged(pr: PullRequestRef) -> bool:
            state, _url = self.gh.get_pr_state(pr)
            return state == "MERGED"

        return verify_issue(self.release_issue, self.graph, pr_is_merged=_pr_is_merged)

    def _execute_step(self, step_id: str, step: Step) -> None:
        if step.required_steps:
            self._wait_for_pending_steps(step_ids=step.required_steps, before_step_id=step_id)

        if not self._should_skip_step(step_id, step):
            if step.optional and not self._confirm_optional_step(step_id, step):
                return
            handle = step.execute(self, step_id)
            if handle is not None:
                self._pending_steps[step_id] = handle

        if step.close_issue_after:
            self._wait_for_pending_steps()
            self._finalize_issue(step_id, step)

    def _wait_for_pending_steps(
        self,
        step_ids: Optional[tuple[str, ...]] = None,
        before_step_id: Optional[str] = None,
    ) -> None:
        if not self._pending_steps:
            return
        if step_ids is None:
            pending = list(self._pending_steps.values())
            self._pending_steps.clear()
        else:
            target = set(step_ids)
            pending = [h for sid, h in self._pending_steps.items() if sid in target]
            for h in pending:
                self._pending_steps.pop(h.step_id, None)
        if not pending:
            return

        still_waiting: list[PendingStepHandle] = []
        for h in pending:
            if self.release_issue.is_checked(h.step_id):
                print(h.completed_message())
            else:
                still_waiting.append(h)

        if not still_waiting:
            return

        self._print_pending_wait(still_waiting, before_step_id)

        while still_waiting:
            self.sleep_fn(self.poll_interval)
            self.sync_release_issue()

            remaining: list[PendingStepHandle] = []
            changed = False
            all_active_handles = list(still_waiting) + list(self._pending_steps.values())
            for handle in still_waiting:
                next_handle, handle_changed = self._poll_pending_step(
                    handle,
                    self.release_issue,
                    active_handles=all_active_handles,
                )
                changed = changed or handle_changed
                if next_handle is not None:
                    remaining.append(next_handle)

            still_waiting = remaining
            if changed and still_waiting:
                self._print_pending_wait(still_waiting, before_step_id)

    @staticmethod
    def _has_earlier_chatops_handle(
        handle: ChatOpsHandle, active_handles: list[PendingStepHandle]
    ) -> bool:
        """Return True if an earlier-triggered ChatOpsHandle is still active on this issue."""
        for other in active_handles:
            if not isinstance(other, ChatOpsHandle) or other.step_id == handle.step_id:
                continue
            if other.attached:
                return True
            if other.trigger_time is not None and handle.trigger_time is not None:
                if (other.trigger_time, other.step_id) < (handle.trigger_time, handle.step_id):
                    return True
            elif other.step_id < handle.step_id:
                return True
        return False

    def _poll_pending_step(
        self,
        handle: PendingStepHandle,
        state: ReleaseIssue,
        *,
        active_handles: Optional[list[PendingStepHandle]] = None,
    ) -> tuple[Optional[PendingStepHandle], bool]:
        """Poll a single pending handle, returning `(next_handle_or_None, wait_banner_changed)`."""
        if isinstance(handle, ChatOpsHandle):
            other_active = self._has_earlier_chatops_handle(handle, active_handles or [])
            status, detail = handle.check(self.gh, state, other_chatops_active=other_active)
        else:
            status, detail = handle.check(self.gh, state)
        if status == "done":
            print(handle.completed_message(detail))
            return None, True
        if status != "failed":
            return handle, False

        action = self.prompt_on_failure(
            handle.step_id,
            detail or "Command failed.",
            allow_skip=handle.step.optional,
        )
        if action == "skip":
            return None, True
        new_handle = handle.retry(self)
        if new_handle is None:
            return None, True
        return new_handle, new_handle.wait_message() != handle.wait_message()

    def _print_pending_wait(
        self, still_waiting: list[PendingStepHandle], before_step_id: Optional[str] = None
    ) -> None:
        if len(still_waiting) > 1:
            context = f" before step [{before_step_id}]" if before_step_id else ""
            print(f"⏳ Waiting on {len(still_waiting)} operations{context}:")
            for h in still_waiting:
                print(f"   - {h.wait_message()}")
        elif len(still_waiting) == 1:
            print(still_waiting[0].wait_message())

    def _should_skip_step(self, step_id: str, step: Step) -> bool:
        if step.kind == "prereq":
            return True
        reason = step_completion_reason(self.release_issue, self.graph, step_id)
        if reason is not None:
            print(f"✅ Step [{step_id}] is {reason} — skipping.")
            return True
        if step.only_if_latest:
            published_tags = self.gh.list_published_release_tags()
            if not is_latest_semver(self.version, published_tags):
                print(
                    f"↪ Step [{step_id}]: {self.version.raw} is not the latest published release — "
                    f"skipping {step.description}."
                )
                return True
        return False

    def _confirm_optional_step(self, step_id: str, step: Step) -> bool:
        desc = self.format(step.description)
        self.notify(f"\n⏸ Step [{step_id}] is optional: {desc}")
        while True:
            ans = self.input_fn("Run this optional step? [y]es / [n]o (default) / [q]uit: ").strip().lower()
            if ans in ("y", "yes"):
                return True
            if ans in ("", "n", "no"):
                print(f"↪ Skipping optional step [{step_id}].")
                return False
            if ans in ("q", "quit"):
                raise AbortRelease(f"Aborted at step [{step_id}].")
            print("Please enter 'y' (yes), 'n' (no), or 'q' (quit).")

    def _finalize_issue(self, step_id: str, step: Step) -> None:
        msg = self.format(step.confirm_message or "Close release issue #{issue_number}?")
        self.notify(f"\n⏸ Step [{step_id}]: {msg}")
        while True:
            ans = self.input_fn(
                "[Enter] Close issue | [s]kip: Leave open & finish | [q] Quit: "
            ).strip().lower()
            if ans in ("q", "quit"):
                raise AbortRelease(f"Aborted at step [{step_id}].")
            if ans == "":
                self.gh.close_issue(self.release_issue.number)
                print(f"✅ Closed issue #{self.release_issue.number}.")
                return
            if ans in ("s", "skip"):
                print(f"↪ Leaving issue #{self.release_issue.number} open.")
                return
            print("Please press Enter, 's', or 'q'.")

    def sync_release_issue(self) -> ReleaseIssue:
        body = self.gh.get_issue_body(self.release_issue.number)
        self.release_issue = parse_release_issue(
            body,
            self.graph,
            self.gh.repo,
            number=self.release_issue.number,
            title=self.release_issue.title,
            url=self.release_issue.url,
        )
        return self.release_issue

    def prompt_on_failure(self, step_id: str, reason: str, allow_skip: bool = False) -> str:
        """Inform the user of a failure and await a signal: 'retry', 'skip' (if optional), or 'quit'."""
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
            print(f"Please enter {allowed}.")

    def format(self, template: str) -> str:
        return template.format(
            version=self.version.raw,
            kueue_repo=self.gh.repo,
            issue_number=self.release_issue.number,
            issue_url=self.release_issue.url,
        )

    def notify(self, message: str) -> None:
        print(f"\a{message}", flush=True)

    def _default_run_local(self, cmd: list[str], env: dict[str, str]) -> int:
        merged_env = os.environ.copy()
        merged_env.update(env)
        proc = subprocess.run(cmd, cwd=self.repo_root, env=merged_env, check=False)
        return proc.returncode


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
    if args.poll_interval < 0:
        parser.error("--poll-interval must be >= 0.")
    if args.retry_attempts < 0:
        parser.error("--retry-attempts must be >= 0.")
    try:
        version = parse_version(args.version)
    except ValueError as err:
        parser.error(str(err))

    gh = GitHubClient(
        repo=args.repo,
        api_url=args.api_url,
        retry_attempts=args.retry_attempts,
    )
    coordinator = ReleaseCoordinator(
        version=version,
        gh=gh,
        repo_root=REPO_ROOT,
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
