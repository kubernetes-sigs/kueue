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

"""Unit tests for cli.py."""

from __future__ import annotations

from contextlib import redirect_stdout
import io
from pathlib import Path
import sys
import unittest

_COORDINATOR_DIR = str(Path(__file__).resolve().parent)
if _COORDINATOR_DIR not in sys.path:
    sys.path.insert(0, _COORDINATOR_DIR)

from api import PullRequestRef
import cli
from test_helpers import REPO_ROOT


class CliTests(unittest.TestCase):
    def test_parse_wait_command(self) -> None:
        self.assertEqual(cli.parse_wait_command("q").kind, "quit")
        self.assertEqual(cli.parse_wait_command("quit").kind, "quit")
        self.assertEqual(cli.parse_wait_command("status").kind, "status")
        self.assertEqual(cli.parse_wait_command("").kind, "status")
        self.assertEqual(cli.parse_wait_command("help").kind, "help")
        self.assertEqual(cli.parse_wait_command("?").kind, "help")
        cmd = cli.parse_wait_command("step [5.2] --set-pr #19501")
        self.assertEqual(
            cmd,
            cli.WaitCommand(
                kind="set_pr",
                step_id="5.2",
                raw_pr="#19501",
                raw_input="step [5.2] --set-pr #19501",
            ),
        )
        self.assertEqual(cli.parse_wait_command("bogus cmd").kind, "unknown")

    def test_mock_api_url_blocks_live_local_scripts_by_default(self) -> None:
        cli_blocked = cli.TerminalCLIHandler(REPO_ROOT, is_mock_api=True)
        with self.assertRaisesRegex(RuntimeError, "Refusing to run live local release script"):
            cli_blocked.run_local_script(["./hack/releasing/prepare_pull.sh", "v0.20.8"], {})

        cli_mock = cli.TerminalCLIHandler(REPO_ROOT, is_mock_api=True, mock_local_scripts=True)
        with redirect_stdout(io.StringIO()):
            res = cli_mock.run_local_script(["./hack/releasing/prepare_pull.sh", "v0.20.8"], {})
        self.assertEqual(res.returncode, 0)

        cli_allow = cli.TerminalCLIHandler(REPO_ROOT, is_mock_api=True, allow_live_scripts=True)
        with redirect_stdout(io.StringIO()):
            res_allow = cli_allow.run_local_script(
                [sys.executable, "-c", "print('https://github.com/o/r/pull/77')"], {}
            )
        self.assertEqual(res_allow.returncode, 0)
        self.assertIn("https://github.com/o/r/pull/77", res_allow.stdout)

    def test_terminal_cli_prompts_and_confirmations(self) -> None:
        answers = iter(["invalid", "y", "n", "s", "r", "bad-pr", "#1234", "q"])
        handler = cli.TerminalCLIHandler(
            REPO_ROOT,
            input_fn=lambda _p: next(answers),
            sleep_fn=lambda _s: None,
        )
        with redirect_stdout(io.StringIO()):
            self.assertTrue(handler.confirm_optional("2", "Create RC"))
            self.assertFalse(handler.confirm_optional("2", "Create RC"))
            self.assertEqual(handler.confirm_local_script("5.1", "Prep", ["./prep.sh"], "alice"), "skip")
            self.assertEqual(handler.prompt_on_failure("6", "boom"), "retry")
            pr = handler.prompt_for_pr("5.2", "Need PR", "kubernetes-sigs/kueue")
            self.assertEqual(pr, PullRequestRef("kubernetes-sigs/kueue", 1234))
            with self.assertRaises(cli.AbortRelease):
                handler.confirm_finalize("15", "Close issue?")

    def test_confirm_unchecked_steps_defaults_to_no(self) -> None:
        answers = iter(["invalid", "", "n", "y", "q"])
        handler = cli.TerminalCLIHandler(
            REPO_ROOT,
            input_fn=lambda _p: next(answers),
            sleep_fn=lambda _s: None,
        )
        with redirect_stdout(io.StringIO()):
            self.assertFalse(handler.confirm_unchecked_steps(["[1] Sync release notes"]))
            self.assertFalse(handler.confirm_unchecked_steps(["[1] Sync release notes"]))
            self.assertTrue(handler.confirm_unchecked_steps(["[1] Sync release notes"]))
            with self.assertRaises(cli.AbortRelease):
                handler.confirm_unchecked_steps(["[1] Sync release notes"])


if __name__ == "__main__":
    unittest.main()
