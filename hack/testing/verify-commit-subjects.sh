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

# Fails when a commit of the pull request under test has "(#<number>)" in its
# subject.
#
# GitHub appends "(#<pull>)" to the squash commit subject on merge. For a
# single-commit pull request, the squash subject is the commit subject. When
# that subject already ends in "(#<number>)", for example after a manual
# cherry-pick of a squash commit from main, the merged subject holds two
# numbers. The release-notes tool takes the first one, so the release notes
# link the original pull request instead of the merged one.
#
# Runs only in a Prow presubmit, where PULL_BASE_SHA and PULL_PULL_SHA are set.

set -o errexit
set -o nounset
set -o pipefail

PULL_BASE_SHA="${PULL_BASE_SHA:-}"
PULL_PULL_SHA="${PULL_PULL_SHA:-}"

if [[ -z "${PULL_BASE_SHA}" || -z "${PULL_PULL_SHA}" ]]; then
  echo "Skipped: not running in a Prow presubmit (PULL_BASE_SHA/PULL_PULL_SHA unset)."
  exit 0
fi

subjects=$(git log --no-merges --format='%h %s' "${PULL_BASE_SHA}..${PULL_PULL_SHA}")
invalid=$(grep -E '\(#[0-9]+\)' <<< "${subjects}" || true)

if [[ -n "${invalid}" ]]; then
  echo 'ERROR: these commits have "(#<number>)" in their subject:' >&2
  echo >&2
  while IFS= read -r commit; do
    printf '  %s\n' "${commit}" >&2
  done <<< "${invalid}"
  cat >&2 <<EOF

GitHub appends the pull request number to the squash commit subject on merge.
A second number makes the release notes link the wrong pull request.
Remove "(#<number>)" from the subject, for example with "git commit --amend".
EOF
  exit 1
fi

echo "No commit subject has a pull request number."
