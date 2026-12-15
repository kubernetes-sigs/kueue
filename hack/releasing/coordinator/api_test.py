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

"""Unit tests for api.py."""

from __future__ import annotations

from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import sys
import threading
import unittest
from unittest import mock
import urllib.error
import urllib.parse

_COORDINATOR_DIR = str(Path(__file__).resolve().parent)
if _COORDINATOR_DIR not in sys.path:
    sys.path.insert(0, _COORDINATOR_DIR)

import api


class ApiTests(unittest.TestCase):
    def test_parse_version(self) -> None:
        v = api.parse_version("v0.20.8")
        self.assertEqual((v.major, v.minor, v.patch), (0, 20, 8))
        self.assertTrue(v.is_patch)
        self.assertFalse(v.is_major_or_minor)

        v0 = api.parse_version("v0.21.0")
        self.assertTrue(v0.is_major_or_minor)
        self.assertFalse(v0.is_patch)

        with self.assertRaises(ValueError):
            api.parse_version("0.20.8")

    def test_parse_pr_ref_text_and_utc_timestamp(self) -> None:
        self.assertEqual(
            api.parse_pr_ref_text("https://github.com/kubernetes/k8s.io/pull/7900", "kubernetes-sigs/kueue"),
            api.PullRequestRef("kubernetes/k8s.io", 7900),
        )
        self.assertEqual(
            api.parse_pr_ref_text("kubernetes/test-infra#30222", "kubernetes-sigs/kueue"),
            api.PullRequestRef("kubernetes/test-infra", 30222),
        )
        self.assertEqual(
            api.parse_pr_ref_text("#1234", "kubernetes-sigs/kueue"),
            api.PullRequestRef("kubernetes-sigs/kueue", 1234),
        )
        self.assertEqual(
            api.parse_pr_ref_text("456", "kubernetes-sigs/kueue"),
            api.PullRequestRef("kubernetes-sigs/kueue", 456),
        )
        self.assertIsNone(api.parse_pr_ref_text("not-a-pr", "kubernetes-sigs/kueue"))

        expected_dt = datetime(2026, 11, 23, 10, 0, 5, tzinfo=timezone.utc)
        self.assertEqual(api.parse_utc_timestamp("2026-11-23T10:00:05Z"), expected_dt)
        self.assertEqual(api.parse_utc_timestamp("2026-11-23 10:00:05 UTC"), expected_dt)
        self.assertIsNone(api.parse_utc_timestamp("invalid"))

    def test_release_context_format(self) -> None:
        ctx = api.ReleaseContext(
            version=api.parse_version("v0.20.8"),
            repo="kubernetes-sigs/kueue",
            issue_number=19142,
            issue_title="📦 Release v0.20.8",
            issue_url="https://github.com/kubernetes-sigs/kueue/issues/19142",
        )
        self.assertEqual(
            ctx.format("{version} on {kueue_repo} #{issue_number} ({issue_url})"),
            "v0.20.8 on kubernetes-sigs/kueue #19142 (https://github.com/kubernetes-sigs/kueue/issues/19142)",
        )

    def test_mock_api_url_does_not_inherit_env_token(self) -> None:
        with mock.patch.dict(os.environ, {"GITHUB_TOKEN": "ghp_live_secret", "GH_TOKEN": "ghp_other"}, clear=True):
            mock_client = api.GitHubClient(repo="kubernetes-sigs/kueue", api_url="http://127.0.0.1:8787")
            self.assertIsNone(mock_client.token)
            self.assertTrue(mock_client.is_mock_api)
            explicit_client = api.GitHubClient(
                repo="kubernetes-sigs/kueue", api_url="http://127.0.0.1:8787", token="test-tok"
            )
            self.assertEqual(explicit_client.token, "test-tok")

        # Default API passes --user to `gh auth token` when resolving token for a configured user.
        with (
            mock.patch.dict(os.environ, {}, clear=True),
            mock.patch(
                "api.subprocess.run",
                return_value=mock.Mock(returncode=0, stdout="gho_user_token\n"),
            ) as run_mock,
        ):
            client = api.GitHubClient(repo="kubernetes-sigs/kueue", user="tenzen-y")
            self.assertEqual(client.token, "gho_user_token")
            self.assertEqual(run_mock.call_args[0][0], ["gh", "auth", "token", "--user", "tenzen-y"])

    def test_github_client_rest_api_exact_title_comments_and_active_runs(self) -> None:
        issue_list_payload: list[dict[str, object]] = [
            {"number": 42, "title": "📦 Release v0.20.8", "html_url": "https://example.test/issues/42"}
        ]

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self) -> None:
                if self.path.startswith("/repos/o/r/issues?"):
                    self._send_json(issue_list_payload)
                elif self.path == "/repos/o/r/issues/42":
                    self._send_json({"body": "hello body"})
                elif self.path.startswith("/repos/o/r/issues/42/comments"):
                    self._send_json(
                        [
                            {
                                "id": 101,
                                "body": "/tag-release",
                                "created_at": "2026-11-23T10:00:05Z",
                                "user": {"login": "releaser"},
                            }
                        ]
                    )
                elif self.path.startswith("/repos/o/r/actions/workflows/release-utils.yml/runs"):
                    self._send_json(
                        {
                            "workflow_runs": [
                                {"id": 7001, "display_title": "📦 Release v0.20.8", "status": "in_progress"},
                                {"id": 7002, "display_title": "Other PR", "status": "in_progress"},
                                {"id": 7003, "display_title": "📦 Release v0.20.8", "status": "waiting"},
                                {"id": 7004, "display_title": "📦 Release v0.20.8", "status": "completed"},
                            ]
                        }
                    )
                elif self.path == "/repos/o/r/pulls/7":
                    self._send_json({"state": "closed", "merged": True, "html_url": "https://example.test/pull/7"})
                elif self.path.startswith("/repos/o/r/releases"):
                    self._send_json([{"tag_name": "v0.20.8", "draft": False, "prerelease": False}])
                elif self.path == "/user":
                    self._send_json({"login": "octocat"})
                else:
                    self.send_response(404)
                    self.end_headers()

            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0"))
                payload = json.loads(self.rfile.read(length).decode("utf-8"))
                self._send_json(
                    {
                        "id": 102,
                        "body": payload["body"],
                        "created_at": "2026-11-23T10:00:10Z",
                        "user": {"login": "octocat"},
                    }
                )

            def do_PATCH(self) -> None:
                length = int(self.headers.get("Content-Length", "0"))
                self.rfile.read(length)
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

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            client = api.GitHubClient(repo="o/r", api_url=f"http://127.0.0.1:{server.server_port}")
            num, title, url = client.find_release_issue(api.parse_version("v0.20.8"))
            self.assertEqual((num, title, url), (42, "📦 Release v0.20.8", "https://example.test/issues/42"))
            self.assertEqual(client.get_issue_body(42), "hello body")
            comments = client.list_issue_comments(42)
            self.assertEqual(len(comments), 1)
            self.assertEqual(comments[0].id, 101)
            posted = client.post_comment(42, "/tag-release")
            assert posted is not None
            self.assertEqual(posted.id, 102)
            self.assertEqual(client.list_active_workflow_runs("📦 Release v0.20.8"), ["7001", "7003"])
            self.assertEqual(client.get_pr_state(api.PullRequestRef("o/r", 7))[0], "MERGED")
            self.assertEqual(client.list_published_release_tags(), ["v0.20.8"])
            client.close_issue(42)
            with mock.patch.dict(os.environ, {}, clear=True):
                self.assertEqual(client.current_user(), "octocat")

            # Exact ChatOps title rule rejects double space.
            issue_list_payload[:] = [
                {"number": 43, "title": "Release  v0.20.8", "html_url": "https://example.test/issues/43"}
            ]
            with self.assertRaisesRegex(RuntimeError, "does not match the ChatOps workflow title format"):
                client.find_release_issue(api.parse_version("v0.20.8"))
        finally:
            server.shutdown()
            server.server_close()

    def test_input_validation_and_retry_after_bounds(self) -> None:
        self.assertIsNone(api.parse_pr_ref_text("../..#1", "kubernetes-sigs/kueue"))
        self.assertIsNone(api.parse_pr_ref_text("https://github.com/../repo/pull/1", "kubernetes-sigs/kueue"))
        self.assertIsNone(api.parse_pr_ref_text("123", "../bad"))

        with self.assertRaisesRegex(ValueError, "Invalid repository"):
            api.GitHubClient(repo="../bad", api_url="http://127.0.0.1:8787")
        with self.assertRaisesRegex(ValueError, "Invalid API URL"):
            api.GitHubClient(repo="o/r", api_url="file:///etc/passwd")
        with self.assertRaisesRegex(ValueError, "Invalid API URL"):
            api.GitHubClient(repo="o/r", api_url="http://")

        self.assertEqual(api.GitHubClient._retry_delay(0, {"Retry-After": "99999"}), api.MAX_RETRY_AFTER_SECONDS)
        self.assertEqual(api.GitHubClient._retry_delay(1, {"Retry-After": "inf"}), 2.0)
        self.assertEqual(api.GitHubClient._retry_delay(1, {"Retry-After": "nan"}), 2.0)
        self.assertEqual(api.GitHubClient._retry_delay(0, {"Retry-After": "5"}), 5.0)
        self.assertEqual(api.GitHubClient._retry_delay(0, {"Retry-After": "-5"}), 0.0)
        self.assertEqual(
            api.GitHubClient._retry_delay(2, {"Retry-After": "Wed, 21 Oct 2026 07:28:00 GMT"}),
            4.0,
        )

    def test_get_retries_transient_http_and_disconnect_but_not_post_or_404(self) -> None:
        attempts = {"releases": 0, "disconnect": 0, "post": 0, "not_found": 0}

        class FlakyHandler(BaseHTTPRequestHandler):
            def do_GET(self) -> None:
                if self.path.startswith("/repos/o/r/releases"):
                    attempts["releases"] += 1
                    if attempts["releases"] == 1:
                        self.send_response(503)
                        self.send_header("Retry-After", "0")
                        self.end_headers()
                        return
                    raw = json.dumps([{"tag_name": "v0.20.8", "draft": False, "prerelease": False}]).encode()
                    self.send_response(200)
                    self.send_header("Content-Length", str(len(raw)))
                    self.end_headers()
                    self.wfile.write(raw)
                elif self.path == "/repos/o/r/issues/1":
                    attempts["disconnect"] += 1
                    if attempts["disconnect"] == 1:
                        self.connection.close()
                        return
                    raw = json.dumps({"body": "recovered"}).encode()
                    self.send_response(200)
                    self.send_header("Content-Length", str(len(raw)))
                    self.end_headers()
                    self.wfile.write(raw)
                elif self.path == "/repos/o/r/pulls/404":
                    attempts["not_found"] += 1
                    self.send_response(404)
                    self.end_headers()
                else:
                    self.send_response(404)
                    self.end_headers()

            def do_POST(self) -> None:
                attempts["post"] += 1
                self.send_response(503)
                self.end_headers()

            def log_message(self, format: str, *args: object) -> None:
                return

        server = ThreadingHTTPServer(("127.0.0.1", 0), FlakyHandler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            sleeps: list[float] = []
            client = api.GitHubClient(
                repo="o/r",
                api_url=f"http://127.0.0.1:{server.server_port}",
                retry_attempts=2,
                sleep_fn=sleeps.append,
            )
            self.assertEqual(client.list_published_release_tags(), ["v0.20.8"])
            self.assertEqual(attempts["releases"], 2)

            self.assertEqual(client.get_issue_body(1), "recovered")
            self.assertEqual(attempts["disconnect"], 2)
            self.assertEqual(sleeps, [0.0, 1.0])

            with self.assertRaisesRegex(RuntimeError, "HTTP 404"):
                client.get_pr_state(api.PullRequestRef("o/r", 404))
            self.assertEqual(attempts["not_found"], 1)

            with self.assertRaisesRegex(RuntimeError, "HTTP 503"):
                client.post_comment(1, "/tag-release")
            self.assertEqual(attempts["post"], 1)
        finally:
            server.shutdown()
            server.server_close()

    def test_list_issue_comments_pagination_over_and_exact_100(self) -> None:
        pages_seen: list[tuple[str, str]] = []
        mode = {"kind": "105"}

        def _make_item(idx: int) -> dict[str, object]:
            return {
                "id": idx,
                "body": f"comment {idx}",
                "created_at": "2026-11-23T10:00:05Z",
                "user": {"login": "releaser"},
            }

        class PagedHandler(BaseHTTPRequestHandler):
            def do_GET(self) -> None:
                parsed = urllib.parse.urlparse(self.path)
                qs = urllib.parse.parse_qs(parsed.query)
                page = int(qs.get("page", ["1"])[0])
                pages_seen.append((mode["kind"], str(page)))
                if mode["kind"] == "105":
                    items = [_make_item(i) for i in range(1, 101)] if page == 1 else [_make_item(i) for i in range(101, 106)]
                else:
                    items = [_make_item(i) for i in range(1, 101)] if page == 1 else []
                raw = json.dumps(items).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def log_message(self, format: str, *args: object) -> None:
                return

        server = ThreadingHTTPServer(("127.0.0.1", 0), PagedHandler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            client = api.GitHubClient(repo="o/r", api_url=f"http://127.0.0.1:{server.server_port}")
            comments_105 = client.list_issue_comments(42)
            self.assertEqual(len(comments_105), 105)
            self.assertEqual([comments_105[0].id, comments_105[-1].id], [1, 105])

            mode["kind"] = "100"
            comments_100 = client.list_issue_comments(42)
            self.assertEqual(len(comments_100), 100)
            self.assertEqual(pages_seen, [("105", "1"), ("105", "2"), ("100", "1"), ("100", "2")])
        finally:
            server.shutdown()
            server.server_close()

    def test_retry_exhaustion_codes_patch_no_retry_and_invalid_json(self) -> None:
        counts: dict[str, int] = {}

        class MatrixHandler(BaseHTTPRequestHandler):
            def do_GET(self) -> None:
                counts[self.path] = counts.get(self.path, 0) + 1
                if self.path.startswith("/repos/o/r/issues/"):
                    code_str = self.path.rsplit("/", 1)[-1]
                    if code_str == "badjson":
                        raw = b"<html>not json</html>"
                        self.send_response(200)
                        self.send_header("Content-Length", str(len(raw)))
                        self.end_headers()
                        self.wfile.write(raw)
                        return
                    code = int(code_str)
                    if code in (429, 500, 502, 504) and counts[self.path] == 2:
                        raw = json.dumps({"body": f"ok-{code}"}).encode("utf-8")
                        self.send_response(200)
                        self.send_header("Content-Length", str(len(raw)))
                        self.end_headers()
                        self.wfile.write(raw)
                        return
                    self.send_response(code)
                    self.end_headers()
                    return
                self.send_response(404)
                self.end_headers()

            def do_PATCH(self) -> None:
                length = int(self.headers.get("Content-Length", "0"))
                self.rfile.read(length)
                counts["PATCH"] = counts.get("PATCH", 0) + 1
                self.send_response(503)
                self.end_headers()

            def log_message(self, format: str, *args: object) -> None:
                return

        server = ThreadingHTTPServer(("127.0.0.1", 0), MatrixHandler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            sleeps: list[float] = []
            client = api.GitHubClient(
                repo="o/r",
                api_url=f"http://127.0.0.1:{server.server_port}",
                retry_attempts=2,
                sleep_fn=sleeps.append,
            )
            # Retryable status codes recover on retry.
            for code in (429, 500, 502, 504):
                with self.subTest(retry_code=code):
                    self.assertEqual(client.get_issue_body(code), f"ok-{code}")
                    self.assertEqual(counts[f"/repos/o/r/issues/{code}"], 2)

            # Retry exhaustion raises after retry_attempts + 1 tries with exponential backoff.
            sleeps.clear()
            with self.assertRaisesRegex(RuntimeError, "HTTP 503"):
                client.get_issue_body(503)
            self.assertEqual(counts["/repos/o/r/issues/503"], 3)
            self.assertEqual(sleeps, [1.0, 2.0])

            # retry_attempts=0 fails on the first attempt without sleeping.
            sleeps.clear()
            zero_retry = api.GitHubClient(
                repo="o/r",
                api_url=f"http://127.0.0.1:{server.server_port}",
                retry_attempts=0,
                sleep_fn=sleeps.append,
            )
            counts.pop("/repos/o/r/issues/503", None)
            with self.assertRaisesRegex(RuntimeError, "HTTP 503"):
                zero_retry.get_issue_body(503)
            self.assertEqual(counts["/repos/o/r/issues/503"], 1)
            self.assertEqual(sleeps, [])

            # Non-retryable GET status codes never retry.
            for code in (401, 403, 422):
                with self.subTest(no_retry_code=code):
                    with self.assertRaisesRegex(RuntimeError, f"HTTP {code}"):
                        client.get_issue_body(code)
                    self.assertEqual(counts[f"/repos/o/r/issues/{code}"], 1)

            # PATCH never retries even on 503.
            with self.assertRaisesRegex(RuntimeError, "HTTP 503"):
                client.close_issue(42)
            self.assertEqual(counts["PATCH"], 1)

            # Non-JSON 200 body surfaces JSONDecodeError.
            with self.assertRaises(json.JSONDecodeError):
                client._request("GET", client._url("/repos/o/r/issues/badjson"))
        finally:
            server.shutdown()
            server.server_close()

    def test_get_retries_urlerror_and_timeout_until_exhaustion(self) -> None:
        for exc_factory in (lambda: urllib.error.URLError("dns failed"), lambda: TimeoutError("timed out")):
            with self.subTest(exc=type(exc_factory()).__name__):
                sleeps: list[float] = []
                client = api.GitHubClient(
                    repo="o/r",
                    api_url="http://127.0.0.1:9",
                    retry_attempts=2,
                    sleep_fn=sleeps.append,
                )
                fake_opener = mock.MagicMock()
                fake_opener.open.side_effect = [exc_factory(), exc_factory(), exc_factory()]
                with mock.patch("urllib.request.build_opener", return_value=fake_opener):
                    with self.assertRaisesRegex(RuntimeError, "connection error"):
                        client.get_issue_body(1)
                self.assertEqual(fake_opener.open.call_count, 3)
                self.assertEqual(sleeps, [1.0, 2.0])

    def test_find_release_issue_pr_states_releases_auth_and_wire_headers(self) -> None:
        state: dict[str, object] = {
            "issues": [],
            "user_status": 200,
            "user_body": {"login": "octocat"},
            "user_calls": 0,
            "seen_auth_headers": [],
        }

        class DetailHandler(BaseHTTPRequestHandler):
            def do_GET(self) -> None:
                state["seen_auth_headers"].append(self.headers.get("Authorization"))  # type: ignore[union-attr]
                if self.path.startswith("/repos/o/r/issues?"):
                    self._send_json(state["issues"])
                elif self.path == "/repos/o/r/pulls/1":
                    self._send_json({"state": "open", "merged": False, "html_url": "https://example.test/pull/1"})
                elif self.path == "/repos/o/r/pulls/2":
                    self._send_json({"state": "closed", "merged": False, "html_url": "https://example.test/pull/2"})
                elif self.path.startswith("/repos/o/r/releases"):
                    self._send_json(
                        [
                            {"tag_name": "v0.21.0", "draft": True, "prerelease": False},
                            {"tag_name": "v0.21.0-rc.0", "draft": False, "prerelease": True},
                            {"tag_name": "", "draft": False, "prerelease": False},
                            {"tag_name": "v0.20.8", "draft": False, "prerelease": False},
                        ]
                    )
                elif self.path == "/user":
                    state["user_calls"] = int(state["user_calls"]) + 1  # type: ignore[arg-type]
                    status = int(state["user_status"])  # type: ignore[arg-type]
                    if status != 200:
                        self.send_response(status)
                        self.end_headers()
                        return
                    self._send_json(state["user_body"])
                else:
                    self.send_response(404)
                    self.end_headers()

            def _send_json(self, obj: object) -> None:
                raw = json.dumps(obj).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def log_message(self, format: str, *args: object) -> None:
                return

        server = ThreadingHTTPServer(("127.0.0.1", 0), DetailHandler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            with mock.patch.dict(os.environ, {"GH_TOKEN": "secret-live", "GITHUB_TOKEN": "secret-live2"}, clear=True):
                client = api.GitHubClient(repo="o/r", api_url=f"http://127.0.0.1:{server.server_port}")

                # Filter out pull_request items and match emoji-free exact title.
                state["issues"] = [
                    {"number": 10, "title": "Release v0.20.8", "pull_request": {"url": "x"}},
                    {"number": 11, "title": "Release v0.20.8", "html_url": "https://example.test/issues/11"},
                ]
                self.assertEqual(
                    client.find_release_issue(api.parse_version("v0.20.8")),
                    (11, "Release v0.20.8", "https://example.test/issues/11"),
                )

                # Missing issue.
                state["issues"] = []
                with self.assertRaisesRegex(RuntimeError, "No open release issue found"):
                    client.find_release_issue(api.parse_version("v0.20.8"))

                # Surrounding whitespace triggers near-match diagnostic.
                state["issues"] = [{"number": 12, "title": "  Release v0.20.8  "}]
                with self.assertRaisesRegex(RuntimeError, "does not match the ChatOps workflow title format"):
                    client.find_release_issue(api.parse_version("v0.20.8"))

                # Multiple exact matches fail cleanly.
                state["issues"] = [
                    {"number": 13, "title": "Release v0.20.8"},
                    {"number": 14, "title": "📦 Release v0.20.8"},
                ]
                with self.assertRaisesRegex(RuntimeError, "Multiple open release issues match"):
                    client.find_release_issue(api.parse_version("v0.20.8"))

                # OPEN and CLOSED PR states.
                self.assertEqual(client.get_pr_state(api.PullRequestRef("o/r", 1))[0], "OPEN")
                self.assertEqual(client.get_pr_state(api.PullRequestRef("o/r", 2))[0], "CLOSED")

                # Draft, prerelease, and empty tag_name are excluded.
                self.assertEqual(client.list_published_release_tags(), ["v0.20.8"])

                # No Authorization header was ever sent to the mock API despite env tokens.
                self.assertTrue(all(h is None for h in state["seen_auth_headers"]))  # type: ignore[arg-type]

            # current_user() always resolves from GET /user (even if GITHUB_USER is set in env).
            with mock.patch.dict(os.environ, {"GITHUB_USER": "env-releaser"}, clear=True):
                self.assertEqual(client.current_user(), "octocat")
            self.assertEqual(state["user_calls"], 1)

            # GET /user error and empty login raise clear guidance.
            with mock.patch.dict(os.environ, {}, clear=True):
                state["user_status"] = 401
                with self.assertRaisesRegex(RuntimeError, "Check your GitHub authentication"):
                    client.current_user()
                state["user_status"] = 200
                state["user_body"] = {"login": ""}
                with self.assertRaisesRegex(RuntimeError, "returned no 'login'"):
                    client.current_user()
        finally:
            server.shutdown()
            server.server_close()


if __name__ == "__main__":
    unittest.main()
