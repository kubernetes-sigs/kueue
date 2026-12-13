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

import io
import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import yaml

import log_to_issue
import select_release_command


def make_comment(
    comment_id: int,
    body: str,
    *,
    author: str = "release-manager",
    user_type: str = "User",
    created_at: str = "2026-12-01T10:00:00Z",
    updated_at: str | None = None,
) -> dict:
    return {
        "id": comment_id,
        "body": body,
        "html_url": f"https://github.com/kubernetes-sigs/kueue/issues/1#issuecomment-{comment_id}",
        "created_at": created_at,
        "updated_at": updated_at if updated_at is not None else created_at,
        "user": {"login": author, "type": user_type},
    }


class SelectReleaseCommandTest(unittest.TestCase):
    def test_selects_oldest_unprocessed_comment_even_when_triggered_by_newer_comment(self) -> None:
        c1 = make_comment(10, "/publish-release", author="alice", created_at="2026-12-01T10:00:01Z")
        c2 = make_comment(11, "/update-krew-index", author="bob", created_at="2026-12-01T10:00:02Z")
        issue = {
            "title": "📦 Release v0.21.0",
            "body": "## Checklist\n<!-- processed-commands-start -->\n<!-- processed:1 -->\n<!-- processed-commands-end -->\n",
        }

        # First run arrives from c2 out of order: must pick and mark c1 with alice as actor.
        code, outputs, updated_body = select_release_command.select_and_prepare(issue, [c2, c1], c2)
        self.assertEqual(0, code)
        self.assertEqual("publish-release", outputs["command"])
        self.assertEqual("alice", outputs["actor"])
        self.assertEqual("10", outputs["comment_id"])
        self.assertEqual("v0.21.0", outputs["version"])
        self.assertEqual("release-0.21", outputs["branch"])
        self.assertIsNotNone(updated_body)
        self.assertIn("<!-- processed:10 -->", updated_body)
        self.assertNotIn("<!-- processed:11 -->", updated_body)

        # Second run (triggered by c1) sees c1 already marked and picks c2 with bob as actor.
        issue["body"] = updated_body
        code2, outputs2, updated_body2 = select_release_command.select_and_prepare(issue, [c1, c2], c1)
        self.assertEqual(0, code2)
        self.assertEqual("update-krew-index", outputs2["command"])
        self.assertEqual("bob", outputs2["actor"])
        self.assertEqual("11", outputs2["comment_id"])
        self.assertIsNotNone(updated_body2)
        self.assertIn("<!-- processed:10 -->", updated_body2)
        self.assertIn("<!-- processed:11 -->", updated_body2)

        # A third run finds no unprocessed command and exits cleanly as a no-op.
        issue["body"] = updated_body2
        code3, outputs3, updated_body3 = select_release_command.select_and_prepare(issue, [c1, c2], c2)
        self.assertEqual(0, code3)
        self.assertEqual("", outputs3["command"])
        self.assertIsNone(updated_body3)

    def test_ignores_edited_comments(self) -> None:
        edited = make_comment(
            10,
            "/publish-release",
            author="alice",
            created_at="2026-12-01T10:00:01Z",
            updated_at="2026-12-01T10:00:05Z",
        )
        valid = make_comment(11, "/tag-release", author="bob", created_at="2026-12-01T10:00:02Z")
        issue = {"title": "Release v0.21.0", "body": ""}

        # Edited older comment is skipped in favor of valid comment.
        code, outputs, updated_body = select_release_command.select_and_prepare(issue, [edited, valid], valid)
        self.assertEqual(0, code)
        self.assertEqual("tag-release", outputs["command"])
        self.assertEqual("bob", outputs["actor"])
        self.assertNotIn("<!-- processed:10 -->", updated_body)
        self.assertIn("<!-- processed:11 -->", updated_body)

        # When the triggering comment itself was edited and no other command exists, cleanly no-op
        # and log why the comment was skipped.
        stdout = io.StringIO()
        with mock.patch("sys.stdout", stdout):
            code2, outputs2, updated_body2 = select_release_command.select_and_prepare(
                {"title": "Release v0.21.0", "body": ""},
                [edited],
                edited,
            )
        self.assertEqual(0, code2)
        self.assertEqual("", outputs2["command"])
        self.assertIsNone(updated_body2)
        self.assertIn("Ignored edited comment 10", stdout.getvalue())

    def test_ignores_bot_and_prose_comments_but_rejects_invalid_event_comment(self) -> None:
        bot = make_comment(
            10,
            "/publish-release",
            author="github-actions[bot]",
            user_type="Bot",
            created_at="2026-12-01T10:00:01Z",
        )
        prose = make_comment(11, "Don't run /publish-release yet", author="alice", created_at="2026-12-01T10:00:02Z")
        issue = {"title": "Release v0.21.0", "body": ""}

        code, outputs, updated_body = select_release_command.select_and_prepare(issue, [bot, prose], prose)
        self.assertEqual(1, code)
        self.assertIn("Invalid command format", outputs["error_message"])
        self.assertIsNone(updated_body)

    def test_only_authorized_comments_are_selected_or_seeded(self) -> None:
        unauthorized_old = make_comment(
            9,
            "/publish-release",
            author="outsider",
            created_at="2026-12-01T10:00:00Z",
        )
        authorized = make_comment(
            10,
            "/tag-release",
            author="release-manager",
            created_at="2026-12-01T10:00:01Z",
        )
        trigger = make_comment(
            11,
            "/update-krew-index",
            author="outsider",
            created_at="2026-12-01T10:00:02Z",
        )
        issue = {
            "title": "Release v0.21.0",
            "body": "## Checklist\n<!-- processed-commands-start -->\n<!-- processed-commands-end -->\n",
        }
        actors = {"release-manager"}

        code, outputs, updated_body = select_release_command.select_and_prepare(
            issue, [unauthorized_old, authorized, trigger], trigger, actors
        )
        self.assertEqual(0, code)
        self.assertEqual("tag-release", outputs["command"])
        self.assertEqual("release-manager", outputs["actor"])
        self.assertIn("<!-- processed:10 -->", updated_body)
        self.assertNotIn("<!-- processed:9 -->", updated_body)
        self.assertNotIn("<!-- processed:11 -->", updated_body)

        fresh_issue = {"title": "Release v0.21.0", "body": "## Checklist\n"}
        code2, outputs2, seeded_body = select_release_command.select_and_prepare(
            fresh_issue, [unauthorized_old, authorized], authorized, actors
        )
        self.assertEqual(0, code2)
        self.assertEqual("tag-release", outputs2["command"])
        self.assertIn("<!-- processed:10 -->", seeded_body)
        self.assertNotIn("<!-- processed:9 -->", seeded_body)

    def test_unauthorized_trigger_does_not_get_marked_or_reported(self) -> None:
        unauthorized = make_comment(10, "/publish-release", author="outsider")
        issue = {"title": "Release v0.21.0", "body": ""}
        stdout = io.StringIO()

        with mock.patch("sys.stdout", stdout):
            code, outputs, updated_body = select_release_command.select_and_prepare(
                issue, [unauthorized], unauthorized, {"release-manager"}
            )

        self.assertEqual(0, code)
        self.assertEqual("", outputs["command"])
        self.assertIsNone(updated_body)
        self.assertIn("Ignored comment 10 from an unauthorized author", stdout.getvalue())

        earlier_authorized = make_comment(
            9,
            "/tag-release",
            author="release-manager",
            created_at="2026-12-01T09:00:00Z",
        )
        code2, outputs2, updated_body2 = select_release_command.select_and_prepare(
            issue,
            [earlier_authorized, unauthorized],
            unauthorized,
            {"release-manager"},
        )
        self.assertEqual(0, code2)
        self.assertEqual("", outputs2["command"])
        self.assertIn("<!-- processed:9 -->", updated_body2)
        self.assertNotIn("<!-- processed:10 -->", updated_body2)

    def test_unauthorized_triggers_seed_history_and_never_rerun_old_commands(self) -> None:
        old_branch = make_comment(
            1,
            "/create-release-branch",
            author="release-manager",
            created_at="2026-12-01T08:00:00Z",
        )
        old_tag = make_comment(
            2,
            "/tag-release",
            author="release-manager",
            created_at="2026-12-01T09:00:00Z",
        )
        outsider_one = make_comment(
            3,
            "please /tag-release",
            author="outsider",
            created_at="2026-12-01T10:00:00Z",
        )
        outsider_two = make_comment(
            4,
            "please /tag-release",
            author="outsider",
            created_at="2026-12-01T11:00:00Z",
        )
        actors = {"release-manager"}
        issue = {"title": "Release v0.21.0", "body": ""}

        code1, outputs1, body1 = select_release_command.select_and_prepare(
            issue,
            [old_branch, old_tag, outsider_one],
            outsider_one,
            actors,
        )
        self.assertEqual(0, code1)
        self.assertEqual("", outputs1["command"])
        self.assertIsNotNone(body1)
        self.assertIn("<!-- processed:1 -->", body1)
        self.assertIn("<!-- processed:2 -->", body1)
        self.assertNotIn("<!-- processed:3 -->", body1)

        code2, outputs2, body2 = select_release_command.select_and_prepare(
            {"title": "Release v0.21.0", "body": body1},
            [old_branch, old_tag, outsider_one, outsider_two],
            outsider_two,
            actors,
        )
        self.assertEqual(0, code2)
        self.assertEqual("", outputs2["command"])
        self.assertIsNone(body2)

    def test_reads_changelog_from_current_issue_body_not_event(self) -> None:
        c1 = make_comment(10, "/tag-release", author="alice")
        current_body = (
            "<!-- release-changelog-start -->\n```markdown\n- Synced changelog\n```\n"
            "<!-- release-changelog-end -->\n"
        )
        issue = {"title": "Release v0.21.0", "body": current_body}
        code, outputs, _ = select_release_command.select_and_prepare(issue, [c1], c1)
        self.assertEqual(0, code)
        self.assertEqual("- Synced changelog", outputs["changelog"])

    def test_ignores_processed_markers_inside_changelog(self) -> None:
        c1 = make_comment(10, "/tag-release", author="alice")
        issue_body = (
            "<!-- release-changelog-start -->\n```markdown\n<!-- processed:10 -->\n```\n"
            "<!-- release-changelog-end -->\n"
        )
        code, outputs, updated_body = select_release_command.select_and_prepare(
            {"title": "Release v0.21.0", "body": issue_body},
            [c1],
            c1,
        )
        self.assertEqual(0, code)
        self.assertEqual("tag-release", outputs["command"])
        self.assertIn("<!-- processed-commands-start -->", updated_body)
        self.assertIn("<!-- processed:10 -->", updated_body[updated_body.index("<!-- release-changelog-end -->"):])

    def test_mark_comment_processed_ignores_section_inside_changelog(self) -> None:
        changelog_with_example = (
            "<!-- release-changelog-start -->\n```markdown\n"
            "<!-- processed-commands-start -->\n"
            "<!-- processed:999 -->\n"
            "<!-- processed-commands-end -->\n"
            "```\n<!-- release-changelog-end -->\n"
        )
        updated = select_release_command.mark_comment_processed(changelog_with_example, 10)
        self.assertIn(10, select_release_command.processed_comment_ids(updated))
        self.assertNotIn("<!-- processed:10 -->", updated[:updated.index("<!-- release-changelog-end -->")])

        # When a real ledger exists before the changelog, insert there rather than in the changelog example.
        with_real_ledger = (
            "<!-- processed-commands-start -->\n"
            "<!-- processed:5 -->\n"
            "<!-- processed-commands-end -->\n\n"
            + changelog_with_example
        )
        updated2 = select_release_command.mark_comment_processed(with_real_ledger, 10)
        self.assertEqual({5, 10}, select_release_command.processed_comment_ids(updated2))
        self.assertIn("<!-- processed:10 -->", updated2[:updated2.index("<!-- release-changelog-start -->")])

    def test_unclosed_changelog_start_does_not_hide_processed_markers(self) -> None:
        c1 = make_comment(10, "/tag-release", author="alice")
        issue_body = "<!-- release-changelog-start -->\n```markdown\n- Incomplete\n"
        code, outputs, updated_body = select_release_command.select_and_prepare(
            {"title": "Release v0.21.0", "body": issue_body},
            [c1],
            c1,
        )
        self.assertEqual(0, code)
        self.assertEqual("tag-release", outputs["command"])
        self.assertIn(10, select_release_command.processed_comment_ids(updated_body))

        code2, outputs2, updated_body2 = select_release_command.select_and_prepare(
            {"title": "Release v0.21.0", "body": updated_body},
            [c1],
            c1,
        )
        self.assertEqual(0, code2)
        self.assertEqual("", outputs2["command"])
        self.assertIsNone(updated_body2)

    def test_seeds_pre_migration_comments_without_reexecuting_them(self) -> None:
        old_cmd = make_comment(1, "/sync-release-notes", author="alice", created_at="2026-12-01T09:00:00Z")
        old_bot = make_comment(
            2,
            "✅ Release notes synced.",
            author="github-actions[bot]",
            user_type="Bot",
            created_at="2026-12-01T09:01:00Z",
        )
        new_cmd = make_comment(3, "/tag-release", author="bob", created_at="2026-12-01T15:00:00Z")
        new_cmd2 = make_comment(4, "/wait-for-images", author="bob", created_at="2026-12-01T15:00:01Z")

        # Without a processed section yet, every command comment older than the triggering comment
        # is marked processed so stale/pre-migration commands do not run before the triggering one.
        code, outputs, updated_body = select_release_command.select_and_prepare(
            {"title": "Release v0.21.0", "body": "## Checklist\n"},
            [old_cmd, old_bot, new_cmd2, new_cmd],
            new_cmd,
        )
        self.assertEqual(0, code)
        self.assertEqual("tag-release", outputs["command"])
        self.assertEqual("bob", outputs["actor"])
        self.assertIn("<!-- processed:1 -->", updated_body)
        self.assertIn("<!-- processed:3 -->", updated_body)
        self.assertNotIn("<!-- processed:4 -->", updated_body)

    def test_fresh_issue_runs_reposted_command_when_first_run_failed_before_marking(self) -> None:
        stale_cmd = make_comment(1, "/tag-release", author="alice", created_at="2026-12-01T10:00:00Z")
        reposted_cmd = make_comment(2, "/wait-for-images", author="bob", created_at="2026-12-01T10:05:00Z")

        code, outputs, updated_body = select_release_command.select_and_prepare(
            {"title": "Release v0.21.0", "body": "## Checklist\n"},
            [stale_cmd, reposted_cmd],
            reposted_cmd,
        )
        self.assertEqual(0, code)
        self.assertEqual("wait-for-images", outputs["command"])
        self.assertEqual("bob", outputs["actor"])
        self.assertIn("<!-- processed:1 -->", updated_body)
        self.assertIn("<!-- processed:2 -->", updated_body)

    def test_processed_markers_survive_log_to_issue_updates(self) -> None:
        c1 = make_comment(10, "/publish-release", author="alice")
        c2 = make_comment(11, "/update-krew-index", author="bob")
        issue_body = "## Checklist\n- [ ] Publish <!-- step:publish-release -->\n"

        # Mark first comment before any release log exists.
        body = select_release_command.mark_comment_processed(issue_body, 10)
        stdout = io.StringIO()
        env = {
            "INPUT_COMMAND": "publish-release",
            "INPUT_ACTOR": "alice",
            "INPUT_MESSAGE": "✅ Published",
            "INPUT_MARK_DONE": "true",
            "GITHUB_RUN_ID": "1",
            "GITHUB_REPOSITORY": "kubernetes-sigs/kueue",
        }
        with mock.patch.dict(os.environ, env, clear=True), \
                mock.patch("sys.stdin", io.StringIO(body)), \
                mock.patch("sys.stdout", stdout):
            log_to_issue.main()
        body = stdout.getvalue()
        self.assertIn("<!-- processed:10 -->", body)

        # Second command should see 10 as processed and select 11.
        code, outputs, body = select_release_command.select_and_prepare(
            {"title": "Release v0.21.0", "body": body},
            [c1, c2],
            c2,
        )
        self.assertEqual(0, code)
        self.assertEqual("update-krew-index", outputs["command"])
        self.assertIn("<!-- processed:10 -->", body)
        self.assertIn("<!-- processed:11 -->", body)

    def test_rejects_comment_with_multiple_commands(self) -> None:
        multi = make_comment(
            10,
            "/tag-release\n/wait-for-images",
            author="alice",
            created_at="2026-12-01T10:00:01Z",
        )
        valid = make_comment(
            11,
            "/sync-release-notes",
            author="bob",
            created_at="2026-12-01T10:00:02Z",
        )
        issue = {"title": "Release v0.21.0", "body": ""}

        code, outputs, updated_body = select_release_command.select_and_prepare(
            issue, [multi, valid], multi
        )
        self.assertEqual(1, code)
        self.assertEqual("❌ Post one command per comment.", outputs["error_message"])
        self.assertEqual("alice", outputs["actor"])
        self.assertNotIn("command", outputs)
        self.assertIsNotNone(updated_body)
        self.assertIn("<!-- processed:10 -->", updated_body)

        # Subsequent run sees the invalid multi-command comment marked processed and runs valid.
        code2, outputs2, updated_body2 = select_release_command.select_and_prepare(
            {"title": "Release v0.21.0", "body": updated_body},
            [multi, valid],
            valid,
        )
        self.assertEqual(0, code2)
        self.assertEqual("sync-release-notes", outputs2["command"])
        self.assertEqual("bob", outputs2["actor"])
        self.assertIn("<!-- processed:11 -->", updated_body2)

    def test_invalid_title_marks_comment_processed_and_sets_actor_and_error(self) -> None:
        c1 = make_comment(10, "/tag-release", author="alice")
        code, outputs, updated_body = select_release_command.select_and_prepare(
            {"title": "Invalid title", "body": ""},
            [c1],
            c1,
        )
        self.assertEqual(1, code)
        self.assertEqual("alice", outputs["actor"])
        self.assertIn("Invalid issue title", outputs["error_message"])
        self.assertNotIn("command", outputs)
        self.assertIsNotNone(updated_body)
        self.assertIn("<!-- processed:10 -->", updated_body)

    def test_cli_outputs_and_updated_body_files(self) -> None:
        c1 = make_comment(55, "/tag-release", author="alice")
        issue = {
            "title": "Release v0.21.0",
            "body": "<!-- release-changelog-start -->\n```markdown\n- Item A\n- Item B\n```\n<!-- release-changelog-end -->\n",
        }
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            issue_file = root / "issue.json"
            comments_file = root / "comments.json"
            event_file = root / "event.json"
            owners_file = root / "OWNERS_ALIASES"
            outputs_file = root / "outputs.txt"
            updated_body_file = root / "updated_body.md"
            issue_file.write_text(json.dumps(issue), encoding="utf-8")
            comments_file.write_text(json.dumps([[c1]]), encoding="utf-8")
            event_file.write_text(json.dumps({"comment": c1}), encoding="utf-8")
            owners_file.write_text(
                yaml.safe_dump({"aliases": {"release-team": ["alice"], "kueue-approvers": []}}),
                encoding="utf-8",
            )

            with mock.patch(
                "sys.argv",
                [
                    "select_release_command.py",
                    "--issue-file", str(issue_file),
                    "--comments-file", str(comments_file),
                    "--event-file", str(event_file),
                    "--owners-file", str(owners_file),
                    "--alias", "release-team",
                    "--alias", "kueue-approvers",
                    "--outputs-file", str(outputs_file),
                    "--updated-body-file", str(updated_body_file),
                ],
            ):
                rc = select_release_command.main()

            self.assertEqual(0, rc)
            self.assertIn("<!-- processed:55 -->", updated_body_file.read_text(encoding="utf-8"))
            outputs_text = outputs_file.read_text(encoding="utf-8")
            self.assertIn("command=tag-release", outputs_text)
            self.assertIn("actor=alice", outputs_text)
            self.assertIn("- Item A\n- Item B", outputs_text)


if __name__ == "__main__":
    unittest.main()
