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

import contextlib
import io
import json
import os
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import yaml

import log_to_issue
from select_release_command import COMMANDS

REPO_ROOT = Path(__file__).resolve().parents[2]
TEMPLATE_PATH = REPO_ROOT / ".github" / "ISSUE_TEMPLATE" / "NEW_RELEASE.md"
WORKFLOW_PATH = REPO_ROOT / ".github" / "workflows" / "release-utils.yml"
REPORT_RESULT_PATH = REPO_ROOT / ".github" / "actions" / "report-result" / "action.yml"
# A single environment variable or command-line argument is limited to
# MAX_ARG_STRLEN (128 KiB) on Linux, so a larger issue body must not be passed that way.
LARGE_ISSUE_PADDING = "x" * (200 * 1024)


def checked_lines(body: str) -> list[str]:
    return [line for line in body.splitlines() if "- [x]" in line]


def write_fake_gh_for_parse(directory: Path) -> None:
    cli = directory / "gh"
    cli.write_text(
        '#!/bin/sh\n'
        'if [ "$1" = "api" ]; then\n'
        '  case "$*" in\n'
        '    */comments*) cat "$GH_DIR/comments.json" ;;\n'
        '    *) cat "$GH_DIR/issue.json" ;;\n'
        '  esac\n'
        'elif [ "$1 $2" = "issue edit" ]; then\n'
        '  [ "$GH_FAIL_EDIT" = "1" ] && exit 1\n'
        '  cp "$7" "$GH_DIR/updated.md"\n'
        'else\n'
        '  exit 1\n'
        'fi\n'
    )
    cli.chmod(0o755)


def write_fake_gh_for_report_result(directory: Path) -> None:
    cli = directory / "gh"
    cli.write_text(
        '#!/bin/sh\n'
        'case "$1 $2" in\n'
        '  "issue view") cat "$GH_DIR/issue.md" ;;\n'
        '  "issue edit") cp "$7" "$GH_DIR/updated.md" ;;\n'
        '  "issue comment")\n'
        '    [ "$4" = "--repo" ] && [ "$5" = "$GITHUB_REPOSITORY" ] && [ "$6" = "--body" ] || exit 1\n'
        '    printf "%s" "$7" > "$GH_DIR/comment.md" ;;\n'
        '  *) exit 1 ;;\n'
        'esac\n'
    )
    cli.chmod(0o755)


class WorkflowTest(unittest.TestCase):
    def test_release_pin_command_parsing(self) -> None:
        workflow = yaml.safe_load(WORKFLOW_PATH.read_text())
        parse = next(step for step in workflow["jobs"]["authorize"]["steps"] if step.get("id") == "parse")
        cases = {
            "/pin-release-issue": "pin-release-issue",
            "/unpin-release-issue\r\n": "unpin-release-issue",
            "/pin-release-issue\nThanks": "pin-release-issue",
            "/unpin-release-issue\r\nThanks": "unpin-release-issue",
            "/publish-release\nThanks": "publish-release",
            "/sync-release-notes\n/tag-release": None,
            "please /pin-release-issue": None,
            "/pin-release-issue 123": None,
            "/unpin-release-issue; echo extra": None,
        }
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            write_fake_gh_for_parse(root)
            output = root / "output"
            event = root / "event.json"
            for body, command in cases.items():
                with self.subTest(body=body):
                    output.write_text("")
                    (root / "updated.md").unlink(missing_ok=True)
                    comment = {
                        "id": 101,
                        "body": body,
                        "html_url": "https://example.com/comment",
                        "created_at": "2026-12-01T10:00:00Z",
                        "updated_at": "2026-12-01T10:00:00Z",
                        "user": {"login": "mbobrovskyi", "type": "User"},
                    }
                    (root / "issue.json").write_text(json.dumps({"title": "Release v0.21.0", "body": ""}))
                    (root / "comments.json").write_text(json.dumps([comment]))
                    event.write_text(json.dumps({"comment": comment}))
                    result = subprocess.run(
                        ["bash", "-e", "-c", parse["run"]],
                        cwd=REPO_ROOT,
                        env={**os.environ,
                             "PATH": directory + os.pathsep + str(Path(sys.executable).parent) + os.pathsep + os.environ["PATH"],
                             "GH_DIR": directory, "ISSUE_NUMBER": "42",
                             "TARGET_REPO": "kubernetes-sigs/kueue",
                             "GITHUB_EVENT_PATH": str(event), "GITHUB_OUTPUT": str(output)},
                        text=True, capture_output=True,
                    )
                    lines = output.read_text().splitlines()
                    if command is None:
                        self.assertEqual(1, result.returncode, result.stderr)
                        self.assertFalse(any(line.startswith("command=") for line in lines))
                    else:
                        self.assertEqual(0, result.returncode, result.stderr)
                        self.assertIn(f"command={command}", lines)
                        self.assertIn("<!-- processed:101 -->", (root / "updated.md").read_text())

    def test_parse_reads_large_issue_body_from_api(self) -> None:
        workflow = yaml.safe_load(WORKFLOW_PATH.read_text())
        parse = next(step for step in workflow["jobs"]["authorize"]["steps"] if step.get("id") == "parse")
        self.assertNotIn("ISSUE_BODY", parse["env"])
        current_body = (
            "<!-- release-changelog-start -->\n```markdown\n- New release note\n```\n"
            "<!-- release-changelog-end -->\n" + LARGE_ISSUE_PADDING
        )
        stale_event_body = (
            "<!-- release-changelog-start -->\n```markdown\n- Stale note\n```\n"
            "<!-- release-changelog-end -->\n"
        )
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            write_fake_gh_for_parse(root)
            output = root / "output"
            event = root / "event.json"
            comment = {
                "id": 202,
                "body": "/publish-release",
                "html_url": "https://example.com/comment",
                "created_at": "2026-12-01T10:00:00Z",
                "updated_at": "2026-12-01T10:00:00Z",
                "user": {"login": "mbobrovskyi", "type": "User"},
            }
            (root / "issue.json").write_text(json.dumps({"title": "Release v0.21.0", "body": current_body}))
            (root / "comments.json").write_text(json.dumps([comment]))
            event.write_text(json.dumps({"issue": {"body": stale_event_body}, "comment": comment}))
            result = subprocess.run(
                ["bash", "-e", "-o", "pipefail", "-c", parse["run"]],
                cwd=REPO_ROOT,
                env={**os.environ,
                     "PATH": directory + os.pathsep + str(Path(sys.executable).parent) + os.pathsep + os.environ["PATH"],
                     "GH_DIR": directory, "ISSUE_NUMBER": "42",
                     "TARGET_REPO": "kubernetes-sigs/kueue",
                     "GITHUB_EVENT_PATH": str(event), "GITHUB_OUTPUT": str(output)},
                text=True, capture_output=True,
            )
            self.assertEqual(0, result.returncode, result.stderr)
            lines = output.read_text().splitlines()
            self.assertIn("command=publish-release", lines)
            self.assertIn("actor=mbobrovskyi", lines)
            changelog_starts = [index for index, line in enumerate(lines) if line.startswith("changelog<<")]
            self.assertEqual(1, len(changelog_starts))
            self.assertEqual("- New release note", lines[changelog_starts[-1] + 1])

    def test_parse_retains_actor_when_issue_edit_fails(self) -> None:
        workflow = yaml.safe_load(WORKFLOW_PATH.read_text())
        parse = next(step for step in workflow["jobs"]["authorize"]["steps"] if step.get("id") == "parse")
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            write_fake_gh_for_parse(root)
            output = root / "output"
            event = root / "event.json"
            alice_comment = {
                "id": 301,
                "body": "/publish-release",
                "html_url": "https://example.com/comment/301",
                "created_at": "2026-12-01T10:00:00Z",
                "updated_at": "2026-12-01T10:00:00Z",
                "user": {"login": "mbobrovskyi", "type": "User"},
            }
            bob_comment = {
                "id": 302,
                "body": "/update-krew-index",
                "html_url": "https://example.com/comment/302",
                "created_at": "2026-12-01T10:00:01Z",
                "updated_at": "2026-12-01T10:00:01Z",
                "user": {"login": "outsider", "type": "User"},
            }
            (root / "issue.json").write_text(json.dumps({
                "title": "Release v0.21.0",
                "body": "<!-- processed-commands-start -->\n<!-- processed-commands-end -->",
            }))
            (root / "comments.json").write_text(json.dumps([alice_comment, bob_comment]))
            event.write_text(json.dumps({"comment": bob_comment}))
            result = subprocess.run(
                ["bash", "-e", "-o", "pipefail", "-c", parse["run"]],
                cwd=REPO_ROOT,
                env={**os.environ,
                     "PATH": directory + os.pathsep + str(Path(sys.executable).parent) + os.pathsep + os.environ["PATH"],
                     "GH_DIR": directory, "GH_FAIL_EDIT": "1", "ISSUE_NUMBER": "42",
                     "TARGET_REPO": "kubernetes-sigs/kueue",
                     "GITHUB_EVENT_PATH": str(event), "GITHUB_OUTPUT": str(output)},
                text=True, capture_output=True,
            )
            self.assertEqual(1, result.returncode, result.stderr)
            lines = output.read_text().splitlines()
            self.assertIn("actor=mbobrovskyi", lines)
            self.assertFalse(any(line.startswith("command=") for line in lines))
            self.assertTrue(any(line.startswith("error_message=") for line in lines))

    def test_authorize_uses_selected_comment_actor(self) -> None:
        workflow = yaml.safe_load(WORKFLOW_PATH.read_text())
        authorize = workflow["jobs"]["authorize"]
        self.assertEqual("${{ steps.parse.outputs.actor }}", authorize["outputs"]["actor"])
        for job_name, job in workflow["jobs"].items():
            for step in job.get("steps", []):
                if not str(step.get("uses", "")).endswith("report-result"):
                    continue
                with self.subTest(job=job_name, step=step["name"]):
                    self.assertIn("actor", step.get("with", {}))

    def test_report_result_updates_large_issue_body(self) -> None:
        action = yaml.safe_load(REPORT_RESULT_PATH.read_text())
        step = action["runs"]["steps"][0]
        self.assertNotIn("ISSUE_BODY", step["env"])
        script = step["run"].replace("${{ github.workspace }}", str(REPO_ROOT))
        issue_body = TEMPLATE_PATH.read_text() + LARGE_ISSUE_PADDING
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "issue.md").write_text(issue_body)
            write_fake_gh_for_report_result(root)
            test_path = directory + os.pathsep + str(Path(sys.executable).parent) + os.pathsep + os.environ["PATH"]
            result = subprocess.run(
                ["bash", "-e", "-o", "pipefail", "-c", script],
                env={**os.environ, "PATH": test_path,
                     "PYTHONPATH": str(REPO_ROOT / "hack" / "releasing"),
                     "GH_DIR": directory, "ISSUE_NUMBER": "42",
                     "GITHUB_REPOSITORY": "kubernetes-sigs/kueue", "GITHUB_ACTOR": "other-user",
                     "INPUT_ACTOR": "release-manager",
                     "GITHUB_RUN_ID": "1", "INPUT_COMMAND": "publish-release", "INPUT_ALIAS": "",
                     "INPUT_MESSAGE": "✅ Release published.", "INPUT_CLEANUP": "false",
                     "INPUT_KEEP_HISTORY": "true", "INPUT_MARK_DONE": "true",
                     "INPUT_RESULT": "success"},
                text=True, capture_output=True,
            )
            self.assertEqual(0, result.returncode, result.stderr)
            updated = (root / "updated.md").read_text()
            self.assertIn(LARGE_ISSUE_PADDING, updated)
            self.assertIn("Command: /publish-release", updated)
            self.assertIn("Triggered by: @release-manager", updated)
            self.assertEqual(1, len(checked_lines(updated)))

    def test_report_result_comment_marker(self) -> None:
        action = yaml.safe_load(REPORT_RESULT_PATH.read_text())
        script = action["runs"]["steps"][0]["run"].replace("${{ github.workspace }}", str(REPO_ROOT))
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "issue.md").write_text(TEMPLATE_PATH.read_text())
            write_fake_gh_for_report_result(root)
            base_env = {
                **os.environ,
                "PATH": directory + os.pathsep + str(Path(sys.executable).parent) + os.pathsep + os.environ["PATH"],
                "PYTHONPATH": str(REPO_ROOT / "hack" / "releasing"),
                "GH_DIR": directory,
                "ISSUE_NUMBER": "42",
                "GITHUB_REPOSITORY": "kubernetes-sigs/kueue",
                "GITHUB_ACTOR": "release-manager",
                "GITHUB_RUN_ID": "1",
                "INPUT_COMMAND": "publish-release",
                "INPUT_ALIAS": "",
                "INPUT_MESSAGE": "msg",
                "INPUT_CLEANUP": "false",
                "INPUT_KEEP_HISTORY": "true",
                "INPUT_MARK_DONE": "false",
                "INPUT_RESULT": "",
            }
            cases = [
                (
                    "success",
                    {"INPUT_MESSAGE": "✅ Release published.", "INPUT_RESULT": "success"},
                    0,
                    '✅ Release published.\n\n<!-- release-result command="publish-release" result="success" -->',
                ),
                (
                    "fail",
                    {"INPUT_COMMAND": "tag-release", "INPUT_MESSAGE": "❌ Failed.", "INPUT_RESULT": "fail"},
                    0,
                    '❌ Failed.\n\n<!-- release-result command="tag-release" result="fail" -->',
                ),
                (
                    "empty result omits marker",
                    {"INPUT_MESSAGE": "Plain status update.", "INPUT_RESULT": ""},
                    0,
                    "Plain status update.",
                ),
                (
                    "empty command omits marker",
                    {"INPUT_COMMAND": "", "INPUT_ALIAS": "Authorization",
                     "INPUT_MESSAGE": "❌ Invalid command.", "INPUT_RESULT": "fail"},
                    0,
                    "❌ Invalid command.",
                ),
                ("bogus result rejected", {"INPUT_RESULT": "bogus"}, 1, None),
                ("unauthorized result rejected", {"INPUT_RESULT": "unauthorized"}, 1, None),
            ]
            for label, overrides, want_rc, want_comment in cases:
                with self.subTest(case=label):
                    comment_path = root / "comment.md"
                    comment_path.unlink(missing_ok=True)
                    res = subprocess.run(
                        ["bash", "-e", "-o", "pipefail", "-c", script],
                        env={**base_env, **overrides},
                        text=True, capture_output=True,
                    )
                    self.assertEqual(want_rc, res.returncode, res.stderr)
                    if want_comment is None:
                        self.assertIn("result parameter must be one of", res.stderr)
                        self.assertFalse(comment_path.exists())
                    else:
                        self.assertEqual(want_comment, comment_path.read_text())

    def test_wait_for_images_check_provenance_parsing(self) -> None:
        workflow = yaml.safe_load(WORKFLOW_PATH.read_text())
        parse = next(step for step in workflow["jobs"]["authorize"]["steps"] if step.get("id") == "parse")
        cases = {
            "/wait-for-images": ("wait-for-images", "false"),
            "/wait-for-images\nThanks": ("wait-for-images", "false"),
            "/wait-for-images --check-provenance": ("wait-for-images", "true"),
            "/wait-for-images --check-provenance\r\nThanks": ("wait-for-images", "true"),
            # Both forms in one comment are two commands, which are rejected.
            "/wait-for-images\n/wait-for-images --check-provenance": None,
            "/wait-for-images --check-provenance\r\n/wait-for-images": None,
            "/wait-for-images --skip-provenance": None,
            "/wait-for-images --check-provenance 123": None,
            "/wait-for-images --check-provenance; echo extra": None,
            "/wait-for-prod-images --check-provenance": None,
        }
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            write_fake_gh_for_parse(root)
            output = root / "output"
            event = root / "event.json"
            for body, expected in cases.items():
                with self.subTest(body=body):
                    output.write_text("")
                    (root / "updated.md").unlink(missing_ok=True)
                    comment = {
                        "id": 101,
                        "body": body,
                        "html_url": "https://example.com/comment",
                        "created_at": "2026-12-01T10:00:00Z",
                        "updated_at": "2026-12-01T10:00:00Z",
                        "user": {"login": "mbobrovskyi", "type": "User"},
                    }
                    (root / "issue.json").write_text(json.dumps({"title": "Release v0.21.0", "body": ""}))
                    (root / "comments.json").write_text(json.dumps([comment]))
                    event.write_text(json.dumps({"comment": comment}))
                    result = subprocess.run(
                        ["bash", "-e", "-c", parse["run"]],
                        cwd=REPO_ROOT,
                        env={**os.environ,
                             "PATH": directory + os.pathsep + str(Path(sys.executable).parent) + os.pathsep + os.environ["PATH"],
                             "GH_DIR": directory, "ISSUE_NUMBER": "42",
                             "TARGET_REPO": "kubernetes-sigs/kueue",
                             "GITHUB_EVENT_PATH": str(event), "GITHUB_OUTPUT": str(output)},
                        text=True, capture_output=True,
                    )
                    lines = output.read_text().splitlines()
                    if expected is None:
                        self.assertEqual(1, result.returncode, result.stderr)
                        self.assertFalse(any(line.startswith("command=") for line in lines))
                    else:
                        command, check_provenance = expected
                        self.assertEqual(0, result.returncode, result.stderr)
                        self.assertIn(f"command={command}", lines)
                        self.assertIn(f"check_provenance={check_provenance}", lines)

    def test_release_pin_cli_arguments_and_failures(self) -> None:
        workflow = yaml.safe_load(WORKFLOW_PATH.read_text())
        steps = workflow["jobs"]["release-issue-pin"]["steps"]
        update = next(step for step in steps if step["name"] == "Set release issue pin state")
        with tempfile.TemporaryDirectory() as directory:
            cli = Path(directory) / "gh"
            cli.write_text('#!/bin/sh\nprintf "%s\\n" "$@" > "$GH_ARGS_FILE"\nexit "$GH_STATUS"\n')
            cli.chmod(0o755)
            output = Path(directory) / "arguments"
            for command, action in [("pin-release-issue", "pin"), ("unpin-release-issue", "unpin")]:
                for status in (0, 1):
                    with self.subTest(command=command, status=status):
                        result = subprocess.run(
                            ["bash", "-e", "-c", update["run"]],
                            env={**os.environ, "PATH": directory + os.pathsep + os.environ["PATH"],
                                 "COMMAND": command, "ISSUE_NUMBER": "42",
                                 "GITHUB_REPOSITORY": "kubernetes-sigs/kueue",
                                 "GH_ARGS_FILE": str(output), "GH_STATUS": str(status)},
                            text=True, capture_output=True,
                        )
                        self.assertEqual(status, result.returncode, result.stderr)
                        self.assertEqual(
                            ["issue", action, "42", "--repo", "kubernetes-sigs/kueue"],
                            output.read_text().splitlines(),
                        )

    def test_workflow_if_matches_allowed_commands(self) -> None:
        workflow = yaml.safe_load(WORKFLOW_PATH.read_text())
        if_expr = workflow["jobs"]["authorize"]["if"]
        workflow_commands = tuple(
            re.findall(r"contains\(github\.event\.comment\.body,\s*'/([a-z-]+)'\)", if_expr)
        )
        self.assertEqual(workflow_commands, COMMANDS)

    def test_only_success_reports_mark_done(self) -> None:
        jobs = yaml.safe_load(WORKFLOW_PATH.read_text())["jobs"]
        for job_name, job in jobs.items():
            for step in job.get("steps", []):
                if not str(step.get("uses", "")).endswith("report-result"):
                    continue
                with self.subTest(job=job_name, step=step["name"]):
                    mark_done = str(step.get("with", {}).get("mark-done", "false"))
                    can_mark_done = mark_done.lower() == "true" or (mark_done.startswith("${{") and mark_done.endswith("}}"))
                    self.assertEqual(can_mark_done, step["name"] == "Report Success")

    def job_steps(self, job_name: str) -> dict[str, dict]:
        job = yaml.safe_load(WORKFLOW_PATH.read_text())["jobs"][job_name]
        return {step["name"]: step for step in job["steps"]}

    def test_report_parse_failure_passes_command(self) -> None:
        steps = self.job_steps("authorize")
        self.assertEqual(
            steps["Report Parse Failure"]["with"].get("command"),
            "${{ steps.parse.outputs.command }}",
        )
        self.assertEqual(
            steps["Report Parse Failure"]["with"].get("result"),
            "fail",
        )

    def test_report_result_steps_define_result_outcome(self) -> None:
        jobs = yaml.safe_load(WORKFLOW_PATH.read_text())["jobs"]
        for job_name, job in jobs.items():
            for step in job.get("steps", []):
                if not str(step.get("uses", "")).endswith("report-result"):
                    continue
                step_with = step.get("with", {})
                if step_with.get("cleanup") is True or step_with.get("keep-history") is False:
                    continue
                with self.subTest(job=job_name, step=step["name"]):
                    result = str(step_with.get("result", ""))
                    if step["name"] == "Report Success":
                        self.assertEqual(result, "success")
                    else:
                        self.assertEqual(result, "fail")

    def test_create_draft_release_step_ids(self) -> None:
        steps = self.job_steps("create-draft-release")
        self.assertEqual(steps["Generate OpenVEX"].get("id"), "openvex")
        self.assertEqual(steps["Generate SBOM"].get("id"), "sbom")
        self.assertEqual(steps["Report Success"].get("id"), "report-success")

    def test_create_release_candidate_step_ids(self) -> None:
        steps = self.job_steps("create-release-candidate")
        self.assertEqual(steps["Create and Push Tag"].get("id"), "tag")
        self.assertEqual(steps["Create Draft Release"].get("id"), "draft")
        self.assertEqual(steps["Publish Release"].get("id"), "publish")
        self.assertEqual(steps["Report Success"].get("id"), "report-success")

    def test_report_validation_failure_uses_explicit_repo_and_is_untagged(self) -> None:
        step = self.job_steps("authorize")["Report Validation Failure"]
        run_script = str(step.get("run", ""))
        self.assertIn('gh issue comment "$ISSUE_NUMBER" --repo "$GITHUB_REPOSITORY" --body "$BODY"', run_script)
        self.assertNotIn("release-result", run_script)


class MainTest(unittest.TestCase):
    def run_main(self, env: dict[str,str], issue_body: str = TEMPLATE_PATH.read_text()) -> str:
        base_env = {
            "GITHUB_ACTOR": "release-manager",
            "GITHUB_RUN_ID": "1",
            "GITHUB_REPOSITORY": "kubernetes-sigs/kueue",
            "INPUT_ALIAS": "",
            "INPUT_CLEANUP": "false",
            "INPUT_COMMAND": "tag-release",
            "INPUT_MESSAGE": "✅ Release tag created.",
        }
        stdout = io.StringIO()
        with mock.patch.dict(os.environ, {**base_env, **env}, clear=True), \
                mock.patch("sys.stdin", io.StringIO(issue_body)), contextlib.redirect_stdout(stdout):
            log_to_issue.main()
        return stdout.getvalue()

    def test_mark_done(self) -> None:
        test_cases = {
            "mark-done true checks the item": ({"INPUT_MARK_DONE": "true"}, 1),
            "mark-done not set leaves the checklist untouched": ({}, 0),
        }
        for name, (env, want_checked) in test_cases.items():
            with self.subTest(name):
                out = self.run_main(env)
                self.assertEqual(len(checked_lines(out)), want_checked)
                self.assertIn("Command: /tag-release", out)

    def test_input_actor_overrides_github_actor(self) -> None:
        out = self.run_main({"GITHUB_ACTOR": "trigger-user", "INPUT_ACTOR": "comment-author"})
        self.assertIn("Triggered by: @comment-author", out)
        self.assertNotIn("Triggered by: @trigger-user", out)

    def test_latest_entry_is_on_top(self) -> None:
        body = self.run_main({"INPUT_COMMAND": "tag-release"})
        body = self.run_main({"INPUT_COMMAND": "publish-release"}, body)
        self.assertLess(body.index("### Publish release"), body.index("### Tag release"))

        # Re-running a command moves its entry to the top and archives the old one in history.
        body = self.run_main({"INPUT_COMMAND": "tag-release"}, body)
        self.assertLess(body.index("### Tag release"), body.index("### Publish release"))
        self.assertLess(body.index("### Publish release"), body.index("### History"))
        self.assertIn("<summary><b>Tag release history</b></summary>", body)
        self.assertEqual(body.count("### Tag release"), 1)

    def test_history_keeps_only_the_latest_runs(self) -> None:
        body = TEMPLATE_PATH.read_text()
        for run_id in range(1, 7):
            body = self.run_main({"INPUT_COMMAND": "sync-release-notes", "GITHUB_RUN_ID": str(run_id)}, body)
        details, history = body.split("### History")
        self.assertIn("/actions/runs/6\n", details)
        self.assertEqual(3, history.count("Triggered by:"))
        for run_id in (5, 4, 3):
            self.assertIn(f"/actions/runs/{run_id}\n", history)
        for run_id in (1, 2):
            self.assertNotIn(f"/actions/runs/{run_id}\n", body)

    def test_history_keeps_messages_with_horizontal_rules(self) -> None:
        message = "before\n\n---\n\nafter"
        body = self.run_main({"INPUT_COMMAND": "sync-release-notes", "INPUT_MESSAGE": message})
        for _ in range(3):
            body = self.run_main({"INPUT_COMMAND": "sync-release-notes"}, body)
        history = body.split("### History")[1]
        self.assertEqual(3, history.count("Triggered by:"))
        self.assertIn(message, history)


if __name__ == "__main__":
    unittest.main()
