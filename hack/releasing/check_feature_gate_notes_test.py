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
        lines, missing = cfg.report(
            {"Removed": "removed", "Promoted": "changed"},
            {"Removed": ["c1"], "Promoted": ["c2"]},
            self.pulls({
                "c1": [{"number": 1, "labels": ["release-note-action-required"]}],
                "c2": [{"number": 2, "labels": ["release-note-none"]}],
            }),
        )
        self.assertEqual(missing, {2})
        self.assertEqual(lines, ["  changed: Promoted: #2  <- release-note-none", "  removed: Removed: #1"])

    def test_same_pull_request_listed_once_per_gate_and_counted_once(self):
        pr = {"number": 3, "labels": ["release-note-none"]}
        lines, missing = cfg.report(
            {"A": "changed", "B": "removed"},
            {"A": ["c1", "c2"], "B": ["c2"]},
            self.pulls({"c1": [pr], "c2": [pr]}),
        )
        self.assertEqual(lines, ["  changed: A: #3  <- release-note-none", "  removed: B: #3  <- release-note-none"])
        self.assertEqual(missing, {3})

    def test_no_pull_request(self):
        lines, missing = cfg.report({"A": "removed"}, {"A": ["c1"]}, self.pulls({}))
        self.assertEqual((lines, missing), (["  removed: A: no merged pull request found"], set()))


class GitHistoryTest(unittest.TestCase):
    """Runs the git helpers against a throwaway repository."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.cwd = os.getcwd()
        os.chdir(self.tmp.name)
        self.addCleanup(os.chdir, self.cwd)
        env = {"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com",
               "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com"}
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
        subprocess.run(["git", "commit", "-q", "--allow-empty", "-m", "c"], check=True)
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


if __name__ == "__main__":
    unittest.main()
