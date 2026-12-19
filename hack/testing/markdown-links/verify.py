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

import collections
import html
import re
import subprocess
import sys
from pathlib import Path
from urllib.parse import unquote, urlsplit

ROOT = Path(__file__).resolve().parents[3]
REPO_URL = "https://github.com/kubernetes-sigs/kueue"
LINK = re.compile(
    r"(?<!\\)!?\[[^\[\]\n]*(?:\n[^\[\]\n]*)?\]\(\s*<?((?:[^\s()>]|\([^\s()]*\))+)>?"
    r"(?:(?:[ \t]+|[ \t]*\n[ \t]*)['\"][^'\"\n]*['\"])?\s*\)"
)
ANCHOR = re.compile(r"""<a\s+[^>]*(?<![\w-])(?:id|name)\s*=\s*["']?([^\s"'>]+)""", re.I)
REFERENCE = re.compile(
    r"^[ \t]{0,3}\[(?!\^)[^\]\n]+\]:[ \t]*(?:\n[ \t]*)?<?([^\s>]+)>?(?=[ \t]+[\"'(]|[ \t]*$)", re.M
)
REPO_URL_PATTERN = re.compile(re.escape(REPO_URL) + r"""[^\s<>\)\]"'`*]*""")

HREF = re.compile(r"""<a\s+[^>]*href\s*=\s*(["'])(.*?)\1""", re.I)
INLINE_CODE = re.compile(r"(`+)(?!`)(.*?)(?<!`)\1(?!`)")
CODE_OR_COMMENT = re.compile(INLINE_CODE.pattern + r"|(?P<comment>(?s:<!--.*?-->))")


def unfenced_lines(path):
    fence = None
    for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        marker = re.match(r"^\s*(`{3,}|~{3,})(.*)$", line)
        if marker:
            token, rest = marker.groups()
            if fence is None and (token[0] != "`" or "`" not in rest):
                fence = token
                continue
            if (
                fence is not None
                and token[0] == fence[0]
                and len(token) >= len(fence)
                and not rest.strip()
            ):
                fence = None
                continue
        if fence is None:
            yield number, line


def unfenced_text(path, pad=" "):
    lines = dict(unfenced_lines(path))
    text = "\n".join(lines.get(number, "") for number in range(1, max(lines, default=0) + 1))
    return CODE_OR_COMMENT.sub(
        lambda match: (
            re.sub(r"[^\n]", pad, match.group()) if match.group("comment") else match.group()
        ),
        text,
    )


def anchors(path):
    found = set()
    headings = set()
    counts = collections.Counter()
    for line in unfenced_text(path, pad="").splitlines():
        found.update(ANCHOR.findall(INLINE_CODE.sub("", line)))
        heading = re.match(r"^\s{0,3}#{1,6}\s+(.+?)\s*#*\s*$", line)
        if heading:
            title = re.sub(r"!?\[([^]]+)\]\([^)]*\)", r"\1", heading.group(1))
            title = re.sub(r"!?\[([^]]+)\]\[[^]]*\]", r"\1", title)
            title = re.sub(r"<[^>]+>", "", title)
            title = re.sub(r"(?<!\w)__([^_]+)__(?!\w)", r"\1", title)
            title = re.sub(r"(?<!\w)_([^_]+)_(?!\w)", r"\1", title)
            title = html.unescape(title).lower()
            slug = "".join(c for c in title if c.isalnum() or c in " -_").replace(" ", "-")
            candidate = slug
            while candidate in headings:
                counts[slug] += 1
                candidate = f"{slug}-{counts[slug]}"
            headings.add(candidate)
    return found | headings


def check(root, source, target, cache, strict=False):
    if target.startswith(REPO_URL):
        rest = target[len(REPO_URL) :]
        if rest and rest[0] not in "/?#":
            return not strict
        url = urlsplit(rest)
        if url.path in ("", "/", "/tree/main", "/blob/main"):
            path = root / "README.md"
        elif url.path.startswith(("/blob/main/", "/tree/main/")):
            path = root / unquote(url.path.split("/", 3)[3])
        else:
            return not strict
        fragment = unquote(url.fragment)
    else:
        url = urlsplit(target)
        if strict or url.scheme or url.netloc or target.startswith("/"):
            return not strict
        path = source.parent / unquote(url.path) if url.path else source
        fragment = unquote(url.fragment)
    if not path.resolve().is_relative_to(root.resolve()):
        return False
    if path.is_dir():
        if not fragment:
            return True
        path = path / "README.md"
    if not path.is_file():
        return False
    if fragment and path.suffix != ".md":
        return bool(re.fullmatch(r"L\d+(?:-L\d+)?", fragment))
    if fragment:
        if path not in cache:
            cache[path] = anchors(path)
        return fragment in cache[path]
    return True


def outside(matches, spans):
    return [
        match for match in matches if not any(start <= match.start() < end for start, end in spans)
    ]


def verify(root, files, inbound):
    cache = {}
    errors = []
    for name in files:
        path = root / name
        checks_relative = not any(
            part in ("site", "vendor", "third_party", "third-party", "node_modules")
            for part in Path(name).parts
        )
        text = unfenced_text(path)
        code = [span.span() for span in INLINE_CODE.finditer(text)]
        links = outside(LINK.finditer(text), code)
        hrefs = outside(HREF.finditer(text), code)
        references = list(REFERENCE.finditer(text))
        targets = [(match.start(), match.group(1)) for match in links + references]
        targets += [(match.start(), match.group(2)) for match in hrefs]
        for match in outside(REPO_URL_PATTERN.finditer(text), code):
            if not any(
                link.start() <= match.start() < link.end() for link in links + hrefs + references
            ):
                targets.append((match.start(), match.group().rstrip(".,;:!")))
        for start, target in sorted(targets):
            if (checks_relative or target.startswith(REPO_URL)) and not check(
                root, path, target, cache
            ):
                errors.append(f"{name}:{text.count(chr(10), 0, start) + 1}: {target}")
    for number, line in enumerate(inbound.read_text(encoding="utf-8").splitlines(), 1):
        if line.strip():
            target, _, source = (part.strip() for part in line.partition("|"))
            if not source or not check(root, inbound, target, cache, strict=True):
                errors.append(f"{inbound.relative_to(root)}:{number}: {target} ({source})")
    return errors


def main():
    files = (
        subprocess.check_output(
            ["git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*.md"],
            cwd=ROOT,
        )
        .decode()
        .split("\0")
    )
    errors = verify(
        ROOT,
        [name for name in files if name and (ROOT / name).is_file()],
        ROOT / "hack/testing/markdown-links/inbound-links.txt",
    )
    if errors:
        print("\n".join(errors))
    return bool(errors)


if __name__ == "__main__":
    sys.exit(main())
