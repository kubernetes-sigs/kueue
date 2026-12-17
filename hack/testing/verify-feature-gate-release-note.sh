#!/usr/bin/env bash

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

# Fails when a pull request removes a feature gate, or changes its versioned
# specs (stage, default or lock), and still has the release-note-none label.
#
# The check diffs test/compatibility_lifecycle/reference/versioned_feature_list.yaml,
# which `make verify` keeps in sync with pkg/features/kube_features.go.
# Added feature gates are not reported: they ship with the feature and its
# own release note.
#
# The file is compared between the merge base of BASE_SHA and HEAD_SHA, and
# HEAD_SHA, so feature gate changes merged to main after the branch point are
# not reported.
#
# Environment:
#   BASE_SHA   base commit of the pull request (required)
#   HEAD_SHA   head commit of the pull request (required)
#   PR_LABELS  labels of the pull request, one per line (may be empty)
#   YQ         path to mikefarah/yq v4 (default: yq)

set -o errexit
set -o nounset
set -o pipefail

FEATURE_LIST="test/compatibility_lifecycle/reference/versioned_feature_list.yaml"
NONE_LABEL="release-note-none"

BASE_SHA="${BASE_SHA:?BASE_SHA must be set}"
HEAD_SHA="${HEAD_SHA:?HEAD_SHA must be set}"
PR_LABELS="${PR_LABELS:-}"
YQ="${YQ:-yq}"

# Prints one "<name> <versionedSpecs as compact JSON>" line per feature gate
# in FEATURE_LIST at the given commit. Prints nothing when the file is absent.
feature_gates_at() {
  local commit=$1
  if ! git cat-file -e "${commit}:${FEATURE_LIST}" 2>/dev/null; then
    return 0
  fi
  git show "${commit}:${FEATURE_LIST}" |
    "${YQ}" '.[] | .name + " " + (.versionedSpecs | to_json(0))'
}

merge_base=$(git merge-base "${BASE_SHA}" "${HEAD_SHA}")

head_gates=$(feature_gates_at "${HEAD_SHA}")
base_gates=$(feature_gates_at "${merge_base}")

# One indented "removed: <name>" or "changed: <name>" line per feature gate.
# Each input always has at least one line, so NR == FNR selects the first one.
changes=$(awk '
  NR == FNR { if (NF) head[$1] = $2; next }
  !NF { next }
  !($1 in head) { print "  removed: " $1; next }
  head[$1] != $2 { print "  changed: " $1 }
' <(printf '%s\n' "${head_gates}") <(printf '%s\n' "${base_gates}"))

if [[ -z "${changes}" ]]; then
  echo "No feature gate was removed or changed."
  exit 0
fi

if ! grep -qxF "${NONE_LABEL}" <<< "${PR_LABELS}"; then
  echo "Feature gates were removed or changed, and the pull request does not have the ${NONE_LABEL} label:"
  printf '%s\n' "${changes}"
  exit 0
fi

{
  echo "ERROR: this pull request removes or changes feature gates, but its release note is NONE:"
  echo
  printf '%s\n' "${changes}"
  cat <<EOF

Removing a feature gate, or changing its stage or default, is user-visible,
also for Alpha feature gates. Kueue does not start when its configuration sets
a feature gate it does not recognize, or sets a locked feature gate to the
other value.

Write a release note that names each feature gate. See the "Feature gate
removal or change" section of cmd/experimental/skills/kueue-release-notes/SKILL.md.
EOF
} >&2
exit 1
