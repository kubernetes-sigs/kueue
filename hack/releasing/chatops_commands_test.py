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

"""Unit tests for chatops_commands.py."""

from __future__ import annotations

from pathlib import Path
import subprocess
import sys
import unittest

from chatops_commands import ALLOWED_COMMANDS, parse_chatops_command

SCRIPT_PATH = Path(__file__).resolve().parent / "chatops_commands.py"


class ChatOpsCommandsTest(unittest.TestCase):
    def test_parse_all_allowed_commands(self) -> None:
        for command in ALLOWED_COMMANDS:
            with self.subTest(command=command):
                self.assertEqual(parse_chatops_command(f"/{command}"), command)
                self.assertEqual(parse_chatops_command(f"/{command}   \t\r\n"), command)
                self.assertEqual(parse_chatops_command(f"Notes\n/{command}\nMore text"), command)

    def test_priority_order_when_multiple_commands_present(self) -> None:
        # Earlier command in ALLOWED_COMMANDS wins regardless of comment line order.
        self.assertEqual(
            parse_chatops_command("/tag-release\n/sync-release-notes"),
            "sync-release-notes",
        )
        self.assertEqual(
            parse_chatops_command("/unpin-release-issue\n/publish-release"),
            "publish-release",
        )

    def test_rejects_inline_arguments_and_unknown_commands(self) -> None:
        for body in (
            "",
            "   ",
            "please /tag-release",
            "/tag-release v0.20.8",
            "/tag-release; echo hi",
            "  /tag-release",
            "/unknown-command",
        ):
            with self.subTest(body=body):
                self.assertIsNone(parse_chatops_command(body))

    def test_cli_exit_codes_and_stdout(self) -> None:
        ok = subprocess.run(
            [sys.executable, str(SCRIPT_PATH)],
            input="/wait-for-images\r\n",
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(ok.returncode, 0)
        self.assertEqual(ok.stdout, "wait-for-images\n")

        miss = subprocess.run(
            [sys.executable, str(SCRIPT_PATH)],
            input="just a regular comment\n",
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(miss.returncode, 1)
        self.assertEqual(miss.stdout, "")


if __name__ == "__main__":
    unittest.main()
