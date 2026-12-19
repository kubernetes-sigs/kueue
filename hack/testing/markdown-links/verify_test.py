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

import tempfile
import unittest
from pathlib import Path

import verify


class MarkdownLinksTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.source = self.root / "README.md"
        self.inbound = self.root / "inbound.txt"
        self.inbound.write_text("")

    def test_heading_slugs_and_explicit_anchors(self):
        self.source.write_text(
            '<a id="same"></a>\n# Hello *world* `code` [link](url) <em>Tag</em>!\n# Same\n# Same 1\n# Same\n# __Bold__ head\n# Hello<!-- meta --> world\n<!-- <a id="ghost"></a> -->\n<a id="legacy"></a>\n<a name="old"></a>\n'
        )
        self.assertEqual(
            verify.anchors(self.source),
            {
                "hello-world-code-link-tag",
                "same",
                "same-1",
                "same-2",
                "bold-head",
                "hello-world",
                "legacy",
                "old",
            },
        )

    def test_files_fragments_directories_and_self_urls(self):
        self.source.write_text("# Home\n")
        directory = self.root / "dir"
        directory.mkdir()
        (directory / "README.md").write_text("# Target\n")
        for target in (
            "dir#target",
            "dir/README.md#target",
            "#home",
            verify.REPO_URL + "/tree/main/dir#target",
        ):
            with self.subTest(target=target):
                self.assertTrue(verify.check(self.root, self.source, target, {}))
        for target in ("missing.md", "dir#missing", verify.REPO_URL + "/blob/main/missing.md"):
            with self.subTest(target=target):
                self.assertFalse(verify.check(self.root, self.source, target, {}))

    def test_inbound_source_and_fenced_links(self):
        self.source.write_text(
            "# Home\n    ```md\n[bad](missing.md)\n    ``` not a closer\n[bad](still-missing.md)\n    ```\n`[bad](missing.md)` `"
            + verify.REPO_URL
            + "/blob/main/missing.md`\n[^1]: missing.md\n<a href='#missing'>nav</a>\n[code path](`./missing.md`)\n[wrapped\nlabel](missing.md)\n[paren](guide(v2).md)\n\n[ref]: missing-ref.md\n\\[esc](missing.md) <!-- [hidden](missing.md) -->\n"
            + "Use `<!-- toc -->` then [bad](missing-code.md) and `x`.\n[next]:\n  missing-next.md\n"
            + '[title](missing-title.md\n"Title")\n\n[Note]:\n\nSee details.\n'
            + "[Note]: Don't panic.\nUse `<!--` to open. <!-- [hidden](missing.md) -->\n"
        )
        self.inbound.write_text(
            verify.REPO_URL
            + "#missing | robot job\nhttps://example.com | external\n"
            + verify.REPO_URL
            + "/blob/unknown/README.md | branch\n"
            + verify.REPO_URL
            + "/blob/main/missing.md | missing\n"
            + verify.REPO_URL
            + " |  \n"
        )
        (self.root / "guide(v2).md").write_text("")
        errors = verify.verify(self.root, ["README.md"], self.inbound)
        self.assertEqual(len(errors), 12)
        self.assertIn("README.md:9: #missing", errors)
        self.assertIn("README.md:10: `./missing.md`", errors)
        self.assertIn("README.md:11: missing.md", errors)
        self.assertIn("README.md:15: missing-ref.md", errors)
        for line, target in (
            (17, "missing-code.md"),
            (18, "missing-next.md"),
            (20, "missing-title.md"),
        ):
            self.assertIn(f"README.md:{line}: {target}", errors)
        self.assertIn("robot job", errors[7])
        self.assertIn("external", errors[8])
        self.assertIn("branch", errors[9])
        self.assertIn("blob/main/missing.md (missing)", errors[10])
        self.assertTrue(errors[11].endswith("()"))

    def test_plain_self_url(self):
        self.source.write_text("See " + verify.REPO_URL + "#missing\n")
        self.assertEqual(
            verify.verify(self.root, ["README.md"], self.inbound),
            [
                "README.md:1: " + verify.REPO_URL + "#missing",
            ],
        )


if __name__ == "__main__":
    unittest.main()
