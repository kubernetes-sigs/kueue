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

            with self.assertRaisesRegex(RuntimeError, "HTTP 404"):
                client.get_pr_state(api.PullRequestRef("o/r", 404))
            self.assertEqual(attempts["not_found"], 1)

            with self.assertRaisesRegex(RuntimeError, "HTTP 503"):
                client.post_comment(1, "/tag-release")
            self.assertEqual(attempts["post"], 1)
        finally:
            server.shutdown()
            server.server_close()


if __name__ == "__main__":
    unittest.main()
