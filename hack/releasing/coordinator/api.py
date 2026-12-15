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

"""Immutable context/value records and the external configurable API handler."""

from __future__ import annotations

from abc import ABC, abstractmethod
from dataclasses import dataclass
from datetime import datetime, timezone
import http.client
import json
import math
import os
import re
import subprocess
import time
from typing import Any, Callable, Optional
import urllib.error
import urllib.parse
import urllib.request

DEFAULT_REPO = "kubernetes-sigs/kueue"
DEFAULT_API_URL = "https://api.github.com"
DEFAULT_RETRY_ATTEMPTS = 3
DEFAULT_PAGE_SIZE = 100
MAX_RETRY_AFTER_SECONDS = 60.0
MAX_PAGINATION_PAGES = 5
MAX_ERROR_BODY_BYTES = 4096
MAX_ERROR_DETAIL_CHARS = 500
RETRY_ON_GET_RESPONSE = frozenset({429, 500, 502, 503, 504})
RELEASE_WORKFLOW_FILE = "release-utils.yml"
_AUTH_ALLOWED_ORIGIN = ("https", "api.github.com", 443)

_REPO_SLUG_PATTERN = r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+"
_POSITIVE_INT_PATTERN = r"[1-9]\d*"
VERSION_RE = re.compile(r"v(\d+)\.(\d+)\.(\d+)")
REPO_SLUG_RE = re.compile(_REPO_SLUG_PATTERN)
PR_URL_RE = re.compile(
    rf"(?<![A-Za-z0-9_.-])https://github\.com/({_REPO_SLUG_PATTERN})/pull/({_POSITIVE_INT_PATTERN})(?![A-Za-z0-9_-])"
)
PR_REF_RE = re.compile(
    rf"(?<![A-Za-z0-9_./-])(?:({_REPO_SLUG_PATTERN}))?#({_POSITIVE_INT_PATTERN})(?![A-Za-z0-9_-])"
)
BARE_PR_NUM_RE = re.compile(_POSITIVE_INT_PATTERN)


def _default_port(scheme: str) -> int:
    return 443 if scheme == "https" else 80


def is_valid_repo_slug(repo: str) -> bool:
    """Return True if `repo` is a valid `owner/name` slug without dot path segments."""
    if not REPO_SLUG_RE.fullmatch(repo):
        return False
    owner, name = repo.split("/", 1)
    return owner not in (".", "..") and name not in (".", "..")


def normalize_api_url(api_url: str) -> str:
    """Validate and canonicalize a GitHub API base URL (scheme, host, default port, trailing slash)."""
    if "\n" in api_url or "\r" in api_url:
        raise ValueError(
            f"Invalid API URL {api_url!r}. Expected an http:// or https:// URL without control characters."
        )
    cleaned = api_url.strip()
    parsed = urllib.parse.urlparse(cleaned)
    scheme = parsed.scheme.lower()
    if (
        scheme not in ("http", "https")
        or not parsed.hostname
        or parsed.username is not None
        or parsed.password is not None
        or parsed.query
        or parsed.fragment
    ):
        raise ValueError(
            f"Invalid API URL {api_url!r}. Expected an http:// or https:// URL with a host "
            "and no credentials, query string, or fragment."
        )
    try:
        port = parsed.port
    except ValueError as err:
        raise ValueError(f"Invalid API URL {api_url!r}: {err}") from err
    host = parsed.hostname.lower()
    host_display = f"[{host}]" if ":" in host else host
    netloc = host_display if port is None or port == _default_port(scheme) else f"{host_display}:{port}"
    path = parsed.path.rstrip("/")
    return f"{scheme}://{netloc}{path}"


class _NoRedirectHandler(urllib.request.HTTPRedirectHandler):
    """Unconditionally refuse all HTTP 3xx redirects to prevent token leakage and redirect SSRF."""

    def redirect_request(  # type: ignore[override]
        self,
        req: urllib.request.Request,
        fp: Any,
        code: int,
        msg: str,
        headers: Any,
        newurl: str,
    ) -> None:
        raise urllib.error.HTTPError(
            req.full_url,
            code,
            f"HTTP redirect ({code}) refused",
            headers,
            fp,
        )


@dataclass(frozen=True)
class Version:
    major: int
    minor: int
    patch: int

    @property
    def raw(self) -> str:
        return f"v{self.major}.{self.minor}.{self.patch}"

    @property
    def is_patch(self) -> bool:
        return self.patch > 0

    @property
    def is_major_or_minor(self) -> bool:
        return self.patch == 0

    @property
    def tuple(self) -> tuple[int, int, int]:
        return (self.major, self.minor, self.patch)


def parse_version(raw: str) -> Version:
    match = None if ("\n" in raw or "\r" in raw) else VERSION_RE.fullmatch(raw.strip())
    if not match:
        raise ValueError(f"Invalid release version {raw!r}. Expected format: vX.Y.Z (e.g. v0.20.8).")
    return Version(int(match.group(1)), int(match.group(2)), int(match.group(3)))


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


@dataclass(frozen=True)
class PullRequestRef:
    repo: str
    number: int

    @property
    def display(self) -> str:
        return f"{self.repo}#{self.number}"


def parse_pr_ref_text(text: str, default_repo: str) -> Optional[PullRequestRef]:
    """Parse a PR URL, `owner/repo#123`, `#123`, or bare numeric `123` into a PullRequestRef."""
    url_match = PR_URL_RE.search(text)
    if url_match:
        repo = url_match.group(1)
        if not is_valid_repo_slug(repo):
            return None
        return PullRequestRef(repo=repo, number=int(url_match.group(2)))
    ref_match = PR_REF_RE.search(text)
    if ref_match:
        repo = ref_match.group(1) or default_repo
        if not is_valid_repo_slug(repo):
            return None
        return PullRequestRef(repo=repo, number=int(ref_match.group(2)))
    bare = text.strip()
    if BARE_PR_NUM_RE.fullmatch(bare):
        if not is_valid_repo_slug(default_repo):
            return None
        return PullRequestRef(repo=default_repo, number=int(bare))
    return None


@dataclass(frozen=True)
class IssueComment:
    """Minimal representation of a GitHub issue comment."""

    id: int
    body: str
    created_at: Optional[datetime]
    author: str = ""


@dataclass(frozen=True)
class ReleaseContext:
    """Immutable release identity shared across orchestrator, steps, and handles."""

    version: Version
    repo: str
    issue_number: int
    issue_title: str
    issue_url: str

    def format(self, template: str) -> str:
        return template.format(
            version=self.version.raw,
            kueue_repo=self.repo,
            issue_number=self.issue_number,
            issue_url=self.issue_url,
        )


class ReleaseAPIHandler(ABC):
    """Abstract handler for all external configurable API calls."""

    repo: str

    @property
    def is_mock_api(self) -> bool:
        return False

    @abstractmethod
    def find_release_issue(self, version: Version) -> tuple[int, str, str]:
        """Locate the open release issue for `version`; return `(number, title, url)`."""

    @abstractmethod
    def get_issue_body(self, issue_number: int) -> str:
        """Fetch the release issue body."""

    @abstractmethod
    def list_issue_comments(self, issue_number: int) -> list[IssueComment]:
        """Return all comments on `issue_number` in chronological order."""

    @abstractmethod
    def post_comment(self, issue_number: int, body: str) -> Optional[IssueComment]:
        """Post a comment on `issue_number` and return the created comment if available."""

    @abstractmethod
    def list_active_workflow_runs(self, issue_title: str) -> list[str]:
        """Return IDs of active (non-completed) release-utils.yml runs matching `issue_title`."""

    @abstractmethod
    def get_pr_state(self, pr: PullRequestRef) -> tuple[str, str]:
        """Return `(state, url)` where `state` is `'OPEN'`, `'MERGED'`, or `'CLOSED'`."""

    @abstractmethod
    def list_published_release_tags(self) -> list[str]:
        """Return tag names of published (non-draft, non-prerelease) releases."""

    @abstractmethod
    def close_issue(self, issue_number: int) -> None:
        """Close the release tracking issue."""

    @abstractmethod
    def current_user(self) -> str:
        """Resolve the authenticated GitHub login."""


class GitHubClient(ReleaseAPIHandler):
    """Minimal GitHub REST API v3 client supporting configurable --api-url."""

    def __init__(
        self,
        repo: str = DEFAULT_REPO,
        api_url: str = DEFAULT_API_URL,
        user: str = "",
        token: Optional[str] = None,
        timeout: int = 30,
        retry_attempts: int = DEFAULT_RETRY_ATTEMPTS,
        sleep_fn: Callable[[float], None] = time.sleep,
    ) -> None:
        if not is_valid_repo_slug(repo):
            raise ValueError(f"Invalid repository {repo!r}. Expected OWNER/REPO.")
        self.repo = repo
        self.api_url = normalize_api_url(api_url)
        self.user = user.strip()
        if token is not None:
            if self.is_mock_api:
                if token != "":
                    raise ValueError(
                        "Refusing to configure an authentication token for a non-default --api-url."
                    )
                self.token: Optional[str] = None
            else:
                self.token = token
        else:
            self.token = self._resolve_token(self.api_url, self.user)
        self.timeout = timeout
        self.retry_attempts = retry_attempts
        self.sleep_fn = sleep_fn

    @property
    def is_mock_api(self) -> bool:
        return self.api_url != DEFAULT_API_URL

    @staticmethod
    def _resolve_token(api_url: str, user: str = "") -> Optional[str]:
        # Never forward live GitHub credentials to a non-default (mock) API endpoint.
        if normalize_api_url(api_url) != DEFAULT_API_URL:
            return None
        for env_var in ("GH_TOKEN", "GITHUB_TOKEN"):
            val = os.environ.get(env_var)
            if val:
                return val.strip()
        cmd = ["gh", "auth", "token"]
        if user:
            cmd.extend(["--user", user])
        try:
            proc = subprocess.run(
                cmd,
                capture_output=True,
                text=True,
                check=False,
                timeout=10,
            )
            if proc.returncode == 0 and proc.stdout.strip():
                return proc.stdout.strip()
        except (OSError, subprocess.TimeoutExpired):
            pass
        if user:
            raise RuntimeError(
                f"Unable to obtain GitHub token for user {user!r}. "
                f"Run `gh auth login` as {user!r} or set GH_TOKEN / GITHUB_TOKEN."
            )
        raise RuntimeError(
            "Unable to obtain GitHub token. Run `gh auth login` or set GH_TOKEN / GITHUB_TOKEN."
        )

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
            parsed = float(retry_after)
        except ValueError:
            return delay
        if not math.isfinite(parsed):
            return delay
        return min(MAX_RETRY_AFTER_SECONDS, max(0.0, parsed))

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
        parsed_url = urllib.parse.urlparse(url)
        if self.token:
            effective_port = parsed_url.port or _default_port(parsed_url.scheme)
            if (parsed_url.scheme, parsed_url.hostname, effective_port) != _AUTH_ALLOWED_ORIGIN:
                raise ValueError(
                    f"Refusing to send Authorization header to unauthorized endpoint {url!r}."
                )
            headers["Authorization"] = f"Bearer {self.token}"
        data = None
        if payload is not None:
            data = json.dumps(payload).encode("utf-8")
            headers["Content-Type"] = "application/json"

        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        handlers: list[urllib.request.BaseHandler] = [_NoRedirectHandler()]
        if parsed_url.hostname in ("127.0.0.1", "localhost", "::1"):
            handlers.insert(0, urllib.request.ProxyHandler({}))
        opener = urllib.request.build_opener(*handlers)
        max_retries = max(0, self.retry_attempts) if method == "GET" else 0
        for attempt in range(max_retries + 1):
            try:
                with opener.open(req, timeout=self.timeout) as resp:
                    raw = resp.read().decode("utf-8")
                    return json.loads(raw) if raw.strip() else None
            except urllib.error.HTTPError as err:
                raw_err = err.read(MAX_ERROR_BODY_BYTES) if err.fp is not None else b""
                detail = raw_err.decode("utf-8", errors="replace").strip()
                if not detail and err.reason:
                    detail = str(err.reason)
                if self.token:
                    detail = detail.replace(self.token, "[REDACTED]")
                if len(detail) > MAX_ERROR_DETAIL_CHARS:
                    detail = f"{detail[:MAX_ERROR_DETAIL_CHARS]}..."
                if attempt < max_retries and err.code in RETRY_ON_GET_RESPONSE:
                    self.sleep_fn(self._retry_delay(attempt, err.headers))
                    continue
                raise RuntimeError(f"GitHub API {method} {url} failed (HTTP {err.code}): {detail}") from err
            except (
                urllib.error.URLError,
                TimeoutError,
                http.client.HTTPException,
                ConnectionError,
            ) as err:
                if attempt < max_retries:
                    self.sleep_fn(float(2**attempt))
                    continue
                reason = err.reason if isinstance(err, urllib.error.URLError) else err
                raise RuntimeError(f"GitHub API {method} {url} connection error: {reason}") from err

    def _get_paginated(
        self,
        path: str,
        *,
        resource_label: str,
        query: Optional[dict[str, str]] = None,
        omit_first_page: bool = False,
    ) -> list[dict[str, Any]]:
        results: list[dict[str, Any]] = []
        base_query = dict(query or {})
        base_query["per_page"] = str(DEFAULT_PAGE_SIZE)
        for page in range(1, MAX_PAGINATION_PAGES + 1):
            page_query = dict(base_query)
            if page > 1 or not omit_first_page:
                page_query["page"] = str(page)
            page_items = self._request("GET", self._url(path, query=page_query)) or []
            results.extend(page_items)
            if len(page_items) < DEFAULT_PAGE_SIZE:
                return results
        raise RuntimeError(
            f"{resource_label} exceeded maximum pagination limit ({MAX_PAGINATION_PAGES} pages)."
        )

    def find_release_issue(self, version: Version) -> tuple[int, str, str]:
        issues = self._get_paginated(
            f"/repos/{self.repo}/issues",
            query={"state": "open", "labels": "area/release"},
            resource_label=f"Open release issues in {self.repo}",
            omit_first_page=True,
        )
        # Match release-utils.yml's exact title rule (single space, no leading/trailing whitespace).
        exact = re.compile(rf"(?:📦 )?Release {re.escape(version.raw)}")
        loose = re.compile(rf"(?:📦\s+)?Release\s+{re.escape(version.raw)}")
        open_issues = [issue for issue in issues if "pull_request" not in issue]
        matches = [issue for issue in open_issues if exact.fullmatch(issue.get("title", ""))]
        if not matches:
            near = [issue for issue in open_issues if loose.fullmatch(issue.get("title", "").strip())]
            if near:
                bad = near[0]
                raise RuntimeError(
                    f"Release issue #{bad['number']} has title {bad.get('title', '')!r}, which does not "
                    f"match the ChatOps workflow title format ('Release {version.raw}' or "
                    f"'📦 Release {version.raw}'). Rename the issue title and re-run."
                )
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
        items = self._get_paginated(
            f"/repos/{self.repo}/issues/{issue_number}/comments",
            resource_label=f"Issue #{issue_number} comments",
        )
        return [
            IssueComment(
                id=int(item.get("id", 0)),
                body=str(item.get("body") or ""),
                created_at=parse_utc_timestamp(item.get("created_at")),
                author=str((item.get("user") or {}).get("login") or ""),
            )
            for item in items
        ]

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

    def list_active_workflow_runs(self, issue_title: str) -> list[str]:
        data = self._request(
            "GET",
            self._url(
                f"/repos/{self.repo}/actions/workflows/{RELEASE_WORKFLOW_FILE}/runs",
                query={"per_page": str(DEFAULT_PAGE_SIZE)},
            ),
        ) or {}
        active_ids: list[str] = []
        for run in data.get("workflow_runs") or []:
            if (
                run.get("display_title") == issue_title
                and run.get("status") != "completed"
                and run.get("id") is not None
            ):
                active_ids.append(str(run["id"]))
        return active_ids

    def get_pr_state(self, pr: PullRequestRef) -> tuple[str, str]:
        data = self._request("GET", self._url(f"/repos/{pr.repo}/pulls/{pr.number}"))
        state = "MERGED" if data.get("merged") else str(data.get("state", "")).upper()
        return state, data.get("html_url") or data.get("url") or pr.display

    def list_published_release_tags(self) -> list[str]:
        releases = self._request(
            "GET",
            self._url(f"/repos/{self.repo}/releases", query={"per_page": str(DEFAULT_PAGE_SIZE)}),
        ) or []
        return [
            r["tag_name"]
            for r in releases
            if not r.get("draft") and not r.get("prerelease") and r.get("tag_name")
        ]

    def close_issue(self, issue_number: int) -> None:
        self._request(
            "PATCH",
            self._url(f"/repos/{self.repo}/issues/{issue_number}"),
            payload={"state": "closed"},
        )

    def current_user(self) -> str:
        try:
            data = self._request("GET", self._url("/user"))
        except RuntimeError as err:
            raise RuntimeError(
                f"Unable to identify authenticated GitHub user via GET /user ({err}). "
                "Check your GitHub authentication."
            ) from err
        login = str((data or {}).get("login", "")).strip()
        if not login:
            raise RuntimeError(
                "Unable to identify authenticated GitHub user: GET /user returned no 'login'."
            )
        return login
