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

import contextlib
import io
import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import yaml

import check_feature_gate_notes as cfg

ALPHA = [{"default": False, "lockToDefault": False, "preRelease": "Alpha", "version": "0.20"}]
BETA = ALPHA + [{"default": True, "lockToDefault": False, "preRelease": "Beta", "version": "0.21"}]


def feature_list(gates: dict[str, list]) -> str:
    return "# generated\n" + yaml.safe_dump([{"name": n, "versionedSpecs": s} for n, s in gates.items()])


class DiffGatesTest(unittest.TestCase):
    def test_removed_and_changed(self):
        old = {"Kept": ALPHA, "Removed": ALPHA, "Promoted": ALPHA}
        new = {"Kept": ALPHA, "Promoted": BETA, "Added": ALPHA}
        self.assertEqual(cfg.diff_gates(old, new), {"Removed": "removed", "Promoted": "changed"})

    def test_no_change(self):
        self.assertEqual(cfg.diff_gates({"A": ALPHA}, {"A": ALPHA}), {})

    def test_load_gates_ignores_comments(self):
        self.assertEqual(cfg.load_gates(feature_list({"A": ALPHA})), {"A": ALPHA})

    def test_load_gates_empty(self):
        self.assertEqual(cfg.load_gates(""), {})


class ReportTest(unittest.TestCase):
    def pulls(self, table):
        return lambda commit: table.get(commit, [])

    def test_flags_release_note_none(self):
        lines, missing, unattributed = cfg.report(
            {"Removed": "removed", "Promoted": "changed"},
            {"Removed": ["c1"], "Promoted": ["c2"]},
            self.pulls({
                "c1": [{"number": 1, "labels": ["release-note-action-required"]}],
                "c2": [{"number": 2, "labels": ["release-note-none"]}],
            }),
        )
        self.assertEqual(missing, {2})
        self.assertEqual(unattributed, [])
        self.assertEqual(lines, ["  changed: Promoted: #2  <- release-note-none", "  removed: Removed: #1"])

    def test_same_pull_request_listed_once_per_gate_and_counted_once(self):
        pr = {"number": 3, "labels": ["release-note-none"]}
        lines, missing, _ = cfg.report(
            {"A": "changed", "B": "removed"},
            {"A": ["c1", "c2"], "B": ["c2"]},
            self.pulls({"c1": [pr], "c2": [pr]}),
        )
        self.assertEqual(lines, ["  changed: A: #3  <- release-note-none", "  removed: B: #3  <- release-note-none"])
        self.assertEqual(missing, {3})

    def test_no_pull_request(self):
        result = cfg.report({"A": "removed"}, {"A": ["c1"]}, self.pulls({}))
        self.assertEqual(result, (["  removed: A: no merged pull request found"], set(), ["A"]))


class GitHistoryTest(unittest.TestCase):
    """Runs the git helpers against a throwaway repository."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.cwd = os.getcwd()
        os.chdir(self.tmp.name)
        self.addCleanup(os.chdir, self.cwd)
        env = {"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com",
               "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com",
               # Ignore the developer's git config, such as core.hooksPath.
               "GIT_CONFIG_GLOBAL": str(Path(self.tmp.name) / "gitconfig"), "GIT_CONFIG_NOSYSTEM": "1"}
        patcher = mock.patch.dict(os.environ, env)
        patcher.start()
        self.addCleanup(patcher.stop)
        subprocess.run(["git", "init", "-q", "-b", "main"], check=True)

    def commit(self, gates=None, other=None) -> str:
        if gates is not None:
            path = Path(cfg.FEATURE_LIST)
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(feature_list(gates))
        if other is not None:
            Path("other.txt").write_text(other)
        subprocess.run(["git", "add", "-A"], check=True)
        subprocess.run(["git", "-c", "commit.gpgSign=false", "commit", "-q", "--allow-empty", "-m", "c"], check=True)
        return cfg.git("rev-parse", "HEAD").strip()

    def test_attributes_each_gate_to_its_commits(self):
        start = self.commit({"Removed": ALPHA, "Promoted": ALPHA, "Kept": ALPHA})
        promote = self.commit({"Removed": ALPHA, "Promoted": BETA, "Kept": ALPHA})
        self.commit(other="unrelated")
        # Transient is added and removed between the releases, so it is not reported.
        self.commit({"Removed": ALPHA, "Promoted": BETA, "Kept": ALPHA, "Transient": ALPHA})
        remove = self.commit({"Promoted": BETA, "Kept": ALPHA})

        changes = cfg.diff_gates(cfg.gates_at(start), cfg.gates_at("HEAD"))
        self.assertEqual(changes, {"Removed": "removed", "Promoted": "changed"})
        self.assertEqual(
            cfg.commits_by_gate(start, "HEAD", set(changes)),
            {"Removed": [remove], "Promoted": [promote]},
        )

    def test_missing_file(self):
        start = self.commit(other="no feature list yet")
        self.assertEqual(cfg.gates_at(start), {})

    def test_works_from_a_subdirectory(self):
        start = self.commit({"Removed": ALPHA})
        remove = self.commit({})
        Path("sub").mkdir()
        os.chdir("sub")
        self.addCleanup(os.chdir, self.tmp.name)
        self.assertEqual(cfg.commits_by_gate(start, "HEAD", {"Removed"}), {"Removed": [remove]})

    def run_main(self, start: str, pulls) -> tuple[int, str, str]:
        out, err = io.StringIO(), io.StringIO()
        with (mock.patch.object(cfg, "merged_pulls", side_effect=pulls) as merged_pulls,
              mock.patch("sys.argv", ["check", "--start", start, "--end", "HEAD"]),
              contextlib.redirect_stdout(out), contextlib.redirect_stderr(err)):
            code = cfg.main()
        for call in merged_pulls.call_args_list:
            self.assertEqual(call.args[0], "kubernetes-sigs/kueue")
        return code, out.getvalue(), err.getvalue()

    def test_exit_codes(self):
        start = self.commit({"A": ALPHA, "B": ALPHA})
        self.commit({"B": ALPHA})
        last = self.commit({"B": BETA})
        noted = {"number": 1, "labels": ["release-note"]}
        unnoted = {"number": 2, "labels": ["release-note-none"]}

        def fail(repo, commit):
            raise subprocess.CalledProcessError(1, "gh", stderr="HTTP 401")

        cases = {
            "all pull requests have a note": (lambda r, c: [noted], 0, "removed: A: #1", ""),
            "a note is missing": (lambda r, c: [unnoted], 1, "1 pull request(s) have the release-note-none", ""),
            "no pull request": (lambda r, c: [], 2, "2 feature gate(s) have no merged pull request", ""),
            "a note is missing and a gate has no pull request": (
                lambda r, c: [unnoted] if c == last else [], 2, "1 feature gate(s) have no merged pull request", ""),
            "gh fails": (fail, 2, "", "HTTP 401"),
            "gh is not installed": (FileNotFoundError("gh"), 2, "", "gh failed"),
        }
        for name, (pulls, want_code, want_out, want_err) in cases.items():
            with self.subTest(name):
                code, out, err = self.run_main(start, pulls)
                self.assertEqual(code, want_code)
                self.assertIn(want_out, out)
                self.assertIn(want_err, err)
                self.assertEqual(bool(err), bool(want_err))

    def test_bad_ref(self):
        self.commit({"A": ALPHA})
        code, _, err = self.run_main("v0.0.0", lambda r, c: [])
        self.assertEqual(code, 2)
        self.assertIn("v0.0.0 is not a commit", err)


if __name__ == "__main__":
    unittest.main()
