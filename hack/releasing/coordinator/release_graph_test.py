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

"""Unit tests for release_graph.py."""

from __future__ import annotations

from pathlib import Path
import sys
import unittest

_COORDINATOR_DIR = str(Path(__file__).resolve().parent)
if _COORDINATOR_DIR not in sys.path:
    sys.path.insert(0, _COORDINATOR_DIR)

from api import parse_version
import release_graph as rg
import step
from test_helpers import TEMPLATE_PATH, make_ready_body


class ReleaseGraphTests(unittest.TestCase):
    def test_active_release_template_builds_valid_release_graph(self) -> None:
        """Guardrail: ensure the active NEW_RELEASE.md template always builds into a valid ReleaseGraph."""
        template = TEMPLATE_PATH.read_text(encoding="utf-8")

        raw_graph = rg.build_release_graph(template)
        self.assertTrue(raw_graph, "Active release template produced an empty graph")

        for raw_ver in ("v0.20.8", "v0.21.0", "v1.0.0"):
            ver = parse_version(raw_ver)
            graph = rg.build_release_graph(template, ver)
            self.assertTrue(graph, f"Active release template produced an empty graph for {raw_ver}")

    def test_release_graph_effective_steps_and_ids(self) -> None:
        template = TEMPLATE_PATH.read_text()
        patch_graph = rg.build_release_graph(template, parse_version("v0.20.8"))
        minor_graph = rg.build_release_graph(template, parse_version("v0.21.0"))

        for sid, st in patch_graph.items():
            self.assertEqual(st.id, sid)
        for sid, st in minor_graph.items():
            self.assertEqual(st.id, sid)

        self.assertNotIn("2", patch_graph)
        self.assertNotIn("4", patch_graph)
        self.assertNotIn("12", patch_graph)
        self.assertNotIn("14.1", patch_graph)
        self.assertIn("11.3", patch_graph)

        self.assertIn("2", minor_graph)
        self.assertIn("4", minor_graph)
        self.assertIn("12", minor_graph)
        self.assertIn("14.1", minor_graph)
        self.assertNotIn("11.3", minor_graph)

        self.assertNotIn("8", patch_graph)
        self.assertNotIn("8.2", patch_graph)

        self.assertIsInstance(patch_graph["5.2"], step.PRStep)
        self.assertEqual(patch_graph["8.1"].marker, "create-draft-release")
        self.assertEqual(patch_graph["8.1"].required_steps, ("7",))
        self.assertEqual(patch_graph["8.2.1"].required_steps, ("7",))
        self.assertEqual(patch_graph["9"].required_steps, ("8.1", "8.2.3"))

    def test_effective_required_steps_dag(self) -> None:
        template = TEMPLATE_PATH.read_text()
        patch_graph = rg.build_release_graph(template, parse_version("v0.20.8"))
        minor_graph = rg.build_release_graph(template, parse_version("v0.21.0"))
        self.assertEqual(patch_graph["1"].required_steps, ())
        self.assertEqual(minor_graph["3"].required_steps, ("1",))
        self.assertEqual(patch_graph["5.1"].required_steps, ("3",))
        self.assertEqual(minor_graph["5.1"].required_steps, ("4",))
        self.assertEqual(patch_graph["8.1"].required_steps, ("7",))
        self.assertEqual(patch_graph["8.2.1"].required_steps, ("7",))
        self.assertEqual(patch_graph["8.2.2"].required_steps, ("8.2.1",))
        self.assertEqual(patch_graph["9"].required_steps, ("8.1", "8.2.3"))
        self.assertEqual(patch_graph["10"].required_steps, ("9",))
        self.assertEqual(patch_graph["11.1"].required_steps, ("10",))
        self.assertEqual(minor_graph["11.1"].required_steps, ("10",))
        self.assertIsInstance(patch_graph["10"], step.ChatOpsStep)
        self.assertEqual(patch_graph["15"].required_steps, ("13",))
        self.assertEqual(minor_graph["15"].required_steps, ("14.3.2",))

    def test_effective_required_steps_transitive_across_skipped_branches(self) -> None:
        patch = parse_version("v0.20.8")
        minor = parse_version("v0.21.0")
        tmpl = (
            '- [ ] **[1]** A <!-- step-meta:{"kind":"prereq"} -->\n'
            '- [ ] **[2]** B <!-- step-meta:{"kind":"prereq","required_steps":["1"]} -->\n'
            '- [ ] **[3]** Minor join <!-- step-meta:{"kind":"prereq","applies_to":"major_minor","required_steps":["1","2"]} -->\n'
            '- [ ] **[4]** After join <!-- step-meta:{"kind":"prereq"} -->\n'
        )
        self.assertEqual(rg.build_release_graph(tmpl, minor)["4"].required_steps, ("3",))
        self.assertEqual(rg.build_release_graph(tmpl, patch)["4"].required_steps, ("1", "2"))

    def test_release_graph_visualize_mermaid_boxes(self) -> None:
        self.assertEqual(rg.ReleaseGraph().visualize(), "(empty release graph)")
        tmpl = TEMPLATE_PATH.read_text()
        patch_out = rg.build_release_graph(tmpl, parse_version("v0.20.8")).visualize()
        self.assertIn("[1] Sync release notes", patch_out)
        self.assertIn("[8.1] Create draft release", patch_out)
        self.assertIn("[8.2.3] Wait for production images", patch_out)
        self.assertIn("[9] Publish release", patch_out)
        self.assertIn("┴", patch_out)
        self.assertIn("┬", patch_out)
        self.assertNotIn("[4] ", patch_out)

    def test_build_release_graph_validation_catches_errors(self) -> None:
        template = TEMPLATE_PATH.read_text()
        self.assertEqual(rg.build_release_graph(template)._validate(), [])

        with self.assertRaisesRegex(ValueError, "non-contiguous numbering"):
            rg.build_release_graph(
                '- [ ] **[1]** A <!-- step-meta:{"kind":"prereq"} -->\n'
                '- [ ] **[3]** B <!-- step-meta:{"kind":"prereq"} -->\n'
            )

        with self.assertRaisesRegex(ValueError, "Duplicate step ID"):
            rg.build_release_graph(
                '- [ ] **[1]** A <!-- step-meta:{"kind":"prereq"} -->\n'
                '- [ ] **[1]** B <!-- step-meta:{"kind":"prereq"} -->\n'
            )

        with self.assertRaisesRegex(ValueError, r"Duplicate step ID \[5\.2\]"):
            rg.build_release_graph(
                make_ready_body(patch=True).replace(
                    "  - [ ] **[5.2]**",
                    "  - [ ] **[5.2]** Spoofed line #999\n  - [ ] **[5.2]**",
                    1,
                )
            )

        with self.assertRaisesRegex(ValueError, r"Duplicate step marker 'wait-for-prod-images'"):
            rg.build_release_graph(
                make_ready_body(patch=True).replace(
                    "  - [ ] **[8.2]** Promote images and Helm Charts to production:",
                    "  - [ ] **[8.2]** Promote images and Helm Charts to production: <!-- step:wait-for-prod-images -->",
                    1,
                )
            )

        with self.assertRaisesRegex(ValueError, r"Step \[1\] has multiple step markers: one, two"):
            rg.build_release_graph(
                '- [x] **[1]** A <!-- step:one --> <!-- step:two --> <!-- step-meta:{"kind":"prereq"} -->\n'
            )

        # Unknown/misspelled step-meta keys are rejected so template typos cannot pass silently.
        with self.assertRaisesRegex(ValueError, r"unsupported step-meta field\(s\): aplies_to, unused_key"):
            rg.build_release_graph(
                '- [ ] **[1]** A <!-- step:tag-release --> '
                '<!-- step-meta:{"kind":"chatops","command":"tag-release","unused_key":"x","aplies_to":"patch"} -->\n'
            )

        with self.assertRaisesRegex(ValueError, r"must define a non-empty command tuple"):
            rg.build_release_graph(
                '- [ ] **[1]** A <!-- step-meta:{"kind":"local_script","command":"not-a-list"} -->\n'
            )

        with self.assertRaisesRegex(ValueError, r"has invalid kind 'bogus'"):
            rg.build_release_graph(
                '- [ ] **[1]** A <!-- step-meta:{"kind":"bogus"} -->\n'
            )

        # Malformed step-meta field types are caught by Step.validate().
        with self.assertRaisesRegex(ValueError, r"field 'optional' must be a boolean"):
            rg.build_release_graph(
                '- [ ] **[1]** A <!-- step-meta:{"kind":"prereq","optional":"false"} -->\n'
            )
        with self.assertRaisesRegex(ValueError, r"field 'required_steps' must be a list of non-empty strings"):
            rg.build_release_graph(
                '- [ ] **[1]** A <!-- step-meta:{"kind":"prereq"} -->\n'
                '- [ ] **[2]** B <!-- step-meta:{"kind":"prereq","required_steps":"1"} -->\n'
            )
        with self.assertRaisesRegex(ValueError, r"field 'required_steps' must be a list of non-empty strings"):
            rg.build_release_graph(
                '- [ ] **[1]** A <!-- step-meta:{"kind":"prereq"} -->\n'
                '- [ ] **[2]** B <!-- step-meta:{"kind":"prereq","required_steps":[1]} -->\n'
            )
        with self.assertRaisesRegex(ValueError, r"field 'text_hints' must be a list of non-empty strings"):
            rg.build_release_graph(
                '- [ ] **[1]** A <!-- step-meta:{"kind":"prereq","text_hints":"OWNERS"} -->\n'
            )
        with self.assertRaisesRegex(ValueError, r"field 'confirm_message' must be a string"):
            rg.build_release_graph(
                '- [ ] **[1]** A <!-- step-meta:{"kind":"manual","confirm_message":123} -->\n'
            )
        with self.assertRaisesRegex(ValueError, r"invalid applies_to"):
            rg.build_release_graph(
                '- [ ] **[1]** A <!-- step-meta:{"kind":"prereq","applies_to":{}} -->\n'
            )

        # Removed legacy status-marker keys are rejected as unsupported step-meta fields.
        with self.assertRaisesRegex(ValueError, r"unsupported step-meta field\(s\): success_markers"):
            rg.build_release_graph(
                '- [ ] **[1]** A <!-- step:wait-for-images --> '
                '<!-- step-meta:{"kind":"chatops","command":"wait-for-images","success_markers":["✅"]} -->\n'
            )

        bad_graph = rg.ReleaseGraph(
            {
                "1": step.PrereqStep(id="1", description="   ", applies_to="invalid"),
                "2": step.ChatOpsStep(
                    id="2",
                    description="ChatOps",
                    marker="cmd",
                    command="",
                ),
                "3": step.LocalScriptStep(id="3", description="Script", command=()),
                "4": step.PRStep(id="4", description="PR wait", pr_default_repo=""),
                "5": step.PrereqStep(id="5", description="Bad req", required_steps=("99",)),
            }
        )
        errs = bad_graph._validate()
        self.assertTrue(any("invalid applies_to" in e for e in errs), errs)
        self.assertTrue(any("empty description" in e for e in errs), errs)
        self.assertTrue(any("non-empty string command" in e for e in errs), errs)
        self.assertTrue(any("command tuple" in e for e in errs), errs)
        self.assertTrue(any("pr_default_repo" in e for e in errs), errs)
        self.assertTrue(any("unknown or non-leaf" in e for e in errs), errs)

    def test_verify_issue_matches_template_diagnostics(self) -> None:
        v = parse_version("v0.20.8")
        tmpl = TEMPLATE_PATH.read_text()
        template_graph = rg.build_release_graph(tmpl, v)

        # Valid issue body passes.
        rg.verify_issue_matches_template(make_ready_body(patch=True), template_graph, v)

        # Tampered step reports exact step ID.
        tampered = make_ready_body(patch=True).replace('"./hack/releasing/prepare_pull.sh"', '"./evil.sh"', 1)
        with self.assertRaisesRegex(
            ValueError,
            r"Issue body inconsistent with Release template: step \[5\.1\] differs from template",
        ):
            rg.verify_issue_matches_template(tampered, template_graph, v)

        # Missing trailing step reports missing step ID.
        missing_15 = "\n".join(line for line in make_ready_body(patch=True).splitlines() if "**[15]**" not in line)
        with self.assertRaisesRegex(
            ValueError,
            r"Issue body inconsistent with Release template: missing step \[15\]",
        ):
            rg.verify_issue_matches_template(missing_15, template_graph, v)

        # Legitimate in-flight issue edits (PR placeholders replaced, example hints edited/removed,
        # RELEASE_LINK populated, checkboxes inside Changelog or Release log) must still pass.
        in_flight = (
            make_ready_body(patch=True)
            .replace("<!-- PREPARE_PULL_RELEASE --> <!-- example #211 -->", "#19143", 1)
            .replace("<!-- K8S_IO_PULL --> <!-- example kubernetes/k8s.io#7899 -->", "kubernetes/k8s.io#8001", 1)
            .replace(
                "<!-- RELEASE_LINK --> <!-- example https://github.com/kubernetes-sigs/kueue/releases/tag/v0.1.0 -->",
                "https://github.com/kubernetes-sigs/kueue/releases/tag/v0.20.8",
                1,
            )
            + "\n- [ ] Unrelated changelog task\n\n## Release log\n- [ ] Log note\n"
        )
        rg.verify_issue_matches_template(in_flight, template_graph, v)

        # Unexpected extra step [16] fails with exact step ID.
        extra_16 = make_ready_body(patch=True).replace(
            "\n## Changelog",
            '\n- [ ] **[16]** Extra step <!-- step-meta:{"kind":"manual","description":"Extra"} -->\n\n## Changelog',
            1,
        )
        with self.assertRaisesRegex(
            ValueError,
            r"Issue body inconsistent with Release template: unexpected step \[16\]",
        ):
            rg.verify_issue_matches_template(extra_16, template_graph, v)

    def test_build_release_graph_parser_and_dag_invariant_errors(self) -> None:
        cases = [
            (
                "missing numeric prefix",
                "- [ ] No step prefix here\n",
                r"missing numeric \*\*\[N\]\*\* prefix",
            ),
            (
                "malformed step-meta JSON",
                '- [ ] **[1]** Bad JSON <!-- step-meta:{not valid json} -->\n',
                r"invalid step-meta JSON",
            ),
            (
                "leaf then group collision",
                '- [ ] **[1]** Leaf <!-- step-meta:{"kind":"prereq"} -->\n'
                '  - [ ] **[1.1]** Child <!-- step-meta:{"kind":"prereq"} -->\n',
                r"collides with leaf step \[1\]",
            ),
            (
                "group then leaf collision",
                '  - [ ] **[1.1]** Child <!-- step-meta:{"kind":"prereq"} -->\n'
                '- [ ] **[1]** Leaf <!-- step-meta:{"kind":"prereq"} -->\n',
                r"collides with existing group \[1\]",
            ),
            (
                "orphan checklist item",
                '- [ ] **[1]** Real <!-- step-meta:{"kind":"prereq"} -->\n'
                "- [ ] **[2]** Orphan without meta or children\n",
                r"Checklist item \[2\] has no <!-- step-meta:\{\.\.\.\} --> and no child steps",
            ),
            (
                "forward dependency",
                '- [ ] **[1]** First <!-- step-meta:{"kind":"prereq","required_steps":["2"]} -->\n'
                '- [ ] **[2]** Second <!-- step-meta:{"kind":"prereq"} -->\n',
                r"does not precede it in execution order",
            ),
            (
                "self cyclic dependency",
                '- [ ] **[1]** Self <!-- step-meta:{"kind":"prereq","required_steps":["1"]} -->\n',
                r"does not precede it in execution order",
            ),
            (
                "optional dependency",
                '- [ ] **[1]** Opt <!-- step-meta:{"kind":"prereq","optional":true} -->\n'
                '- [ ] **[2]** ReqOpt <!-- step-meta:{"kind":"prereq","required_steps":["1"]} -->\n',
                r"cannot require optional step \[1\]",
            ),
            (
                "cross applies_to dependency",
                '- [ ] **[1]** PatchOnly <!-- step-meta:{"kind":"prereq","applies_to":"patch"} -->\n'
                '- [ ] **[2]** All <!-- step-meta:{"kind":"prereq","required_steps":["1"]} -->\n',
                r"applies_to='all'.*cannot require \[1\]",
            ),
        ]
        for label, tmpl, expected_re in cases:
            with self.subTest(case=label):
                with self.assertRaisesRegex(ValueError, expected_re):
                    rg.build_release_graph(tmpl)


if __name__ == "__main__":
    unittest.main()
