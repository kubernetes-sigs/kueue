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

"""Mark a release checklist step in the issue body read from stdin."""

import argparse
import re
import sys

LOG_MARKER_START = "<!-- release-log-start -->"
LOG_MARKER_END = "<!-- release-log-end -->"
STEP_MARKER = "<!-- step:{} -->"
CHECKBOX_RE = re.compile(r"^([ \t]*)([-*][ \t]+)\[([ xX])\](.*)$", re.DOTALL)


def mark_step_done(issue_body: str, command: str) -> str:
    """Check the release checklist item tagged with <!-- step:<command> -->.
    Only unchecked items ("- [ ]") on the same line as the marker are changed,
    and only in the part of the body before the release log, so log messages
    can never affect the checklist. When all direct sub-items of a parent
    checklist item are checked, the parent item is automatically checked too.
    Bodies without the marker (e.g. issues created from an older template)
    are returned unchanged.
    """
    cut = len(issue_body)
    for stop_marker in (LOG_MARKER_START, "<!-- release-changelog-start -->", "## Changelog"):
        idx = issue_body.find(stop_marker)
        if idx != -1 and idx < cut:
            cut = idx
    checklist, rest = issue_body[:cut], issue_body[cut:]

    marker = STEP_MARKER.format(command)
    lines = checklist.splitlines(keepends=True)

    stack: list[tuple[int, int]] = []
    parent_of: dict[int, int] = {}
    children_of: dict[int, list[int]] = {}
    checked_state: dict[int, bool] = {}
    matched_indices: list[int] = []

    for idx, line in enumerate(lines):
        match = CHECKBOX_RE.match(line)
        if match:
            indent = len(match.group(1).expandtabs(2))
            while stack and stack[-1][1] >= indent:
                stack.pop()
            if stack:
                parent = stack[-1][0]
                parent_of[idx] = parent
                children_of.setdefault(parent, []).append(idx)
            stack.append((idx, indent))

            is_checked = match.group(3).lower() == "x"
            if marker in match.group(4):
                if not is_checked:
                    lines[idx] = f"{match.group(1)}{match.group(2)}[x]{match.group(4)}"
                    is_checked = True
                matched_indices.append(idx)
            checked_state[idx] = is_checked
        elif line.lstrip().startswith("#"):
            stack.clear()

    for idx in matched_indices:
        parent = parent_of.get(idx)
        while parent is not None:
            if all(checked_state.get(child, False) for child in children_of.get(parent, [])):
                if not checked_state.get(parent, False):
                    match = CHECKBOX_RE.match(lines[parent])
                    if match:
                        lines[parent] = f"{match.group(1)}{match.group(2)}[x]{match.group(4)}"
                    checked_state[parent] = True
                parent = parent_of.get(parent)
            else:
                break

    return "".join(lines) + rest


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("step", help="Checklist step to mark as done.")
    args = parser.parse_args()
    sys.stdout.write(mark_step_done(sys.stdin.read(), args.step))
