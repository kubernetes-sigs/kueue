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

"""Exercise PR submission and issue updates without preparing branches or contacting GitHub."""

import json
import os
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
TEMPLATE = (REPO_ROOT / ".github/ISSUE_TEMPLATE/NEW_RELEASE.md").read_text()


class ManualReleaseSubmissionTest(unittest.TestCase):
    def test_submission_and_checklist_control_flow(self):
        harness = '''
set -o errexit
set -o nounset
set -o pipefail
function prepare_local_branch() { printf '["prepare"]\\n' >> "$GH_CALLS"; }
function git() {
  case "$1" in
    checkout|branch) ;;
    *) printf '["git", "%s"]\\n' "$1" >> "$GH_CALLS"; return "$PUSH_STATUS" ;;
  esac
}
function gh() { "$TEST_PYTHON" "$GH_STUB" "$@"; }
function make_pr() { gh pr create; }
'''
        scripts = {
            "prepare all": ("prepare_pull.sh", 'if [[ "$TARGET" == "all"', "all",
                            {"prepare-pull-release", "prepare-pull-main"}, True),
            "prepare release": ("prepare_pull.sh", 'if [[ "$TARGET" == "all"', "release",
                                {"prepare-pull-release"}, True),
            "prepare main": ("prepare_pull.sh", 'if [[ "$TARGET" == "all"', "main",
                             {"prepare-pull-main"}, True),
            "promote": ("promote_pull.sh", 'K8S_IO_BRANCH="', "", {"promote-pull"}, True),
            "CI": ("ci_pull.sh", 'CI_BRANCH="', "", {"ci-pull"}, True),
        }
        prepared = ["prepare", "submit"]
        submitted = prepared + ["git push", "pr create", "pr list", "issue edit"]
        prepare_submitted = prepared + ["pr list", "git push", "pr create", "pr list", "issue edit"]
        prepare_only_cases = {
            "existing PR overwritten",
            "existing PR overwritten (uppercase)",
            "existing PR reused without push",
            "existing PR reused (case-insensitive owner)",
            "existing PR aborted",
            "existing PR default aborted",
            "existing PR unchanged issue body skips edit",
            "other contributor PR not reused",
        }
        from mark_step_done import mark_step_done
        already_linked_body = mark_step_done(
            mark_step_done(
                TEMPLATE
                .replace("<!-- PREPARE_PULL_RELEASE -->", "#42")
                .replace("<!-- PREPARE_PULL_MAIN -->", "#42"),
                "prepare-pull-release",
            ),
            "prepare-pull-main",
        )
        cases = {
            "confirmed": ({}, "y\ny\n", 0, submitted, True),
            "uppercase confirmation": ({}, "Y\nY\n", 0, submitted, True),
            "declined": ({}, "n\n", 1, prepared, False),
            "uppercase decline": ({}, "N\n", 1, prepared, False),
            "default answer": ({}, "\n", 1, prepared, False),
            "invalid answer": ({}, "yes\n", 1, prepared, False),
            "closed stdin": ({}, "", 1, prepared, False),
            "push failed": ({"PUSH_STATUS": "1"}, "y\n", 1, prepared + ["git push"], False),
            "PR creation failed": ({"CREATE_STATUS": "1"}, "y\n", 1, prepared + ["git push", "pr create"], False),
            "dry run": ({"DRY_RUN": "1"}, "", 0, ["prepare"], False),
            "PR not found": ({"NO_PR": "1"}, "y\ny\n", 0, submitted[:-1], False),
            "existing PR overwritten": (
                {"EXISTING_PR": "1"},
                "o\no\n",
                0,
                prepared + ["pr list", "git push", "issue edit"],
                True,
            ),
            "existing PR overwritten (uppercase)": (
                {"EXISTING_PR": "1"},
                "O\nO\n",
                0,
                prepared + ["pr list", "git push", "issue edit"],
                True,
            ),
            "existing PR reused without push": (
                {"EXISTING_PR": "1"},
                "r\nr\n",
                0,
                prepared + ["pr list", "issue edit"],
                True,
            ),
            "existing PR reused (case-insensitive owner)": (
                {"EXISTING_PR": "1", "EXISTING_PR_OWNER": "Release-Test"},
                "R\nR\n",
                0,
                prepared + ["pr list", "issue edit"],
                True,
            ),
            "existing PR aborted": (
                {"EXISTING_PR": "1"},
                "a\n",
                1,
                prepared + ["pr list"],
                False,
            ),
            "existing PR default aborted": (
                {"EXISTING_PR": "1"},
                "\n",
                1,
                prepared + ["pr list"],
                False,
            ),
            "existing PR unchanged issue body skips edit": (
                {"EXISTING_PR": "1", "RELEASE_ISSUE_BODY": already_linked_body},
                "r\nr\n",
                0,
                prepared + ["pr list"],
                False,
            ),
            "other contributor PR not reused": (
                {"OTHER_PR_OWNER": "someone-else"},
                "y\ny\n",
                0,
                prepare_submitted,
                True,
            ),
        }
        for script_case, (script_name, start, target, want_steps, refreshes_body) in scripts.items():
            phases = 2 if target == "all" else 1
            source = (REPO_ROOT / "hack/releasing" / script_name).read_text()
            match = re.search(r"^function push_and_create_pr\(\) \{.*?^\}",
                              source, re.MULTILINE | re.DOTALL)
            self.assertIsNotNone(match, f"push_and_create_pr not found in {script_name}")
            push_function = match.group().replace("{\n", '{\n  printf \'["submit"]\\n\' >> "$GH_CALLS"\n', 1)
            script = push_function + "\n" + source[source.index(start):]
            if script_name == "prepare_pull.sh":
                # Keep the real initialization, cleanup and main phases in source order.
                # Only branch preparation is mocked, since it changes tracked files.
                script = source[source.index("clean_branches=()"):]
                script = script.replace(match.group(), push_function, 1)
                prepare_function = '''function prepare_local_branch() {
  printf '["prepare"]\\n' >> "$GH_CALLS"
  printf 'raise SystemExit("old release helper has no checklist CLI")\\n' > "$REPO_ROOT/hack/releasing/mark_step_done.py"
}'''
                script = re.sub(r"^function prepare_local_branch\(\) \{.*?^\}", lambda _: prepare_function,
                                script, count=1, flags=re.MULTILINE | re.DOTALL)
            for name, (env, answers, want_status, want_calls, want_edit) in cases.items():
                if script_name != "prepare_pull.sh" and name in prepare_only_cases:
                    continue
                case_calls = want_calls
                if script_name == "prepare_pull.sh" and "submit" in want_calls and name not in prepare_only_cases:
                    idx = want_calls.index("submit") + 1
                    case_calls = want_calls[:idx] + ["pr list"] + want_calls[idx:]
                with self.subTest(script=script_case, case=name), tempfile.TemporaryDirectory() as directory:
                    root = Path(directory)
                    helper = root / "hack/releasing/mark_step_done.py"
                    helper.parent.mkdir(parents=True)
                    helper.write_text((REPO_ROOT / "hack/releasing/mark_step_done.py").read_text())
                    calls = root / "calls.jsonl"
                    created_heads = root / "created_heads.txt"
                    issue_body_file = root / "issue_body.md"
                    issue_body_file.write_text(env.get("RELEASE_ISSUE_BODY", TEMPLATE))
                    gh = root / "gh.py"
                    gh.write_text('''
import json
import os
import sys
from pathlib import Path

args = sys.argv[1:]
if args[:2] == ["issue", "edit"] and "--body-file" in args:
    index = args.index("--body-file") + 1
    if args[index] == "-":
        args[index] = sys.stdin.read()
    Path(os.environ["ISSUE_BODY_FILE"]).write_text(args[index])
with Path(os.environ["GH_CALLS"]).open("a") as calls:
    calls.write(json.dumps(args) + "\\n")
created_path = Path(os.environ["GH_CREATED_HEADS"])
if args[:2] == ["issue", "view"]:
    print(json.dumps({"body": Path(os.environ["ISSUE_BODY_FILE"]).read_text()}))
if args[:2] == ["pr", "create"]:
    status = int(os.environ["CREATE_STATUS"])
    if status == 0 and "--head" in args:
        head_arg = args[args.index("--head") + 1]
        branch = head_arg.split(":", 1)[1] if ":" in head_arg else head_arg
        with created_path.open("a") as fh:
            fh.write(branch + "\\n")
    sys.exit(status)
if args[:2] == ["pr", "list"]:
    if "--json" in args:
        head = args[args.index("--head") + 1] if "--head" in args else ""
        assert ":" not in head, f"gh pr list --head does not accept owner:branch syntax: {head!r}"
        created = set(created_path.read_text().splitlines()) if created_path.exists() else set()
        prs = []
        if os.environ.get("OTHER_PR_OWNER"):
            prs.append({
                "number": 99,
                "headRepositoryOwner": {"login": os.environ["OTHER_PR_OWNER"]},
                "headRefName": head,
            })
        if not os.environ.get("NO_PR") and (os.environ.get("EXISTING_PR") or head in created):
            prs.append({
                "number": 42,
                "headRepositoryOwner": {"login": os.environ.get("EXISTING_PR_OWNER") or os.environ["GITHUB_USER"]},
                "headRefName": head,
            })
        print(json.dumps(prs))
    elif not os.environ.get("NO_PR"):
        for title in ("Prepare release v0.20.0", "Update main with the latest v0.20.0",
                      "Kueue: Promote v0.20.0", "Kueue: CI for 0.20"):
            print("42\\t" + title)
''')
                    test_env = {
                        **os.environ,
                        "REPO_ROOT": str(root),
                        "KUBERNETES_SIGS_KUEUE_PATH": str(REPO_ROOT),
                        "RELEASE_ISSUE_BODY": TEMPLATE,
                        "RELEASE_ISSUE_NUMBER": "1",
                        "RELEASE_ISSUE_NAME": "Release v0.20.0",
                        "RELEASE_VERSION": "v0.20.0",
                        "RELEASE_BRANCH": "release-0.20",
                        "MAJOR_MINOR": "0.20",
                        "TARGET": target,
                        "MAIN_REPO_ORG": "kubernetes-sigs",
                        "MAIN_REPO_NAME": "kueue",
                        "KUBERNETES_SIGS_KUEUE_MAIN_REPO_ORG": "kubernetes-sigs",
                        "KUBERNETES_SIGS_KUEUE_MAIN_REPO_NAME": "kueue",
                        "KUBERNETES_SIGS_KUEUE_MAIN_REPO": "kubernetes-sigs/kueue",
                        "KUBERNETES_TEST_INFRA_MAIN_REPO_ORG": "kubernetes",
                        "KUBERNETES_TEST_INFRA_MAIN_REPO_NAME": "test-infra",
                        "KUBERNETES_K8S_IO_MAIN_REPO": "kubernetes/k8s.io",
                        "GITHUB_USER": "release-test",
                        "FORK_REMOTE": "origin",
                        "KUBERNETES_TEST_INFRA_FORK_REMOTE": "origin",
                        "KUBERNETES_K8S_IO_FORK_REMOTE": "origin",
                        "DRY_RUN": "",
                        "PUSH_STATUS": "0",
                        "CREATE_STATUS": "0",
                        "NO_PR": "",
                        "EXISTING_PR": "",
                        "OTHER_PR_OWNER": "",
                        "ISSUE_BODY_FILE": str(issue_body_file),
                        "GH_CALLS": str(calls),
                        "GH_CREATED_HEADS": str(created_heads),
                        "GH_STUB": str(gh),
                        "TEST_PYTHON": sys.executable,
                        "STARTING_BRANCH": "main",
                        **env,
                    }
                    result = subprocess.run(["bash", "-c", harness + script],
                                            env=test_env, cwd=root, input=answers,
                                            capture_output=True, text=True, check=False)
                    self.assertEqual(result.returncode, want_status, result.stdout + result.stderr)
                    self.assertEqual(result.stdout.count("Skipping git push"),
                                     phases if test_env["DRY_RUN"] else 0)
                    if name in {
                        "existing PR overwritten",
                        "existing PR overwritten (uppercase)",
                        "existing PR reused without push",
                        "existing PR reused (case-insensitive owner)",
                        "existing PR unchanged issue body skips edit",
                    }:
                        self.assertIn(
                            "+++ Reusing existing open PR #42 (https://github.com/kubernetes-sigs/kueue/pull/42)",
                            result.stdout,
                        )
                    if script_name == "prepare_pull.sh" and not test_env["DRY_RUN"] and not test_env["EXISTING_PR"]:
                        self.assertIn("git push origin -f ", result.stdout)
                    recorded = [json.loads(line) for line in calls.read_text().splitlines()] if calls.exists() else []
                    phase_calls = list(case_calls)
                    if refreshes_body and want_edit:
                        edit_index = phase_calls.index("issue edit")
                        phase_calls.insert(edit_index, "issue view")
                    elif refreshes_body and name == "existing PR unchanged issue body skips edit":
                        phase_calls.append("issue view")
                    expected_calls = phase_calls * phases if want_status == 0 else phase_calls
                    self.assertEqual([" ".join(args[:2]) for args in recorded], expected_calls)
                    edits = [args for args in recorded if args[:2] == ["issue", "edit"]]
                    self.assertEqual(bool(edits), want_edit, recorded)
                    if want_edit:
                        for index, args in enumerate(edits):
                            body = args[args.index("--body-file") + 1]
                            checked = set(re.findall(r"- \[x\][^\n]*<!-- step:([a-z-]+) -->", body))
                            steps = {"prepare-pull-release"} if phases == 2 and index == 0 else want_steps
                            self.assertEqual(checked, steps)
                            self.assertIsNone(re.search(r"- \[x\] (?:\*\*\[[0-9.]+\]\*\* )?Wait for", body))
                            if name == "other contributor PR not reused":
                                self.assertIn("#42", body)
                                self.assertNotIn("#99", body)

    def test_milestone_and_release_notes_update_only_the_completed_step(self):
        milestone = (REPO_ROOT / "hack/releasing/milestone_pull.sh").read_text()
        update_function = re.search(r"^function update_release_issue\(\) \{.*?^\}",
                                    milestone, re.MULTILINE | re.DOTALL).group()
        notes = (REPO_ROOT / "hack/releasing/sync-notes.sh").read_text()
        notes_phase = notes[notes.index('read -p "+++ Do you want to update release issue?'):]
        phases = {
            "milestone-pull": update_function + '\nupdate_release_issue owner/repo kubernetes/test-infra https://github.com/kubernetes/test-infra/pull/42\n',
            "sync-release-notes": notes_phase,
        }
        log = "\n<!-- release-log-start -->\nexisting release log\n<!-- release-log-end -->\n"
        cases = {
            "success": (TEMPLATE + log, "y\n", True, True),
            "older template": (re.sub(r" <!-- step:[a-z-]+ -->", "", TEMPLATE) + log,
                               "y\n", True, False),
            "declined": (TEMPLATE + log, "n\n", False, False),
            "closed stdin": (TEMPLATE + log, "", False, False),
        }
        for command, phase in phases.items():
            for name, (body, answer, want_success, want_checked) in cases.items():
                # milestone's confirmation is covered by milestone_pull_test.sh;
                # update_release_issue is called only after PR creation.
                if command == "milestone-pull" and name in {"declined", "closed stdin"}:
                    continue
                with self.subTest(command=command, case=name), tempfile.TemporaryDirectory() as directory:
                    root = Path(directory)
                    gh = root / "gh.py"
                    updated_body = root / "updated.txt"
                    changelog = root / "changelog.md"
                    changelog.write_text("- New release note\n")
                    gh.write_text('''
import json
import os
import sys
from pathlib import Path

args = sys.argv[1:]
if args[:2] == ["issue", "list"]:
    print("1\\tRelease v0.20.0")
elif args[:2] == ["issue", "view"]:
    print(json.dumps({"body": os.environ["TEST_ISSUE_BODY"]}))
elif args[:2] == ["issue", "edit"]:
    assert args[args.index("--body-file") + 1] == "-", args
    Path(os.environ["UPDATED_BODY"]).write_text(sys.stdin.read())
else:
    raise AssertionError(args)
''')
                    env = {
                        **os.environ,
                        "REPO_ROOT": str(REPO_ROOT),
                        "KUBERNETES_SIGS_KUEUE_PATH": str(REPO_ROOT),
                        "RELEASE_ISSUE_NUMBER": "1",
                        "RELEASE_ISSUE_NAME": "Release v0.20.0",
                        "RELEASE_VERSION": "v0.20.0",
                        "MAIN_REPO_ORG": "owner",
                        "MAIN_REPO_NAME": "repo",
                        "PREVIOUS_VERSION": "v0.19.0",
                        "FINAL_CHANGELOG_FILE": str(changelog),
                        "TEST_ISSUE_BODY": body,
                        "UPDATED_BODY": str(updated_body),
                        "GH_STUB": str(gh),
                        "TEST_PYTHON": sys.executable,
                    }
                    harness = '''
set -o errexit
set -o nounset
set -o pipefail
function gh() { "$TEST_PYTHON" "$GH_STUB" "$@"; }
'''
                    result = subprocess.run(["bash", "-c", harness + phase], env=env, cwd=root,
                                            input=answer, capture_output=True, text=True, check=False)
                    self.assertEqual(result.returncode == 0, want_success, result.stdout + result.stderr)
                    self.assertEqual(updated_body.exists(), want_success)
                    if want_success:
                        updated = updated_body.read_text()
                        checked = set(re.findall(r"- \[x\][^\n]*<!-- step:([a-z-]+) -->", updated))
                        self.assertEqual(checked, {command} if want_checked else set())
                        self.assertTrue(updated.endswith(log.rstrip("\n")))
                        self.assertIsNone(re.search(r"- \[x\] (?:\*\*\[[0-9.]+\]\*\* )?Wait for", updated))
                        if command == "sync-release-notes":
                            self.assertIn("- New release note", updated)


if __name__ == "__main__":
    unittest.main()
