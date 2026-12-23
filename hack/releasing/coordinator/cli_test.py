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
from unittest import mock

_COORDINATOR_DIR = str(Path(__file__).resolve().parent)
if _COORDINATOR_DIR not in sys.path:
    sys.path.insert(0, _COORDINATOR_DIR)

from api import PullRequestRef
import cli

REPO_ROOT = Path(__file__).resolve().parents[3]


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
        self.assertEqual(cli.parse_wait_command('step "unterminated').kind, "unknown")

    def test_mock_api_disallows_local_scripts_and_live_subprocess_hardening(self) -> None:
        cli_mock = cli.TerminalCLIHandler(REPO_ROOT, is_mock_api=True)
        buf = io.StringIO()
        with redirect_stdout(buf):
            res = cli_mock.run_local_script(["./hack/releasing/prepare_pull.sh", "v0.20.8"], {})
        self.assertEqual(res, cli.LocalScriptResult(returncode=1, stdout="", disallowed=True))
        self.assertIn("not allowed", buf.getvalue())

        # Legacy mock/live override kwargs are removed.
        with self.assertRaises(TypeError):
            cli.TerminalCLIHandler(REPO_ROOT, is_mock_api=True, mock_local_scripts=True)  # type: ignore[call-arg]
        with self.assertRaises(TypeError):
            cli.TerminalCLIHandler(REPO_ROOT, is_mock_api=True, allow_live_scripts=True)  # type: ignore[call-arg]

        # Live mode decodes non-UTF-8 bytes via errors="replace" and wraps launch OSError in RuntimeError.
        cli_live = cli.TerminalCLIHandler(REPO_ROOT, is_mock_api=False)
        with redirect_stdout(io.StringIO()):
            res_ok = cli_live.run_local_script(
                [sys.executable, "-c", "import sys; sys.stdout.buffer.write(b'ok \\xff https://github.com/o/r/pull/77\\n')"],
                {},
            )
        self.assertEqual(res_ok.returncode, 0)
        self.assertFalse(res_ok.disallowed)
        self.assertIn("https://github.com/o/r/pull/77", res_ok.stdout)
        self.assertIn("\ufffd", res_ok.stdout)

        with self.assertRaisesRegex(RuntimeError, "Failed to launch local script"):
            cli_live.run_local_script(["/nonexistent-kueue-release-script-binary"], {})

        # BaseException during stdout iteration terminates the child process before propagating.
        fake_proc = mock.MagicMock()
        fake_proc.__enter__.return_value = fake_proc
        fake_proc.stdout = mock.MagicMock()
        fake_proc.stdout.__iter__.side_effect = KeyboardInterrupt()
        with mock.patch("cli.subprocess.Popen", return_value=fake_proc):
            with self.assertRaises(KeyboardInterrupt):
                cli_live.run_local_script(["echo", "hi"], {})
        fake_proc.terminate.assert_called_once()
        fake_proc.wait.assert_called_once_with(timeout=5)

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

    def test_confirm_manual_finalize_and_all_prompt_branches(self) -> None:
        # confirm_manual: required rejects 'y'/'s', accepts Enter; optional accepts 's'; 'q' aborts.
        manual_answers = iter(["y", "s", "", "s", "q"])
        handler = cli.TerminalCLIHandler(
            REPO_ROOT,
            input_fn=lambda _p: next(manual_answers),
            sleep_fn=lambda _s: None,
        )
        buf = io.StringIO()
        with redirect_stdout(buf):
            handler.confirm_manual("13", "Subject: [ANNOUNCE] kueue v0.20.8 is released")
            handler.confirm_manual("99", "Optional manual", optional=True)
            with self.assertRaises(cli.AbortRelease):
                handler.confirm_manual("13", "Abort manual")
        out = buf.getvalue()
        self.assertIn("[ANNOUNCE] kueue v0.20.8 is released", out)
        self.assertIn("Please press Enter or 'q'.", out)

        # confirm_finalize: Enter -> True, 's' -> False, invalid reprompts.
        fin_answers = iter(["invalid", "", "s"])
        fin_handler = cli.TerminalCLIHandler(
            REPO_ROOT, input_fn=lambda _p: next(fin_answers), sleep_fn=lambda _s: None
        )
        with redirect_stdout(io.StringIO()):
            self.assertTrue(fin_handler.confirm_finalize("15", "Close?"))
            self.assertFalse(fin_handler.confirm_finalize("15", "Close?"))

        # Remaining branches: confirm_optional default ""/'q', confirm_local_script ""/'q'/invalid,
        # prompt_on_failure allow_skip True/False/'q', prompt_for_pr optional skip/'q'.
        misc_answers = iter(["", "q", "bad", "", "q", "s", "r", "s", "q", "s", "#77", "s", "q"])
        misc = cli.TerminalCLIHandler(
            REPO_ROOT, input_fn=lambda _p: next(misc_answers), sleep_fn=lambda _s: None
        )
        with redirect_stdout(io.StringIO()):
            self.assertFalse(misc.confirm_optional("2", "Optional"))
            with self.assertRaises(cli.AbortRelease):
                misc.confirm_optional("2", "Optional")
            self.assertEqual(misc.confirm_local_script("5.1", "Prep", ["./p.sh"], "alice"), "run")
            with self.assertRaises(cli.AbortRelease):
                misc.confirm_local_script("5.1", "Prep", ["./p.sh"], "alice")
            # allow_skip=False rejects 's' and loops until 'r'.
            self.assertEqual(misc.prompt_on_failure("6", "err", allow_skip=False), "retry")
            self.assertEqual(misc.prompt_on_failure("6", "err", allow_skip=True), "skip")
            with self.assertRaises(cli.AbortRelease):
                misc.prompt_on_failure("6", "err")
            # optional=False rejects 's' as unparseable PR and loops to '#77'; optional=True returns None.
            self.assertEqual(
                misc.prompt_for_pr("5.2", "Need PR", "kubernetes-sigs/kueue", optional=False),
                PullRequestRef("kubernetes-sigs/kueue", 77),
            )
            self.assertIsNone(
                misc.prompt_for_pr("5.2", "Need PR", "kubernetes-sigs/kueue", optional=True)
            )
            with self.assertRaises(cli.AbortRelease):
                misc.prompt_for_pr("5.2", "Need PR", "kubernetes-sigs/kueue")

        # EOFError from input_fn propagates cleanly.
        eof_handler = cli.TerminalCLIHandler(
            REPO_ROOT,
            input_fn=mock.Mock(side_effect=EOFError),
            sleep_fn=lambda _s: None,
        )
        with redirect_stdout(io.StringIO()):
            with self.assertRaises(EOFError):
                eof_handler.confirm_manual("13", "Manual")

    def test_print_pending_wait_and_wait_for_command(self) -> None:
        sleeps: list[float] = []
        non_tty = cli.TerminalCLIHandler(REPO_ROOT, sleep_fn=sleeps.append)

        # print_pending_wait single vs multi-op banner.
        buf = io.StringIO()
        with redirect_stdout(buf):
            non_tty.print_pending_wait(["⏳ Step [6]: Waiting..."])
            non_tty.print_pending_wait(["⏳ Step [8.1]", "⏳ Step [8.2.3]"], before_step_id="9")
        out = buf.getvalue()
        self.assertIn("⏳ Step [6]: Waiting...", out)
        self.assertIn("Waiting on 2 operations before step [9]:", out)

        # timeout <= 0 returns None immediately without sleeping.
        self.assertIsNone(non_tty.wait_for_command(0))
        self.assertIsNone(non_tty.wait_for_command(-1))
        self.assertEqual(sleeps, [])

        # Custom sleep_fn or non-TTY uses sleep_fn and returns None.
        self.assertIsNone(non_tty.wait_for_command(2.5))
        self.assertEqual(sleeps, [2.5])

        # TTY path with default time.sleep exercises select.select: command, timeout, and EOF.
        tty_handler = cli.TerminalCLIHandler(REPO_ROOT)
        fake_stdin = mock.MagicMock()
        fake_stdin.isatty.return_value = True
        fake_stdin.readline.return_value = "step 5.2 --set-pr #42\n"
        with mock.patch.object(sys, "stdin", fake_stdin), mock.patch(
            "select.select", return_value=([fake_stdin], [], [])
        ):
            cmd = tty_handler.wait_for_command(5.0)
        self.assertEqual(
            cmd,
            cli.WaitCommand(kind="set_pr", step_id="5.2", raw_pr="#42", raw_input="step 5.2 --set-pr #42"),
        )

        with mock.patch.object(sys, "stdin", fake_stdin), mock.patch("select.select", return_value=([], [], [])):
            self.assertIsNone(tty_handler.wait_for_command(5.0))

        fake_stdin.readline.return_value = ""
        with mock.patch.object(sys, "stdin", fake_stdin), mock.patch(
            "select.select", return_value=([fake_stdin], [], [])
        ):
            with self.assertRaises(cli.AbortRelease):
                tty_handler.wait_for_command(5.0)


if __name__ == "__main__":
    unittest.main()
