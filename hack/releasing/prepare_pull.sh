#!/usr/bin/env bash

# Copyright 2025 The Kubernetes Authors.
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

REPO_ROOT="$(git rev-parse --show-toplevel)"
declare -r REPO_ROOT
cd "${REPO_ROOT}"

STARTING_BRANCH=$(git symbolic-ref --short HEAD)
declare -r STARTING_BRANCH
declare -r REBASE_MAGIC="${REPO_ROOT}/.git/rebase-apply"
DRY_RUN=${DRY_RUN:-""}
UPSTREAM_REMOTE=${UPSTREAM_REMOTE:-upstream}
FORK_REMOTE=${FORK_REMOTE:-origin}

# shellcheck source=hack/utils.sh
source "${REPO_ROOT}/hack/utils.sh"

MAIN_REMOTE_URL="$(git remote get-url "$UPSTREAM_REMOTE")"
MAIN_REPO_ORG=${MAIN_REPO_ORG:-$(get_repo_org "$MAIN_REMOTE_URL")}
MAIN_REPO_NAME=${MAIN_REPO_NAME:-$(get_repo_name "$MAIN_REMOTE_URL")}

TARGET=${TARGET:-all}
POSITIONAL_ARGS=()
SKIP_VERSION_UPDATES=false

# Parse flags (can appear anywhere in argument list)
while [[ $# -gt 0 ]]; do
  case "$1" in
    --skip-version-updates)
      SKIP_VERSION_UPDATES=true
      echo "!!! Skip version updates enabled"
      shift
      ;;
    --target)
      TARGET="$2"
      shift 2
      ;;
    --target=*)
      TARGET="${1#*=}"
      shift
      ;;
    *)
      POSITIONAL_ARGS+=("$1")
      shift
      ;;
  esac
done

# Restore positional arguments
set -- "${POSITIONAL_ARGS[@]}"

if [[ ! "$TARGET" =~ ^(all|release|main)$ ]]; then
  echo "!!! Invalid --target value: ${TARGET}. Must be 'all', 'release', or 'main'." >&2
  exit 2
fi

if [[ -z ${GITHUB_USER:-} ]]; then
  echo "Please export GITHUB_USER=<your-user> (or GH organization, if that's where your fork lives)"
  exit 1
fi

if ! command -v gh > /dev/null; then
  echo "Can't find 'gh' tool in PATH, please install from https://github.com/cli/cli"
  exit 1
fi

if ! command -v python3 > /dev/null; then
  echo "Can't find 'python3' tool in PATH, please install Python 3"
  exit 1
fi

if [[ "$#" -lt 1 ]]; then
  echo "${0} [--target <all|release|main>] <version>"
  echo
  echo "  Create prepare-release PRs for the release branch and/or main"
  echo
  echo "  Options:"
  echo "    --target <all|release|main>         Which PR(s) to create (default: all)"
  echo "      all     - Create both release branch and main PRs"
  echo "      release - Create only the release branch PR"
  echo "      main    - Create only the main branch PR"
  echo "    --skip-version-updates              Update version strings in main branch to the"
  echo "                                        provided <version> (default: false)"
  echo
  echo "  Example:"
  echo "    $0 v0.13.2                          # Create both PRs"
  echo "    $0 --skip-version-updates v0.13.2   # Create both PRs (skip version updates)"
  echo "    $0 --target release v0.13.2         # Create only release branch PR"
  echo "    $0 --target main v0.13.2            # Create only main branch PR"
  echo
  echo "  Set the DRY_RUN environment var to skip git push, PR creation and the release issue update."
  echo "  This is useful for creating patches to a release branch without making a PR."
  echo "  When DRY_RUN is set the script will leave you in a branch containing the commits."
  echo
  echo "  Set UPSTREAM_REMOTE (default: upstream) and FORK_REMOTE (default: origin)"
  echo "  to override the default remote names to what you have locally."
  exit 2
fi

# Checks if you are logged in. Will error/bail if you are not.
gh auth status

if git_status=$(git status --porcelain --untracked=no 2>/dev/null) && [[ -n "${git_status}" ]]; then
  echo "!!! Dirty tree. Clean up and try again."
  exit 1
fi

if [[ -e "${REBASE_MAGIC}" ]]; then
  echo "!!! 'git rebase' or 'git am' in progress. Clean up and try again."
  exit 1
fi

declare -r RELEASE_VERSION="$1"

if [[ ! "$RELEASE_VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "!!! Invalid release version. It should be semantic version like v0.13.2"
  exit 1
fi

# Split into MAJOR, MINOR, PATCH
core_version=${RELEASE_VERSION#v}
MAJOR=$(echo "$core_version" | cut -d. -f1)
MINOR=$(echo "$core_version" | cut -d. -f2)

MAJOR_MINOR="${MAJOR}.${MINOR}"

RELEASE_BRANCH="release-${MAJOR_MINOR}"
declare -r RELEASE_BRANCH

echo "+++ Updating remotes..."
git remote update "${UPSTREAM_REMOTE}" "${FORK_REMOTE}"

# Check if the branch exists on the remote
if ! grep -q "${RELEASE_BRANCH}" < <(git ls-remote --heads "$UPSTREAM_REMOTE" "${RELEASE_BRANCH}"); then
  echo "!!! '$UPSTREAM_REMOTE/${RELEASE_BRANCH}' not found. Please create branch first."
  exit 1
fi

RELEASE_ISSUE_NAME="Release ${RELEASE_VERSION}"

RELEASE_ISSUE_NUMBER=$(gh issue list --repo="${MAIN_REPO_ORG}/${MAIN_REPO_NAME}" --search "in:title ${RELEASE_ISSUE_NAME}" | awk '{print $1}' || true)
if [ -z "$RELEASE_ISSUE_NUMBER" ]; then
  echo "!!! No release issue found for version ${RELEASE_VERSION}. Please create 'Release ${RELEASE_VERSION}' issue first."
  exit 1
fi

RELEASE_ISSUE=$(gh issue view "${RELEASE_ISSUE_NUMBER}" --repo="${MAIN_REPO_ORG}/${MAIN_REPO_NAME}" --json body || true)
if [ -z "$RELEASE_ISSUE" ]; then
  echo "!!! No release issue found for version ${RELEASE_VERSION}. Please create 'Release ${RELEASE_VERSION}' issue first."
  exit 1
fi

RELEASE_ISSUE_BODY=$(echo "${RELEASE_ISSUE}" | jq -r '.body')

CHANGELOG_FILE="${REPO_ROOT}/CHANGELOG/CHANGELOG-${MAJOR_MINOR}.md"
declare -r CHANGELOG_FILE

# shellcheck disable=SC2016
CHANGELOG=$(echo "${RELEASE_ISSUE_BODY}" | sed -n '/<!-- release-changelog-start -->/,/<!-- release-changelog-end -->/p' | sed -n '/^```markdown$/,/^```$/p' | sed '/^```markdown$/d;/^```$/d')
if [ -z "$CHANGELOG" ]; then
  echo "!!! No changelog found. Please update issue and add changelog."
fi

LATEST_RELEASE_VERSION="$(gh --repo "$MAIN_REMOTE_URL" release list --json name,isLatest -q '.[] | select(.isLatest) | .name')"

echo "Latest release version is ${LATEST_RELEASE_VERSION}"

# Split into LATEST_MAJOR, LATEST_MINOR, LATEST_PATCH
latest_core_version=${LATEST_RELEASE_VERSION#v}
LATEST_MAJOR=$(echo "$latest_core_version" | cut -d. -f1)
LATEST_MINOR=$(echo "$latest_core_version" | cut -d. -f2)

clean_branches=()
function cleanup {
  # Return to the starting branch and delete specified branches
  echo
  echo "+++ Returning to the ${STARTING_BRANCH} branch."
  git checkout -f "${STARTING_BRANCH}" >/dev/null 2>&1 || {
    echo "!!! Failed to return to ${STARTING_BRANCH}. Please check your git status."
    return 1
  }

  if [[ ${#clean_branches[@]} -eq 0 ]]; then
    echo "!!! No branches specified for cleanup."
    return 0
  fi

  for branch in "${clean_branches[@]}"; do
    if [[ -n "${branch}" && -z "${DRY_RUN}" ]]; then
      echo "!!! Deleting branch ${branch}."
      git branch -D "${branch}" >/dev/null 2>&1 || {
        echo "!!! Failed to delete branch ${branch}. It may not exist or is currently checked out."
      }
    else
      echo "!!! Skipping deletion of branch ${branch} because DRY_RUN is set."
      echo "To delete this branch manually:"
      echo "  git branch -D ${branch}"
    fi
  done
}
trap cleanup EXIT

# Read before any branch switch: older release branches may not have this helper.
MARK_STEP_DONE_PY=$(<"${REPO_ROOT}/hack/releasing/mark_step_done.py")

# $1 - version
# $2 - branch
function update_version_and_branch() {
  tmpfile=$(mktemp)
  while IFS= read -r line; do
      # Replace version numbers (vX.Y.Z with v0.13.2)
      if [[ $line =~ v[0-9]+\.[0-9]+\.[0-9]+ ]]; then
          new_line="${line//v[0-9]*\.[0-9]*\.[0-9]*/$1}"
      else
          new_line="$line"
      fi

      # Replace RELEASE_BRANCH value
      if [[ $new_line =~ RELEASE_BRANCH=.* ]]; then
          new_line="RELEASE_BRANCH=$2"
      fi

      # Write the modified line to the temporary file
      echo "$new_line" >> "$tmpfile"
  done < Makefile
  mv "$tmpfile" Makefile
}

# $1 - base branch
# $2 - local branch
# $3 - commit message
function prepare_local_branch() {
  echo "+++ Creating local branch $2"
  git checkout -b "$2" "${UPSTREAM_REMOTE}/$1"
  clean_branches+=("$2")

  # Ensure CHANGELOG dir exists
  mkdir -p "$(dirname "$CHANGELOG_FILE")"

  # Write new changelog and append existing file contents if any
  tmpfile=$(mktemp)
  {
    echo "## ${RELEASE_VERSION}"
    echo ""
    echo "${CHANGELOG}"
    echo ""
    if [ -f "${CHANGELOG_FILE}" ]; then
      cat "${CHANGELOG_FILE}"
    fi
  } > "$tmpfile"
  mv "$tmpfile" "${CHANGELOG_FILE}"

  if [[ "$1" != "main" ]] || [[ "$SKIP_VERSION_UPDATES" == "false" && ( MAJOR -gt LATEST_MAJOR || ( MAJOR -eq LATEST_MAJOR && MINOR -ge LATEST_MINOR ) ) ]]; then
    update_version_and_branch "$RELEASE_VERSION" "$1"
    make prepare-release-branch

    # Update security insights only for main branch PRs.
    if [ "$1" = "main" ]; then
      make update-security-insights GIT_TAG="${RELEASE_VERSION}"
    fi
  fi

  # Freeze the release's docs into a path-based snapshot (site/content/*/v0.X/docs)
  # and add it to the version dropdown. Runs on the main PR for major, minor, AND
  # patch releases -- kept independent of the version-string bump above (which is
  # skipped for older lines via --skip-version-updates) so patch releases still
  # refresh their docs: a new minor creates the snapshot, and a patch to a still-
  # retained minor re-freezes it to the new patch version (e.g. v0.17.7 -> v0.17.8).
  # Skipped only when the line is neither the newest nor an already-retained
  # snapshot (i.e. an out-of-window/unsupported version). Sourced from the release
  # branch; committed on main and flows to the live website branch via the usual
  # main->website merge.
  if [ "$1" = "main" ]; then
    if [[ MAJOR -gt LATEST_MAJOR ]] || [[ MAJOR -eq LATEST_MAJOR && MINOR -ge LATEST_MINOR ]] || [[ -d "site/content/en/v${MAJOR_MINOR}" ]]; then
      hack/releasing/snapshot-docs.py "v${MAJOR_MINOR}" "${UPSTREAM_REMOTE}/${RELEASE_BRANCH}"
    fi
  fi

  git add .
  git commit -m "$3"
}

# $1 - base branch
# $2 - remote branch
function find_open_pr() {
  local rel
  rel="$(basename "$1")"
  local pr_json
  pr_json=$(gh pr list \
    --repo="${MAIN_REPO_ORG}/${MAIN_REPO_NAME}" \
    --state open \
    --base "${rel}" \
    --head "$2" \
    --json number,headRepositoryOwner,headRefName 2>/dev/null || true)
  if [[ -z "${pr_json}" ]]; then
    return 0
  fi
  printf '%s' "${pr_json}" | python3 -c '
import json, sys
owner, branch = sys.argv[1], sys.argv[2]
try:
    prs = json.load(sys.stdin)
except json.JSONDecodeError:
    sys.exit(0)
for pr in prs:
    pr_owner = (pr.get("headRepositoryOwner") or {}).get("login")
    if isinstance(pr_owner, str) and pr_owner.lower() == owner.lower() and pr.get("headRefName") == branch:
        print(pr["number"], end="")
        break
' "${GITHUB_USER}" "$2" || true
}

# $1 - base branch
# $2 - remote branch
# $3 - pr name
# $4 - optional existing open PR number (pass "" if already checked and none found)
function make_pr() {
  local rel
  rel="$(basename "$1")"

  local existing_pr
  if [[ $# -ge 4 ]]; then
    existing_pr="$4"
  else
    existing_pr="$(find_open_pr "$1" "$2")"
  fi
  if [[ -n "${existing_pr}" ]]; then
    echo
    echo "+++ Reusing existing open PR #${existing_pr} (https://github.com/${MAIN_REPO_ORG}/${MAIN_REPO_NAME}/pull/${existing_pr}) (${3}); skipping gh pr create."
    return 0
  fi

  echo
  echo "+++ Creating a pull request on GitHub at ${GITHUB_USER}:$2 for ${rel}"

  pr_text=$(cat <<EOF
#### What type of PR is this?
/kind cleanup
/area release

#### What this PR does / why we need it:
$3.

#### Which issue(s) this PR fixes:
Part of #${RELEASE_ISSUE_NUMBER}

#### Special notes for your reviewer:

#### Does this PR introduce a user-facing change?
\`\`\`release-note
NONE
\`\`\`
EOF
)

   gh pr create --title="$3" --body="${pr_text}" --head "${GITHUB_USER}:$2" --base "${rel}" --repo="${MAIN_REPO_ORG}/${MAIN_REPO_NAME}"
}

# $1 - base branch
# $2 - remote branch
# $3 - local branch
# $4 - pr name
function push_and_create_pr() {
  local rel
  rel="$(basename "$1")"
  local existing_pr
  existing_pr="$(find_open_pr "$1" "$2")"
  SUBMITTED_PR_NUMBER="${existing_pr}"

  if [[ -n "${existing_pr}" ]]; then
    local pr_url="https://github.com/${MAIN_REPO_ORG}/${MAIN_REPO_NAME}/pull/${existing_pr}"
    echo
    echo "+++ An open PR already exists for ${GITHUB_USER}:${2} -> ${rel}: #${existing_pr} (${pr_url})"
    echo "+++ Choose how to proceed:"
    echo "  [o]verwrite - force-push (git push ${FORK_REMOTE} -f ${3}:${2}) to refresh PR #${existing_pr}"
    echo "  [r]euse     - keep remote branch as-is without force-pushing and reuse PR #${existing_pr}"
    echo "  [a]bort     - exit without modifying the remote branch or release issue"
    echo
    read -p "+++ Action? [o]verwrite / [r]euse / [a]bort: " -r
    case "${REPLY}" in
      o|O)
        git push "${FORK_REMOTE}" -f "${3}:${2}"
        make_pr "$1" "$2" "$4" "${existing_pr}"
        ;;
      r|R)
        echo "+++ Keeping existing remote branch without force-pushing."
        make_pr "$1" "$2" "$4" "${existing_pr}"
        ;;
      *)
        echo "Aborting." >&2
        exit 1
        ;;
    esac
    return 0
  fi

  echo
  echo "+++ I'm about to do the following to push to GitHub (and I'm assuming ${FORK_REMOTE} is your personal fork):"
  echo
  echo "  git push ${FORK_REMOTE} -f ${3}:${2}"
  echo

  read -p "+++ Proceed (anything other than 'y' aborts it)? [y/n] " -r
  if ! [[ "${REPLY}" =~ ^[yY]$ ]]; then
    echo "Aborting." >&2
    exit 1
  else
    git push "${FORK_REMOTE}" -f "${3}:${2}"
    make_pr "$1" "$2" "$4" ""
  fi
}

if [[ "$TARGET" == "all" || "$TARGET" == "release" ]]; then
  PREPARE_RELEASE_BRANCH="prepare-${RELEASE_BRANCH}"
  declare -r PREPARE_RELEASE_BRANCH
  PREPARE_RELEASE_BRANCH_UNIQUE="${PREPARE_RELEASE_BRANCH}-$(date +%s)"
  declare -r PREPARE_RELEASE_BRANCH_UNIQUE

  PREPARE_RELEASE_PR_NAME="Prepare release ${RELEASE_VERSION}"
  declare -r PREPARE_RELEASE_PR_NAME

  prepare_local_branch "${RELEASE_BRANCH}" "${PREPARE_RELEASE_BRANCH_UNIQUE}" "${PREPARE_RELEASE_PR_NAME}"

  # A dry run with --target all must still prepare the main branch below.
  if [[ -z "${DRY_RUN}" ]]; then
    SUBMITTED_PR_NUMBER=""
    push_and_create_pr "${RELEASE_BRANCH}" "${PREPARE_RELEASE_BRANCH}" "${PREPARE_RELEASE_BRANCH_UNIQUE}" "${PREPARE_RELEASE_PR_NAME}"
    PREPARE_RELEASE_PR_NUMBER="${SUBMITTED_PR_NUMBER:-$(find_open_pr "${RELEASE_BRANCH}" "${PREPARE_RELEASE_BRANCH}")}"
    if [ -n "$PREPARE_RELEASE_PR_NUMBER" ]; then
      RELEASE_ISSUE_BODY=$(gh issue view "${RELEASE_ISSUE_NUMBER}" --repo="${MAIN_REPO_ORG}/${MAIN_REPO_NAME}" --json body | jq -r '.body')
      ORIG_BODY="${RELEASE_ISSUE_BODY}"
      RELEASE_ISSUE_BODY=${RELEASE_ISSUE_BODY//<!-- PREPARE_PULL_RELEASE -->/#${PREPARE_RELEASE_PR_NUMBER}}
      if UPDATED_BODY=$(printf '%s' "${RELEASE_ISSUE_BODY}" | python3 -c "${MARK_STEP_DONE_PY}" prepare-pull-release && printf x); then
        UPDATED_BODY="${UPDATED_BODY%x}"
      else
        echo "!!! Warning: failed to mark step prepare-pull-release done; continuing with PR link update." >&2
        UPDATED_BODY="${RELEASE_ISSUE_BODY}"
      fi
      RELEASE_ISSUE_BODY="${UPDATED_BODY}"
      if [[ "${RELEASE_ISSUE_BODY}" != "${ORIG_BODY}" ]]; then
        printf '%s' "${RELEASE_ISSUE_BODY}" | gh issue edit "${RELEASE_ISSUE_NUMBER}" --body-file - --repo="${MAIN_REPO_ORG}/${MAIN_REPO_NAME}" || {
          echo "!!! Failed to edit release issue \"${RELEASE_ISSUE_NAME}\": gh issue edit command failed."
        }
      fi
    fi
  else
    echo "!!! Skipping git push, PR creation and issue update because you set DRY_RUN."
  fi
fi

if [[ "$TARGET" == "all" || "$TARGET" == "main" ]]; then
  UPDATE_MAIN_WITH_LATEST_BRANCH="update-main-with-latest-${RELEASE_VERSION}"
  declare -r UPDATE_MAIN_WITH_LATEST_BRANCH
  UPDATE_MAIN_WITH_LATEST_BRANCH_UNIQUE="${UPDATE_MAIN_WITH_LATEST_BRANCH}-$(date +%s)"
  declare -r UPDATE_MAIN_WITH_LATEST_BRANCH_UNIQUE

  UPDATE_MAIN_WITH_LATEST_PR_NAME="Update main with the latest ${RELEASE_VERSION}"

  prepare_local_branch main "${UPDATE_MAIN_WITH_LATEST_BRANCH_UNIQUE}" "${UPDATE_MAIN_WITH_LATEST_PR_NAME}"

  if [[ -n "${DRY_RUN}" ]]; then
    echo "!!! Skipping git push, PR creation and issue update because you set DRY_RUN."
    exit 0
  fi

  SUBMITTED_PR_NUMBER=""
  push_and_create_pr main "${UPDATE_MAIN_WITH_LATEST_BRANCH}" "${UPDATE_MAIN_WITH_LATEST_BRANCH_UNIQUE}" "${UPDATE_MAIN_WITH_LATEST_PR_NAME}"
  PREPARE_MAIN_PR_NUMBER="${SUBMITTED_PR_NUMBER:-$(find_open_pr main "${UPDATE_MAIN_WITH_LATEST_BRANCH}")}"
  if [ -n "$PREPARE_MAIN_PR_NUMBER" ]; then
    RELEASE_ISSUE_BODY=$(gh issue view "${RELEASE_ISSUE_NUMBER}" --repo="${MAIN_REPO_ORG}/${MAIN_REPO_NAME}" --json body | jq -r '.body')
    ORIG_BODY="${RELEASE_ISSUE_BODY}"
    RELEASE_ISSUE_BODY=${RELEASE_ISSUE_BODY//<!-- PREPARE_PULL_MAIN -->/#${PREPARE_MAIN_PR_NUMBER}}
    if UPDATED_BODY=$(printf '%s' "${RELEASE_ISSUE_BODY}" | python3 -c "${MARK_STEP_DONE_PY}" prepare-pull-main && printf x); then
      UPDATED_BODY="${UPDATED_BODY%x}"
    else
      echo "!!! Warning: failed to mark step prepare-pull-main done; continuing with PR link update." >&2
      UPDATED_BODY="${RELEASE_ISSUE_BODY}"
    fi
    RELEASE_ISSUE_BODY="${UPDATED_BODY}"
    if [[ "${RELEASE_ISSUE_BODY}" != "${ORIG_BODY}" ]]; then
      printf '%s' "${RELEASE_ISSUE_BODY}" | gh issue edit "${RELEASE_ISSUE_NUMBER}" --body-file - --repo="${MAIN_REPO_ORG}/${MAIN_REPO_NAME}" || {
        echo "!!! Failed to edit release issue \"${RELEASE_ISSUE_NAME}\": gh issue edit command failed."
      }
    fi
  fi
fi
