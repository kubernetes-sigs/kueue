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
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import yaml

from chatops_commands import ALLOWED_COMMANDS
import log_to_issue

REPO_ROOT = Path(__file__).resolve().parents[2]
TEMPLATE_PATH = REPO_ROOT / ".github" / "ISSUE_TEMPLATE" / "NEW_RELEASE.md"
WORKFLOW_PATH = REPO_ROOT / ".github" / "workflows" / "release-utils.yml"
AUTHORIZE_ACTION_PATH = REPO_ROOT / ".github" / "actions" / "authorize-release-actor" / "action.yml"
REPORT_RESULT_PATH = REPO_ROOT / ".github" / "actions" / "report-result" / "action.yml"
# A single environment variable or command-line argument is limited to
# MAX_ARG_STRLEN (128 KiB) on Linux, so a larger issue body must not be passed that way.
LARGE_ISSUE_PADDING = "x" * (200 * 1024)


def checked_lines(body: str) -> list[str]:
    return [line for line in body.splitlines() if "- [x]" in line]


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
            "/sync-release-notes\n/tag-release": "sync-release-notes",
            "please /pin-release-issue": None,
            "/pin-release-issue 123": None,
            "/unpin-release-issue; echo extra": None,
        }
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / "output"
            event = Path(directory) / "event.json"
            event.write_text(json.dumps({"issue": {"body": ""}}))
            for body, command in cases.items():
                with self.subTest(body=body):
                    output.write_text("")
                    result = subprocess.run(
                        ["bash", "-e", "-c", parse["run"]],
                        cwd=REPO_ROOT,
                        env={**os.environ, "BODY": body, "TITLE": "Release v0.21.0",
                             "COMMENT": "https://example.com/comment",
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

    def test_parse_reads_large_issue_body_from_event(self) -> None:
        workflow = yaml.safe_load(WORKFLOW_PATH.read_text())
        parse = next(step for step in workflow["jobs"]["authorize"]["steps"] if step.get("id") == "parse")
        self.assertNotIn("ISSUE_BODY", parse["env"])
        issue_body = (
            "<!-- release-changelog-start -->\n```markdown\n- New release note\n```\n"
            "<!-- release-changelog-end -->\n" + LARGE_ISSUE_PADDING
        )
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / "output"
            event = Path(directory) / "event.json"
            event.write_text(json.dumps({"issue": {"body": issue_body}}))
            result = subprocess.run(
                ["bash", "-e", "-o", "pipefail", "-c", parse["run"]],
                cwd=REPO_ROOT,
                env={**os.environ, "BODY": "/publish-release", "TITLE": "Release v0.21.0",
                     "COMMENT": "https://example.com/comment",
                     "GITHUB_EVENT_PATH": str(event), "GITHUB_OUTPUT": str(output)},
                text=True, capture_output=True,
            )
            self.assertEqual(0, result.returncode, result.stderr)
            lines = output.read_text().splitlines()
            self.assertIn("command=publish-release", lines)
            start = next(index for index, line in enumerate(lines) if line.startswith("changelog<<"))
            self.assertEqual("- New release note", lines[start + 1])

    def test_report_result_updates_large_issue_body(self) -> None:
        action = yaml.safe_load(REPORT_RESULT_PATH.read_text())
        step = action["runs"]["steps"][0]
        self.assertNotIn("ISSUE_BODY", step["env"])
        script = step["run"].replace("${{ github.workspace }}", str(REPO_ROOT))
        issue_body = TEMPLATE_PATH.read_text() + LARGE_ISSUE_PADDING
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "issue.md").write_text(issue_body)
            cli = root / "gh"
            cli.write_text(
                '#!/bin/sh\n'
                'case "$1 $2" in\n'
                '  "issue view") cat "$GH_DIR/issue.md" ;;\n'
                '  "issue edit") cp "$7" "$GH_DIR/updated.md" ;;\n'
                '  "issue comment") printf "%s" "$5" > "$GH_DIR/comment.md" ;;\n'
                '  *) exit 1 ;;\n'
                'esac\n'
            )
            cli.chmod(0o755)
            result = subprocess.run(
                ["bash", "-e", "-o", "pipefail", "-c", script],
                env={**os.environ, "PATH": directory + os.pathsep + os.environ["PATH"],
                     "PYTHONPATH": str(REPO_ROOT / "hack" / "releasing"),
                     "GH_DIR": directory, "ISSUE_NUMBER": "42",
                     "GITHUB_REPOSITORY": "kubernetes-sigs/kueue", "GITHUB_ACTOR": "release-manager",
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
            self.assertEqual(1, len(checked_lines(updated)))
            comment = (root / "comment.md").read_text()
            self.assertIn("✅ Release published.", comment)
            self.assertIn('<!-- release-result command="publish-release" result="success" -->', comment)

            # Invalid INPUT_RESULT is rejected with exit 1 before touching gh.
            bad = subprocess.run(
                ["bash", "-e", "-o", "pipefail", "-c", script],
                env={**os.environ, "PATH": directory + os.pathsep + os.environ["PATH"],
                     "PYTHONPATH": str(REPO_ROOT / "hack" / "releasing"),
                     "GH_DIR": directory, "ISSUE_NUMBER": "42",
                     "GITHUB_REPOSITORY": "kubernetes-sigs/kueue", "GITHUB_ACTOR": "release-manager",
                     "GITHUB_RUN_ID": "1", "INPUT_COMMAND": "publish-release", "INPUT_ALIAS": "",
                     "INPUT_MESSAGE": "msg", "INPUT_CLEANUP": "false",
                     "INPUT_KEEP_HISTORY": "true", "INPUT_MARK_DONE": "false",
                     "INPUT_RESULT": "bogus"},
                text=True, capture_output=True,
            )
            self.assertEqual(1, bad.returncode)
            self.assertIn("result parameter must be one of", bad.stderr)

            # INPUT_RESULT=unauthorized succeeds and emits result="unauthorized" comment marker.
            unauth = subprocess.run(
                ["bash", "-e", "-o", "pipefail", "-c", script],
                env={**os.environ, "PATH": directory + os.pathsep + os.environ["PATH"],
                     "PYTHONPATH": str(REPO_ROOT / "hack" / "releasing"),
                     "GH_DIR": directory, "ISSUE_NUMBER": "42",
                     "GITHUB_REPOSITORY": "kubernetes-sigs/kueue", "GITHUB_ACTOR": "stranger",
                     "GITHUB_RUN_ID": "2", "INPUT_COMMAND": "tag-release", "INPUT_ALIAS": "",
                     "INPUT_MESSAGE": "❌ Unauthorized actor.", "INPUT_CLEANUP": "false",
                     "INPUT_KEEP_HISTORY": "true", "INPUT_MARK_DONE": "false",
                     "INPUT_RESULT": "unauthorized"},
                text=True, capture_output=True,
            )
            self.assertEqual(0, unauth.returncode, unauth.stderr)
            self.assertIn(
                '<!-- release-result command="tag-release" result="unauthorized" -->',
                (root / "comment.md").read_text(),
            )

    def test_extract_command_step_outputs_command_or_empty(self) -> None:
        workflow = yaml.safe_load(WORKFLOW_PATH.read_text())
        extract = next(step for step in workflow["jobs"]["authorize"]["steps"] if step.get("id") == "extract_command")
        cases = {
            "/tag-release": "command=tag-release",
            "/wait-for-images\r\nThanks": "command=wait-for-images",
            "just prose": "command=",
            "/unknown-cmd": "command=",
        }
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / "output"
            for body, expected_line in cases.items():
                with self.subTest(body=body):
                    output.write_text("")
                    res = subprocess.run(
                        ["bash", "-e", "-c", extract["run"]],
                        cwd=REPO_ROOT,
                        env={**os.environ, "BODY": body, "GITHUB_OUTPUT": str(output)},
                        text=True,
                        capture_output=True,
                    )
                    self.assertEqual(0, res.returncode, res.stderr)
                    self.assertEqual(output.read_text().splitlines(), [expected_line])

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
        self.assertEqual(workflow_commands, ALLOWED_COMMANDS)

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
        workflow = yaml.safe_load(WORKFLOW_PATH.read_text())
        step_list = workflow["jobs"]["authorize"]["steps"]
        step_names = [step["name"] for step in step_list]
        self.assertLess(
            step_names.index("Extract Command"),
            step_names.index("Verify Actor Authorization"),
        )
        steps = self.job_steps("authorize")
        self.assertEqual(
            steps["Report Parse Failure"]["with"].get("command"),
            "${{ steps.parse.outputs.command || steps.extract_command.outputs.command }}",
        )
        self.assertEqual(
            steps["Report Parse Failure"]["with"].get("result"),
            "${{ steps.auth.outputs.result == 'unauthorized' && 'unauthorized' || 'fail' }}",
        )

    def test_authorize_release_actor_action_result_enum_and_exit_codes(self) -> None:
        action = yaml.safe_load(AUTHORIZE_ACTION_PATH.read_text())
        self.assertIn("result", action["outputs"])
        verify_step = next(s for s in action["runs"]["steps"] if s.get("id") == "verify")
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            valid_owners = root / "OWNERS_VALID"
            valid_owners.write_text("aliases:\n  release-team:\n    - alice\n")
            bad_owners = root / "OWNERS_BAD"
            bad_owners.write_text("aliases: [\n")
            output = root / "github_output"

            cases = [
                ("authorized", "alice", valid_owners, 0, "success", None),
                ("unauthorized", "stranger", valid_owners, 1, "unauthorized", "❌ Actor stranger is not authorized."),
                ("malformed owners", "alice", bad_owners, 2, "fail", "❌ Failed to validate"),
            ]
            for label, actor, owners_file, want_rc, want_result, want_err_prefix in cases:
                with self.subTest(case=label):
                    output.write_text("")
                    res = subprocess.run(
                        ["bash", "-e", "-c", verify_step["run"]],
                        cwd=REPO_ROOT,
                        env={
                            **os.environ,
                            "ACTOR": actor,
                            "AUTHORIZED_ALIASES": "release-team\n",
                            "OWNERS_FILE": str(owners_file),
                            "GITHUB_OUTPUT": str(output),
                        },
                        text=True,
                        capture_output=True,
                    )
                    self.assertEqual(res.returncode, want_rc, res.stderr)
                    kv = dict(line.split("=", 1) for line in output.read_text().splitlines() if "=" in line)
                    self.assertEqual(kv.get("result"), want_result)
                    if want_err_prefix is None:
                        self.assertNotIn("error_message", kv)
                    else:
                        self.assertTrue(kv.get("error_message", "").startswith(want_err_prefix), kv)

            # A pre-main crash returning exit 1 with stderr output must report fail (exit 2), not unauthorized.
            fake_bin = root / "bin"
            fake_bin.mkdir()
            fake_py = fake_bin / "python3"
            fake_py.write_text("#!/bin/sh\necho 'ModuleNotFoundError: yaml' >&2\nexit 1\n")
            fake_py.chmod(0o755)
            output.write_text("")
            crash = subprocess.run(
                ["bash", "-e", "-c", verify_step["run"]],
                cwd=REPO_ROOT,
                env={
                    **os.environ,
                    "PATH": str(fake_bin) + os.pathsep + os.environ["PATH"],
                    "ACTOR": "alice",
                    "AUTHORIZED_ALIASES": "release-team\n",
                    "OWNERS_FILE": str(valid_owners),
                    "GITHUB_OUTPUT": str(output),
                },
                text=True,
                capture_output=True,
            )
            self.assertEqual(crash.returncode, 2)
            kv = dict(line.split("=", 1) for line in output.read_text().splitlines() if "=" in line)
            self.assertEqual(kv.get("result"), "fail")
            self.assertIn("ModuleNotFoundError", kv.get("error_message", ""))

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
                    elif step["name"] == "Report Parse Failure":
                        self.assertIn("unauthorized", result)
                    else:
                        self.assertIn("fail", result)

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
