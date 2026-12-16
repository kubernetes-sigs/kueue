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

from chatops_commands import COMMANDS, parse_chatops_command, parse_commands

SCRIPT_PATH = Path(__file__).resolve().parent / "chatops_commands.py"


class ChatOpsCommandsTest(unittest.TestCase):
    def test_parse_all_allowed_commands(self) -> None:
        for command in COMMANDS:
            with self.subTest(command=command):
                self.assertEqual(parse_commands(f"/{command}"), [command])
                self.assertEqual(parse_chatops_command(f"/{command}"), command)
                self.assertEqual(parse_chatops_command(f"/{command}   \t\r\n"), command)
                self.assertEqual(parse_chatops_command(f"Notes\n/{command}\nMore text"), command)

    def test_multiple_commands_return_ordered_list_and_are_rejected_as_single(self) -> None:
        self.assertEqual(
            parse_commands("/tag-release\n/sync-release-notes"),
            ["tag-release", "sync-release-notes"],
        )
        self.assertIsNone(parse_chatops_command("/tag-release\n/sync-release-notes"))
        self.assertIsNone(parse_chatops_command("/unpin-release-issue\n/publish-release"))
        self.assertIsNone(parse_chatops_command("/tag-release\n/tag-release"))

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
                self.assertEqual(parse_commands(body), [])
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

        for body in ("just a regular comment\n", "/tag-release\n/wait-for-images\n"):
            with self.subTest(body=body):
                miss = subprocess.run(
                    [sys.executable, str(SCRIPT_PATH)],
                    input=body,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(miss.returncode, 1)
                self.assertEqual(miss.stdout, "")


if __name__ == "__main__":
    unittest.main()
