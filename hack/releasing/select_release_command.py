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

"""Select and mark the oldest unprocessed, unedited release ChatOps command."""

from __future__ import annotations

import argparse
import json
import re
import secrets
from pathlib import Path
from typing import Any

import yaml

from authorize_release_actor import get_authorized_actors

COMMANDS = (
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
TITLE_RE = re.compile(r"^(?:📦 )?Release (v([0-9]+)\.([0-9]+)\.[0-9]+)$")
PROCESSED_MARKER_RE = re.compile(r"<!--\s*processed:(\d+)\s*-->")
PROCESSED_SECTION_START = "<!-- processed-commands-start -->"
PROCESSED_SECTION_END = "<!-- processed-commands-end -->"
CHANGELOG_START = "<!-- release-changelog-start -->"
CHANGELOG_END = "<!-- release-changelog-end -->"


def parse_commands(comment_body: str) -> list[str]:
    """Return all standalone release commands in comment_body in order."""
    commands: list[str] = []
    for line in comment_body.replace("\r", "").splitlines():
        match = COMMAND_LINE_RE.match(line)
        if match:
            commands.append(match.group(1))
    return commands


def parse_release_version(title: str) -> tuple[str, str]:
    """Extract (version, branch) from a release issue title."""
    match = TITLE_RE.match(title)
    if not match:
        raise ValueError(
            f"❌ Invalid issue title: `{title}`. Expected format: `Release vX.Y.Z`."
        )
    version = match.group(1)
    branch = f"release-{match.group(2)}.{match.group(3)}"
    return version, branch


def _changelog_spans(issue_body: str) -> list[tuple[int, int]]:
    spans: list[tuple[int, int]] = []
    pos = 0
    while True:
        start_idx = issue_body.find(CHANGELOG_START, pos)
        if start_idx == -1:
            break
        end_idx = issue_body.find(CHANGELOG_END, start_idx + len(CHANGELOG_START))
        if end_idx == -1:
            break
        span_end = end_idx + len(CHANGELOG_END)
        spans.append((start_idx, span_end))
        pos = span_end
    return spans


def _strip_changelog_section(issue_body: str) -> str:
    spans = _changelog_spans(issue_body)
    if not spans:
        return issue_body
    parts: list[str] = []
    last_end = 0
    for start_idx, end_idx in spans:
        parts.append(issue_body[last_end:start_idx])
        last_end = end_idx
    parts.append(issue_body[last_end:])
    return "".join(parts)


def extract_changelog(issue_body: str) -> str:
    """Extract the markdown changelog block from the current issue body."""
    start_idx = issue_body.find(CHANGELOG_START)
    if start_idx == -1:
        return ""
    section_start = start_idx + len(CHANGELOG_START)
    end_idx = issue_body.find(CHANGELOG_END, section_start)
    if end_idx == -1:
        return ""
    section = issue_body[section_start:end_idx].replace("\r\n", "\n")
    in_block = False
    lines: list[str] = []
    for line in section.splitlines():
        if not in_block:
            if line == "```markdown":
                in_block = True
            continue
        if line == "```":
            break
        lines.append(line)
    return "\n".join(lines)


def processed_comment_ids(issue_body: str) -> set[int]:
    """Return comment IDs already marked processed outside the changelog section."""
    searchable = _strip_changelog_section(issue_body)
    return {int(match) for match in PROCESSED_MARKER_RE.findall(searchable)}


def _find_processed_section_outside_changelog(issue_body: str) -> tuple[int, int] | None:
    spans = _changelog_spans(issue_body)

    def in_changelog(idx: int) -> bool:
        return any(span_start <= idx < span_end for span_start, span_end in spans)

    search_end = len(issue_body)
    while search_end > 0:
        end_idx = issue_body.rfind(PROCESSED_SECTION_END, 0, search_end)
        if end_idx == -1:
            return None
        if in_changelog(end_idx):
            search_end = end_idx
            continue
        start_idx = issue_body.rfind(PROCESSED_SECTION_START, 0, end_idx)
        if start_idx == -1:
            return None
        if not in_changelog(start_idx) and not any(
            start_idx < span_start < end_idx for span_start, _ in spans
        ):
            return start_idx, end_idx
        search_end = end_idx
    return None


def mark_comment_processed(issue_body: str, comment_id: int) -> str:
    """Record <!-- processed:<comment_id> --> in the issue body."""
    if comment_id in processed_comment_ids(issue_body):
        return issue_body
    marker = f"<!-- processed:{comment_id} -->"
    section_bounds = _find_processed_section_outside_changelog(issue_body)
    if section_bounds is not None:
        _, end_idx = section_bounds
        before = issue_body[:end_idx]
        if before and not before.endswith("\n"):
            before += "\n"
        return f"{before}{marker}\n{issue_body[end_idx:]}"

    section = f"{PROCESSED_SECTION_START}\n{marker}\n{PROCESSED_SECTION_END}"
    if not issue_body.strip():
        return f"{section}\n"
    trimmed = issue_body.rstrip("\n")
    return f"{trimmed}\n\n{section}\n"


def _seed_pre_migration_comments(
    issue_body: str,
    comments: list[dict[str, Any]],
    event_comment: dict[str, Any] | None,
    authorized_actors: set[str] | None,
) -> str:
    """When an issue has no processed section yet, mark every command comment
    older than the triggering comment as processed.
    """
    searchable = _strip_changelog_section(issue_body)
    if PROCESSED_SECTION_START in searchable or processed_comment_ids(issue_body):
        return issue_body
    if not event_comment:
        return issue_body
    if authorized_actors is not None:
        event_actor = (event_comment.get("user") or {}).get("login")
        if event_actor not in authorized_actors:
            return issue_body
    trigger_created_at = event_comment.get("created_at") or ""
    trigger_id = event_comment.get("id")
    if not trigger_created_at:
        return issue_body

    updated = issue_body
    for comment in sorted(
        (c for c in comments if c.get("id") is not None),
        key=lambda c: (c.get("created_at") or "", int(c["id"])),
    ):
        created_at = comment.get("created_at") or ""
        if not created_at:
            continue
        comment_id = int(comment["id"])
        is_older = (
            (created_at, comment_id) < (str(trigger_created_at), int(trigger_id))
            if trigger_id is not None
            else created_at < str(trigger_created_at)
        )
        if not is_older:
            continue
        if (comment.get("user") or {}).get("type") == "Bot":
            continue
        actor = (comment.get("user") or {}).get("login")
        if authorized_actors is not None and actor not in authorized_actors:
            continue
        if is_edited_comment(comment):
            continue
        if parse_commands(comment.get("body") or ""):
            updated = mark_comment_processed(updated, comment_id)
    return updated


def is_edited_comment(comment: dict[str, Any]) -> bool:
    """Return True if the comment was edited after creation."""
    created_at = comment.get("created_at")
    updated_at = comment.get("updated_at")
    return not created_at or not updated_at or created_at != updated_at


def _select_next_comment(
    comments: list[dict[str, Any]],
    issue_body: str,
    authorized_actors: set[str] | None,
) -> tuple[dict[str, Any], list[str]] | None:
    """Return the oldest unprocessed, unedited non-bot comment containing command lines."""
    processed = processed_comment_ids(issue_body)
    valid_comments = [c for c in comments if c.get("id") is not None]
    valid_comments.sort(key=lambda c: (c.get("created_at") or "", int(c["id"])))

    for comment in valid_comments:
        comment_id = int(comment["id"])
        if comment_id in processed:
            continue
        if is_edited_comment(comment):
            continue
        if (comment.get("user") or {}).get("type") == "Bot":
            continue
        actor = (comment.get("user") or {}).get("login")
        if authorized_actors is not None and actor not in authorized_actors:
            continue
        commands = parse_commands(comment.get("body") or "")
        if commands:
            return comment, commands
    return None


def _format_outputs(values: dict[str, str]) -> str:
    lines: list[str] = []
    for key, value in values.items():
        if key == "changelog" or "\n" in value or "\r" in value:
            delim = secrets.token_hex(16)
            lines.append(f"{key}<<{delim}")
            lines.append(value)
            lines.append(delim)
        else:
            lines.append(f"{key}={value}")
    return "\n".join(lines) + ("\n" if lines else "")


def select_and_prepare(
    issue: dict[str, Any],
    comments: list[dict[str, Any]],
    event_comment: dict[str, Any] | None,
    authorized_actors: set[str] | None = None,
) -> tuple[int, dict[str, str], str | None]:
    """Select the next command, mark it processed, and build workflow outputs.

    Returns (exit_code, outputs, updated_issue_body_or_None).
    """
    raw_issue_body = issue.get("body") or ""
    issue_body = _seed_pre_migration_comments(
        raw_issue_body, comments, event_comment, authorized_actors
    )
    seeded_body = issue_body if issue_body != raw_issue_body else None
    issue_title = issue.get("title") or ""
    processed = processed_comment_ids(issue_body)

    selected = _select_next_comment(comments, issue_body, authorized_actors)
    if selected is None:
        if event_comment and event_comment.get("id") is not None:
            event_id = int(event_comment["id"])
            live_comment = next(
                (c for c in comments if c.get("id") is not None and int(c["id"]) == event_id),
                event_comment,
            )
            if is_edited_comment(live_comment):
                print(f"Ignored edited comment {event_id}.")
                return 0, {"command": ""}, seeded_body
            if event_id in processed:
                return 0, {"command": ""}, seeded_body
            actor = (live_comment.get("user") or {}).get("login")
            if authorized_actors is not None and actor not in authorized_actors:
                print(f"Ignored comment {event_id} from an unauthorized author.")
                return 0, {"command": ""}, seeded_body
            comment_url = live_comment.get("html_url") or ""
            return (
                1,
                {"error_message": f"❌ Invalid command format in comment: {comment_url}."},
                seeded_body,
            )
        return 0, {"command": ""}, seeded_body

    comment, commands = selected
    comment_id = int(comment["id"])
    comment_url = comment.get("html_url") or ""
    actor = (comment.get("user") or {}).get("login") or ""
    updated_body = mark_comment_processed(issue_body, comment_id)

    if len(commands) > 1:
        outputs = {"error_message": "❌ Post one command per comment."}
        if actor:
            outputs["actor"] = actor
        return 1, outputs, updated_body

    command = commands[0]

    try:
        version, branch = parse_release_version(issue_title)
    except ValueError as error:
        return (
            1,
            {"actor": actor, "error_message": str(error)},
            updated_body,
        )

    if not actor:
        return (
            1,
            {"error_message": f"❌ Selected comment {comment_url} has no author."},
            updated_body,
        )

    changelog = extract_changelog(issue_body)
    outputs = {
        "command": command,
        "version": version,
        "branch": branch,
        "changelog": changelog,
        "actor": actor,
        "comment_id": str(comment_id),
        "comment_url": comment_url,
    }
    return 0, outputs, updated_body


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--issue-file", required=True, type=Path)
    parser.add_argument("--comments-file", required=True, type=Path)
    parser.add_argument("--event-file", type=Path)
    parser.add_argument("--owners-file", required=True, type=Path)
    parser.add_argument("--alias", action="append", required=True)
    parser.add_argument("--outputs-file", required=True, type=Path)
    parser.add_argument("--updated-body-file", required=True, type=Path)
    args = parser.parse_args()

    issue = json.loads(args.issue_file.read_text(encoding="utf-8"))
    raw_pages = json.loads(args.comments_file.read_text(encoding="utf-8"))
    comments = [
        item
        for page in raw_pages
        for item in (page if isinstance(page, list) else [page])
        if isinstance(item, dict)
    ]
    event_comment: dict[str, Any] | None = None
    if args.event_file and args.event_file.is_file():
        event_payload = json.loads(args.event_file.read_text(encoding="utf-8"))
        if isinstance(event_payload, dict):
            raw_comment = event_payload.get("comment")
            if isinstance(raw_comment, dict):
                event_comment = raw_comment

    try:
        owners_aliases = args.owners_file.read_text(encoding="utf-8")
        authorized_actors = get_authorized_actors(owners_aliases, args.alias)
    except (OSError, ValueError, yaml.YAMLError) as error:
        parser.exit(2, f"Failed to load release authorization: {error}\n")

    exit_code, outputs, updated_body = select_and_prepare(
        issue, comments, event_comment, authorized_actors
    )
    args.outputs_file.write_text(_format_outputs(outputs), encoding="utf-8")
    if updated_body is not None:
        args.updated_body_file.write_text(updated_body, encoding="utf-8")
    return exit_code


if __name__ == "__main__":
    raise SystemExit(main())
