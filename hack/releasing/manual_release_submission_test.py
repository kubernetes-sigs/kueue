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

from __future__ import annotations

from dataclasses import dataclass, field
import json
import os
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

from mark_step_done import mark_step_done

REPO_ROOT = Path(__file__).resolve().parents[2]
TEMPLATE = (REPO_ROOT / ".github/ISSUE_TEMPLATE/NEW_RELEASE.md").read_text()

ALL_SCRIPTS = frozenset({"prepare_pull.sh", "promote_pull.sh", "ci_pull.sh"})
PREPARE_ONLY = frozenset({"prepare_pull.sh"})
REUSE_PR_MSG = "+++ Reusing existing open PR #42 (https://github.com/kubernetes-sigs/kueue/pull/42)"


@dataclass(frozen=True)
class ScriptTarget:
    script_name: str
    start_marker: str
    target: str

    want_steps: frozenset[str]
    want_heads: tuple[tuple[str, str], ...] = ()


@dataclass(frozen=True)
class SubmissionCase:
    env: dict[str, str] = field(default_factory=dict)
    answers: str = ""
    scripts: frozenset[str] = ALL_SCRIPTS

    want_status: int = 0
    want_calls: tuple[str, ...] = ()
    want_prepare_calls: tuple[str, ...] | None = None
    want_edit: bool = False
    want_stdout: tuple[str, ...] = ()
    want_stderr: tuple[str, ...] = ()
    want_body_contains: tuple[str, ...] = ()
    want_body_excludes: tuple[str, ...] = ()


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
            "prepare all": ScriptTarget(
                script_name="prepare_pull.sh",
                start_marker='if [[ "$TARGET" == "all"',
                target="all",
                want_steps=frozenset({"prepare-pull-release", "prepare-pull-main"}),
                want_heads=(
                    ("release-0.20", "prepare-release-v0.20.0"),
                    ("main", "update-main-with-latest-v0.20.0"),
                ),
            ),
            "prepare release": ScriptTarget(
                script_name="prepare_pull.sh",
                start_marker='if [[ "$TARGET" == "all"',
                target="release",
                want_steps=frozenset({"prepare-pull-release"}),
                want_heads=(("release-0.20", "prepare-release-v0.20.0"),),
            ),
            "prepare main": ScriptTarget(
                script_name="prepare_pull.sh",
                start_marker='if [[ "$TARGET" == "all"',
                target="main",
                want_steps=frozenset({"prepare-pull-main"}),
                want_heads=(("main", "update-main-with-latest-v0.20.0"),),
            ),
            "promote": ScriptTarget(
                script_name="promote_pull.sh",
                start_marker='K8S_IO_BRANCH="',
                target="",
                want_steps=frozenset({"promote-pull"}),
            ),
            "CI": ScriptTarget(
                script_name="ci_pull.sh",
                start_marker='CI_BRANCH="',
                target="",
                want_steps=frozenset({"ci-pull"}),
            ),
        }
        prepared = ("prepare", "submit")
        prepare_checked = prepared + ("pr list",)
        submitted = prepared + ("git push", "pr create", "pr list", "issue view", "issue edit")
        prepare_submitted = prepare_checked + ("git push", "pr create", "pr list", "issue view", "issue edit")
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
            "confirmed": SubmissionCase(
                answers="y\ny\n",
                want_calls=submitted,
                want_prepare_calls=prepare_submitted,
                want_edit=True,
            ),
            "uppercase confirmation": SubmissionCase(
                answers="Y\nY\n",
                want_calls=submitted,
                want_prepare_calls=prepare_submitted,
                want_edit=True,
            ),
            "declined": SubmissionCase(
                answers="n\n",
                want_status=1,
                want_calls=prepared,
                want_prepare_calls=prepare_checked,
            ),
            "uppercase decline": SubmissionCase(
                answers="N\n",
                want_status=1,
                want_calls=prepared,
                want_prepare_calls=prepare_checked,
            ),
            "default answer": SubmissionCase(
                answers="\n",
                want_status=1,
                want_calls=prepared,
                want_prepare_calls=prepare_checked,
            ),
            "invalid answer": SubmissionCase(
                answers="yes\n",
                want_status=1,
                want_calls=prepared,
                want_prepare_calls=prepare_checked,
            ),
            "closed stdin": SubmissionCase(
                answers="",
                want_status=1,
                want_calls=prepared,
                want_prepare_calls=prepare_checked,
            ),
            "push failed": SubmissionCase(
                env={"PUSH_STATUS": "1"},
                answers="y\n",
                want_status=1,
                want_calls=prepared + ("git push",),
                want_prepare_calls=prepare_checked + ("git push",),
            ),
            "PR creation failed": SubmissionCase(
                env={"CREATE_STATUS": "1"},
                answers="y\n",
                want_status=1,
                want_calls=prepared + ("git push", "pr create"),
                want_prepare_calls=prepare_checked + ("git push", "pr create"),
            ),
            "dry run": SubmissionCase(
                env={"DRY_RUN": "1"},
                want_calls=("prepare",),
            ),
            "PR not found": SubmissionCase(
                env={"NO_PR": "1"},
                answers="y\ny\n",
                want_calls=prepared + ("git push", "pr create", "pr list"),
                want_prepare_calls=prepare_checked + ("git push", "pr create", "pr list"),
            ),
            "existing PR overwritten": SubmissionCase(
                env={"EXISTING_PR": "1"},
                answers="o\no\n",
                scripts=PREPARE_ONLY,
                want_calls=prepare_checked + ("git push", "pr list", "issue view", "issue edit"),
                want_edit=True,
                want_stdout=(REUSE_PR_MSG,),
            ),
            "existing PR overwritten (uppercase)": SubmissionCase(
                env={"EXISTING_PR": "1"},
                answers="O\nO\n",
                scripts=PREPARE_ONLY,
                want_calls=prepare_checked + ("git push", "pr list", "issue view", "issue edit"),
                want_edit=True,
                want_stdout=(REUSE_PR_MSG,),
            ),
            "existing PR reused without push": SubmissionCase(
                env={"EXISTING_PR": "1"},
                answers="r\nr\n",
                scripts=PREPARE_ONLY,
                want_calls=prepare_checked + ("pr list", "issue view", "issue edit"),
                want_edit=True,
                want_stdout=(REUSE_PR_MSG,),
            ),
            "existing PR reused (case-insensitive owner)": SubmissionCase(
                env={"EXISTING_PR": "1", "EXISTING_PR_OWNER": "Release-Test"},
                answers="R\nR\n",
                scripts=PREPARE_ONLY,
                want_calls=prepare_checked + ("pr list", "issue view", "issue edit"),
                want_edit=True,
                want_stdout=(REUSE_PR_MSG,),
            ),
            "existing PR aborted": SubmissionCase(
                env={"EXISTING_PR": "1"},
                answers="a\n",
                scripts=PREPARE_ONLY,
                want_status=1,
                want_calls=prepare_checked,
            ),
            "existing PR default aborted": SubmissionCase(
                env={"EXISTING_PR": "1"},
                answers="\n",
                scripts=PREPARE_ONLY,
                want_status=1,
                want_calls=prepare_checked,
            ),
            "existing PR unchanged issue body skips edit": SubmissionCase(
                env={"EXISTING_PR": "1", "RELEASE_ISSUE_BODY": already_linked_body},
                answers="r\nr\n",
                scripts=PREPARE_ONLY,
                want_calls=prepare_checked + ("pr list", "issue view"),
                want_stdout=(REUSE_PR_MSG,),
            ),
            "other contributor PR not reused": SubmissionCase(
                env={"OTHER_PR_OWNER": "someone-else"},
                answers="y\ny\n",
                scripts=PREPARE_ONLY,
                want_calls=prepare_submitted,
                want_edit=True,
                want_body_contains=("#42",),
                want_body_excludes=("#99",),
            ),
            "deleted fork PR ignored": SubmissionCase(
                env={"DELETED_FORK_PR": "1", "EXISTING_PR": "1"},
                answers="r\nr\n",
                scripts=PREPARE_ONLY,
                want_calls=prepare_checked + ("pr list", "issue view", "issue edit"),
                want_edit=True,
                want_stdout=(REUSE_PR_MSG,),
                want_body_contains=("#42",),
                want_body_excludes=("#98",),
            ),
            "PR list failed": SubmissionCase(
                env={"LIST_STATUS": "1"},
                answers="y\n",
                scripts=PREPARE_ONLY,
                want_status=1,
                want_calls=prepare_checked,
                want_stderr=("gh pr list error: auth/network failed",),
            ),
        }
        for script_case, target_cfg in scripts.items():
            script_name = target_cfg.script_name
            phases = 2 if target_cfg.target == "all" else 1
            source = (REPO_ROOT / "hack/releasing" / script_name).read_text()
            match = re.search(r"^function push_and_create_pr\(\) \{.*?^\}",
                              source, re.MULTILINE | re.DOTALL)
            self.assertIsNotNone(match, f"push_and_create_pr not found in {script_name}")
            push_function = match.group().replace("{\n", '{\n  printf \'["submit"]\\n\' >> "$GH_CALLS"\n', 1)
            script = push_function + "\n" + source[source.index(target_cfg.start_marker):]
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
            for name, case in cases.items():
                if script_name not in case.scripts:
                    continue
                phase_calls = list(
                    case.want_prepare_calls
                    if script_name == "prepare_pull.sh" and case.want_prepare_calls is not None
                    else case.want_calls
                )
                with self.subTest(script=script_case, case=name), tempfile.TemporaryDirectory() as directory:
                    root = Path(directory)
                    helper = root / "hack/releasing/mark_step_done.py"
                    helper.parent.mkdir(parents=True)
                    helper.write_text((REPO_ROOT / "hack/releasing/mark_step_done.py").read_text())
                    calls = root / "calls.jsonl"
                    created_heads = root / "created_heads.txt"
                    issue_body_file = root / "issue_body.md"
                    issue_body_file.write_text(case.env.get("RELEASE_ISSUE_BODY", TEMPLATE))
                    gh = root / "gh.py"
                    gh.write_text('''
import json
import os
import subprocess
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
    list_status = int(os.environ.get("LIST_STATUS", "0"))
    if list_status != 0:
        print("gh pr list error: auth/network failed", file=sys.stderr)
        sys.exit(list_status)
    if "--json" in args:
        head = args[args.index("--head") + 1] if "--head" in args else ""
        assert ":" not in head, f"gh pr list --head does not accept owner:branch syntax: {head!r}"
        created = set(created_path.read_text().splitlines()) if created_path.exists() else set()
        prs = []
        if os.environ.get("DELETED_FORK_PR"):
            prs.append({
                "number": 98,
                "headRepositoryOwner": None,
            })
        if os.environ.get("OTHER_PR_OWNER"):
            prs.append({
                "number": 99,
                "headRepositoryOwner": {"login": os.environ["OTHER_PR_OWNER"]},
            })
        if not os.environ.get("NO_PR") and (os.environ.get("EXISTING_PR") or head in created):
            prs.append({
                "number": 42,
                "headRepositoryOwner": {"login": os.environ.get("EXISTING_PR_OWNER") or os.environ["GITHUB_USER"]},
            })
        payload = json.dumps(prs)
        if "--jq" in args:
            query = args[args.index("--jq") + 1]
            sys.exit(subprocess.run(["jq", "-r", query], input=payload, text=True).returncode)
        print(payload)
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
                        "TARGET": target_cfg.target,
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
                        "LIST_STATUS": "0",
                        "NO_PR": "",
                        "EXISTING_PR": "",
                        "OTHER_PR_OWNER": "",
                        "DELETED_FORK_PR": "",
                        "ISSUE_BODY_FILE": str(issue_body_file),
                        "GH_CALLS": str(calls),
                        "GH_CREATED_HEADS": str(created_heads),
                        "GH_STUB": str(gh),
                        "TEST_PYTHON": sys.executable,
                        "STARTING_BRANCH": "main",
                        **case.env,
                    }
                    result = subprocess.run(["bash", "-c", harness + script],
                                            env=test_env, cwd=root, input=case.answers,
                                            capture_output=True, text=True, check=False)
                    self.assertEqual(result.returncode, case.want_status, result.stdout + result.stderr)
                    self.assertEqual(result.stdout.count("Skipping git push"),
                                     phases if test_env["DRY_RUN"] else 0)
                    for snippet in case.want_stdout:
                        self.assertIn(snippet, result.stdout)
                    for snippet in case.want_stderr:
                        self.assertIn(snippet, result.stderr)
                    if script_name == "prepare_pull.sh" and test_env["NO_PR"]:
                        for step in target_cfg.want_steps:
                            self.assertIn(
                                f'!!! Could not find open PR for {step}; please link the PR in release issue "Release v0.20.0" (#1) manually.',
                                result.stdout,
                            )
                    if (
                        script_name == "prepare_pull.sh"
                        and not test_env["DRY_RUN"]
                        and not test_env["EXISTING_PR"]
                        and test_env["LIST_STATUS"] == "0"
                    ):
                        self.assertIn("git push origin -f ", result.stdout)
                    recorded = [json.loads(line) for line in calls.read_text().splitlines()] if calls.exists() else []
                    expected_calls = phase_calls * phases if case.want_status == 0 else phase_calls
                    self.assertEqual([" ".join(args[:2]) for args in recorded], expected_calls)
                    if target_cfg.want_heads and case.want_status == 0 and not test_env["DRY_RUN"]:
                        pr_list_pairs = []
                        for args in recorded:
                            if args[:2] == ["pr", "list"] and "--base" in args and "--head" in args:
                                pair = (args[args.index("--base") + 1], args[args.index("--head") + 1])
                                if pair not in pr_list_pairs:
                                    pr_list_pairs.append(pair)
                        self.assertEqual(tuple(pr_list_pairs), target_cfg.want_heads)
                    edits = [args for args in recorded if args[:2] == ["issue", "edit"]]
                    self.assertEqual(bool(edits), case.want_edit, recorded)
                    if case.want_edit:
                        for index, args in enumerate(edits):
                            body = args[args.index("--body-file") + 1]
                            checked = set(re.findall(r"- \[x\][^\n]*<!-- step:([a-z-]+) -->", body))
                            steps = {"prepare-pull-release"} if phases == 2 and index == 0 else target_cfg.want_steps
                            self.assertEqual(checked, steps)
                            self.assertNotIn("- [x] Wait for", body)
                            for snippet in case.want_body_contains:
                                self.assertIn(snippet, body)
                            for snippet in case.want_body_excludes:
                                self.assertNotIn(snippet, body)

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
                        self.assertNotIn("- [x] Wait for", updated)
                        if command == "sync-release-notes":
                            self.assertIn("- New release note", updated)


if __name__ == "__main__":
    unittest.main()
