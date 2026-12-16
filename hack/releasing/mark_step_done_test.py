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

import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

import yaml

from mark_step_done import LOG_MARKER_END, LOG_MARKER_START, mark_step_done
from select_release_command import COMMANDS

REPO_ROOT = Path(__file__).resolve().parents[2]
TEMPLATE_PATH = REPO_ROOT / ".github" / "ISSUE_TEMPLATE" / "NEW_RELEASE.md"
WORKFLOW_PATH = REPO_ROOT / ".github" / "workflows" / "release-utils.yml"


def template_markers() -> list[str]:
    return re.findall(r"<!-- step:([a-z-]+) -->", TEMPLATE_PATH.read_text())


def checked_lines(body: str) -> list[str]:
    return [line for line in body.splitlines() if "- [x]" in line]


def workflow_job_commands() -> set[str]:
    workflow = yaml.safe_load(WORKFLOW_PATH.read_text())
    job_commands: set[str] = set()
    for job_name, job in workflow["jobs"].items():
        if job_name == "authorize":
            continue
        job_commands.update(
            re.findall(r"needs\.authorize\.outputs\.command == '([a-z-]+)'", str(job.get("if", "")))
        )
    return job_commands


class MarkStepDoneTest(unittest.TestCase):
    def test_template_markers_are_unique(self) -> None:
        markers = template_markers()
        self.assertEqual(len(markers), len(set(markers)))

    def test_template_markers_match_workflow_or_manual_commands(self) -> None:
        workflow = yaml.safe_load(WORKFLOW_PATH.read_text())
        authorize_if = str(workflow["jobs"]["authorize"].get("if", ""))
        job_commands = workflow_job_commands()
        for command in COMMANDS:
            with self.subTest(command=command):
                self.assertIn(f"'/{command}'", authorize_if)
                self.assertIn(command, job_commands)

        commands = set(COMMANDS) & job_commands
        for script in (REPO_ROOT / "hack/releasing").glob("*.sh"):
            commands.update(re.findall(r'(?:mark_step_done\.py|\$\{MARK_STEP_DONE_PY\})" ([a-z-]+)',
                                       script.read_text()))
        markers = template_markers()
        self.assertTrue(markers)
        # A marker that matches no command (typo, renamed or removed command)
        # would silently never be checked.
        self.assertLessEqual(set(markers), commands)

    def test_checks_only_the_items_of_the_command(self) -> None:
        template = TEMPLATE_PATH.read_text()
        for command in template_markers():
            with self.subTest(command):
                marker = f"<!-- step:{command} -->"
                want = [line.replace("- [ ]", "- [x]", 1) for line in template.splitlines() if marker in line]
                got = checked_lines(mark_step_done(template, command))
                # Exactly the lines tagged with this command's marker are checked, nothing else.
                self.assertEqual(got, want)

    def test_wait_for_prod_images_checks_promote_parent_when_siblings_done(self) -> None:
        template = TEMPLATE_PATH.read_text()
        # With sibling sub-steps still unchecked, only the step itself is checked.
        only_leaf = checked_lines(mark_step_done(template, "wait-for-prod-images"))
        self.assertEqual(len(only_leaf), 1)
        self.assertIn("`/wait-for-prod-images`", only_leaf[0])

        # Once all sibling sub-steps under [8.2] are checked, [8.2] is auto-checked.
        body = mark_step_done(template, "promote-pull")
        body = body.replace(
            "- [ ] **[8.2.2]**",
            "- [x] **[8.2.2]**",
            1,
        )
        lines = checked_lines(mark_step_done(body, "wait-for-prod-images"))
        self.assertTrue(any("Promote images and Helm Charts to production:" in line for line in lines))
        self.assertTrue(any("`/wait-for-prod-images`" in line for line in lines))
        # Parent [8] stays unchecked while [8.1] is still unchecked.
        self.assertFalse(any("**[8]**" in line for line in lines))

        # Completing [8.1] afterwards auto-checks [8] as well.
        all_eight = checked_lines(mark_step_done(mark_step_done(body, "wait-for-prod-images"), "create-draft-release"))
        self.assertTrue(any("**[8]**" in line for line in all_eight))

    def test_release_log_is_not_changed(self) -> None:
        template = TEMPLATE_PATH.read_text()
        log = (
            f"{LOG_MARKER_START}\n"
            "- [ ] copied text <!-- step:tag-release -->\n"
            f"{LOG_MARKER_END}"
        )
        marked = mark_step_done(f"{template}\n{log}", "tag-release")
        self.assertTrue(marked.endswith(log))
        self.assertEqual(len(checked_lines(marked)), 1)

    def test_issue_from_older_template_is_not_changed(self) -> None:
        old_template = re.sub(r" <!-- step:[a-z-]+ -->", "", TEMPLATE_PATH.read_text())
        self.assertEqual(mark_step_done(old_template, "tag-release"), old_template)

    def test_changelog_section_is_not_changed(self) -> None:
        body = (
            "- [ ] **[6]** Tag <!-- step:tag-release -->\n"
            "\n## Changelog\n"
            "- [ ] Example bullet <!-- step:tag-release -->\n"
        )
        updated = mark_step_done(body, "tag-release")
        self.assertIn("- [x] **[6]** Tag <!-- step:tag-release -->", updated)
        self.assertIn("- [ ] Example bullet <!-- step:tag-release -->", updated)

    def test_parent_rollup_heading_reset_already_checked_leaf_and_three_levels(self) -> None:
        # Heading resets indent stack so an indented checklist item under a new heading does not
        # roll up into a checkbox above the heading.
        heading_body = (
            "- [ ] **[1]** Outer parent\n"
            "### Section break\n"
            "  - [ ] **[2]** Item under heading <!-- step:tag-release -->\n"
        )
        heading_marked = mark_step_done(heading_body, "tag-release")
        self.assertIn("- [ ] **[1]** Outer parent", heading_marked)
        self.assertIn("  - [x] **[2]** Item under heading <!-- step:tag-release -->", heading_marked)

        # Already-checked leaf still triggers parent rollup when its siblings are also checked.
        already_checked = (
            "- [ ] **[5]** Parent:\n"
            "  - [x] **[5.1]** Leaf A <!-- step:prepare-pull-release -->\n"
            "  - [x] **[5.2]** Leaf B\n"
        )
        rolled = mark_step_done(already_checked, "prepare-pull-release")
        self.assertIn("- [x] **[5]** Parent:", rolled)

        # 3-level [14] parent rollup on the real release template.
        body = TEMPLATE_PATH.read_text()
        for marker in ("create-devel-tag", "create-milestone", "milestone-pull"):
            body = mark_step_done(body, marker)
        body = body.replace("- [ ] **[14.2.3]**", "- [x] **[14.2.3]**", 1).replace(
            "- [ ] **[14.3.2]**", "- [x] **[14.3.2]**", 1
        )
        # Marking [14.3.1] (ci-pull) completes [14.3], [14.2] (already all done), and [14].
        body = mark_step_done(body, "milestone-pull")
        self.assertIn("- [x] **[14.2]**", body)
        self.assertIn("- [ ] **[14]**", body)
        final_14 = mark_step_done(body, "ci-pull")
        self.assertIn("- [x] **[14.3]**", final_14)
        self.assertIn("- [x] **[14]**", final_14)


class CommandLineTest(unittest.TestCase):
    def test_standalone_helper_marks_step_without_adding_a_log(self) -> None:
        template = TEMPLATE_PATH.read_text()
        log = f"{LOG_MARKER_START}\nexisting log\n{LOG_MARKER_END}\n"
        cases = {
            "new release issue": (template, "prepare-pull-release"),
            "existing release log": (template + log, "prepare-pull-main"),
            "already completed step": (mark_step_done(template, "ci-pull"), "ci-pull"),
            "older template": ("- [ ] Run prepare_pull.sh\n", "prepare-pull-release"),
            "unknown step": (template, "unknown-step"),
        }
        with tempfile.TemporaryDirectory() as directory:
            helper = Path(directory) / "mark_step_done.py"
            helper.write_text((REPO_ROOT / "hack/releasing/mark_step_done.py").read_text())
            for name, (body, command) in cases.items():
                with self.subTest(name=name):
                    result = subprocess.run(
                        [sys.executable, "-I", str(helper), command],
                        input=body, capture_output=True, text=True, check=False, cwd=directory,
                    )
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(result.stdout, mark_step_done(body, command))
                    self.assertEqual(result.stderr, "")


if __name__ == "__main__":
    unittest.main()
