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

"""Shared ChatOps command allowlist and parser for release-utils.yml and the release coordinator."""

from __future__ import annotations

import re
import sys
from typing import Optional

COMMANDS: tuple[str, ...] = (
    "sync-release-notes",
    "create-release-candidate",
    "create-release-branch",
    "create-devel-tag",
    "tag-release",
    "create-draft-release",
    "wait-for-images",
    "wait-for-prod-images",
    "publish-release",
    "update-krew-index",
    "merge-main-into-website",
    "create-milestone",
    "pin-release-issue",
    "unpin-release-issue",
)

COMMAND_LINE_RE = re.compile(rf"^/({'|'.join(COMMANDS)})[ \t]*$")


def parse_commands(comment_body: str) -> list[str]:
    """Return all standalone release commands in comment_body in line order."""
    commands: list[str] = []
    for line in comment_body.replace("\r", "").splitlines():
        match = COMMAND_LINE_RE.match(line)
        if match:
            commands.append(match.group(1))
    return commands


def parse_chatops_command(body: str) -> Optional[str]:
    """Return the single ChatOps command selected by release-utils.yml for `body`, or None."""
    commands = parse_commands(body)
    if len(commands) != 1:
        return None
    return commands[0]


def main() -> int:
    command = parse_chatops_command(sys.stdin.read())
    if command is None:
        return 1
    print(command)
    return 0


if __name__ == "__main__":
    sys.exit(main())
