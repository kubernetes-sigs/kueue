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

set -o errexit
set -o nounset
set -o pipefail

PROJECT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
SCRIPT="${PROJECT_DIR}/hack/testing/verify-commit-subjects.sh"
TEST_DIR=$(mktemp -d)
trap 'rm -rf "${TEST_DIR}"' EXIT

git_test() {
  git -C "${TEST_DIR}" -c user.name=test -c user.email=test@example.com -c commit.gpgsign=false "$@"
}

git_test init --quiet
git_test commit --quiet --allow-empty -m "Base commit (#100)"
base_sha=$(git_test rev-parse HEAD)

# Usage: expect NAME WANT_STATUS WANT_OUTPUT_SUBSTRING COMMIT_MESSAGE...
# Creates one empty commit per COMMIT_MESSAGE on top of the base commit, then
# runs the script for the base..head range.
expect() {
  local name=$1 want_status=$2 want_output=$3
  shift 3
  git_test checkout --quiet --detach "${base_sha}"
  local message
  for message in "$@"; do
    git_test commit --quiet --allow-empty -m "${message}"
  done
  local head_sha
  head_sha=$(git_test rev-parse HEAD)

  local got_output got_status=0
  got_output=$(cd "${TEST_DIR}" && PULL_BASE_SHA="${base_sha}" PULL_PULL_SHA="${head_sha}" "${SCRIPT}" 2>&1) || got_status=$?
  if [[ "${got_status}" != "${want_status}" || "${got_output}" != *"${want_output}"* ]]; then
    printf '%s: want status=%s output containing %q; got status=%s output:\n%s\n' \
      "${name}" "${want_status}" "${want_output}" "${got_status}" "${got_output}" >&2
    exit 1
  fi
}

expect "subjects without a pull request number" 0 "No commit subject has a pull request number." \
  "Reclaim quota borrowed by an inactive ClusterQueue" \
  "Test snapshot tree membership of inactive ClusterQueues"
expect "pull request number in the body only" 0 "No commit subject has a pull request number." \
  $'Reclaim quota borrowed by an inactive ClusterQueue\n\ncherry-pick of (#19068)'
expect "issue reference without parentheses" 0 "No commit subject has a pull request number." \
  "Fix the flake from issue #123"
expect "pull request number in the subject" 1 "Reclaim quota borrowed by an inactive ClusterQueue (#19068)" \
  "Reclaim quota borrowed by an inactive ClusterQueue (#19068)"
expect "one invalid subject among valid ones" 1 "Fix a typo (#42)" \
  "Reclaim quota borrowed by an inactive ClusterQueue" \
  "Fix a typo (#42)"

skip_output=$(cd "${TEST_DIR}" && env -u PULL_BASE_SHA -u PULL_PULL_SHA "${SCRIPT}")
if [[ "${skip_output}" != *"Skipped"* ]]; then
  printf 'outside a presubmit: want output containing "Skipped"; got:\n%s\n' "${skip_output}" >&2
  exit 1
fi
