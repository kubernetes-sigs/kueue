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

"""List the pull requests that removed or changed a feature gate since a release.

The script diffs test/compatibility_lifecycle/reference/versioned_feature_list.yaml
between a previous release and the branch a release is cut from, finds the pull
requests behind each removed or changed feature gate, and fails when one of them
has the release-note-none label. The release team then adds the missing release
notes with /set-release-note before syncing the changelog.

Exit codes: 0 when every pull request has a release note, 1 when a pull request
needs one, and 2 when the check could not be completed: a ref is wrong, a gh call
failed, or a feature gate has no merged pull request in the range.

Added feature gates are not reported: they ship with the feature and its own
release note. Feature gates that were added and removed between two releases
are not reported either, because users never saw them.
"""

import argparse
import json
import subprocess
import sys

import yaml

FEATURE_LIST = "test/compatibility_lifecycle/reference/versioned_feature_list.yaml"
NONE_LABEL = "release-note-none"


def load_gates(text: str) -> dict[str, list]:
    """Map each feature gate name to its versioned specs."""
    return {gate["name"]: gate["versionedSpecs"] for gate in yaml.safe_load(text) or []}


def diff_gates(old: dict[str, list], new: dict[str, list]) -> dict[str, str]:
    """Map each feature gate of old that new removes or changes to "removed" or "changed"."""
    changes = {}
    for name, specs in old.items():
        if name not in new:
            changes[name] = "removed"
        elif new[name] != specs:
            changes[name] = "changed"
    return changes


def git(*args: str) -> str:
    return subprocess.run(["git", *args], check=True, capture_output=True, encoding="utf-8").stdout


def gates_at(ref: str) -> dict[str, list]:
    """Return the feature gates at ref, or none when the file does not exist there."""
    try:
        return load_gates(git("show", f"{ref}:{FEATURE_LIST}"))
    except subprocess.CalledProcessError:
        return {}


def commits_by_gate(start: str, end: str, gates: set[str]) -> dict[str, list[str]]:
    """Map each of gates to the commits in start..end that removed or changed it."""
    result: dict[str, list[str]] = {name: [] for name in gates}
    for commit in git("log", "--reverse", "--format=%H", f"{start}..{end}", "--", f":(top){FEATURE_LIST}").split():
        for name in diff_gates(gates_at(f"{commit}^"), gates_at(commit)):
            if name in result:
                result[name].append(commit)
    return result


def merged_pulls(repo: str, commit: str) -> list[dict]:
    """Return the number and label names of each merged pull request that contains commit."""
    out = subprocess.run(
        ["gh", "api", f"repos/{repo}/commits/{commit}/pulls",
         "--jq", "[.[] | select(.merged_at) | {number, labels: [.labels[].name]}]"],
        check=True, capture_output=True, encoding="utf-8",
    ).stdout
    return json.loads(out)


def report(changes: dict[str, str], commits: dict[str, list[str]], pulls_of) -> tuple[list[str], set[int], list[str]]:
    """Return the report lines, the pull requests that need a release note, and the gates without a pull request."""
    lines = []
    missing = set()
    unattributed = []
    for name in sorted(changes):
        pulls = {pr["number"]: pr for commit in commits.get(name, []) for pr in pulls_of(commit)}
        if not pulls:
            lines.append(f"  {changes[name]}: {name}: no merged pull request found")
            unattributed.append(name)
            continue
        for number in sorted(pulls):
            note = ""
            if NONE_LABEL in pulls[number]["labels"]:
                note = f"  <- {NONE_LABEL}"
                missing.add(number)
            lines.append(f"  {changes[name]}: {name}: #{number}{note}")
    return lines, missing, unattributed


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--repo", default="kubernetes-sigs/kueue", help="GitHub repository (default: %(default)s).")
    parser.add_argument("--start", required=True, help="Previous release tag, such as v0.21.0.")
    parser.add_argument("--end", required=True, help="Branch the release is cut from, such as upstream/main.")
    args = parser.parse_args()

    for ref in (args.start, args.end):
        try:
            git("rev-parse", "--verify", "--quiet", f"{ref}^{{commit}}")
        except subprocess.CalledProcessError:
            print(f"{ref} is not a commit. Fetch the tags and branches of the upstream remote first.", file=sys.stderr)
            return 2
    start_gates = gates_at(args.start)
    if not start_gates:
        print(f"{FEATURE_LIST} does not exist at {args.start}.", file=sys.stderr)
        return 2
    changes = diff_gates(start_gates, gates_at(args.end))
    if not changes:
        print(f"No feature gate was removed or changed since {args.start}.")
        return 0

    commits = commits_by_gate(args.start, args.end, set(changes))
    try:
        lines, missing, unattributed = report(changes, commits, lambda commit: merged_pulls(args.repo, commit))
    except (OSError, subprocess.CalledProcessError) as err:
        print(f"Looking up pull requests with gh failed: {getattr(err, 'stderr', None) or err}", file=sys.stderr)
        return 2
    print(f"Feature gates removed or changed since {args.start}:")
    print("\n".join(lines))
    if missing:
        print(
            f"\n{len(missing)} pull request(s) have the {NONE_LABEL} label. Removing a feature gate, or changing\n"
            "its stage or default, is user-visible. Add a release note to each with /set-release-note,\n"
            "following the \"Feature gate removal or change\" section of\n"
            "cmd/experimental/skills/kueue-release-notes/SKILL.md."
        )
    if unattributed:
        print(
            f"\n{len(unattributed)} feature gate(s) have no merged pull request in {args.start}..{args.end}.\n"
            "Check that --start and --end are the right refs and up to date."
        )
        return 2
    return 1 if missing else 0


if __name__ == "__main__":
    sys.exit(main())
