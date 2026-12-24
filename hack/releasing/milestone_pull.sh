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

# Resolved without `git rev-parse` so the file stays sourceable from the test harness.
KUBERNETES_SIGS_KUEUE_PATH="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
declare -r KUBERNETES_SIGS_KUEUE_PATH

# shellcheck source=hack/utils.sh
source "${KUBERNETES_SIGS_KUEUE_PATH}/hack/utils.sh"

MILESTONE_RESULT="not run"
PR_RESULT="not run"
RUN_MILESTONE=""
RUN_PR=""
TEST_INFRA_STARTING_BRANCH=""
TEST_INFRA_WORK_BRANCH=""

function usage() {
  echo "${0} [--create-milestone] [--create-pr] <release-version>"
  echo
  echo "  Create the prow milestone_applier PR in test-infra, and optionally the next minor's milestone."
  echo
  echo "  Examples:"
  echo "    $0 v0.20.0"
  echo "    $0 --create-milestone v0.20.0"
  echo
  echo "  Applies to major and minor releases only; patch releases have no milestone step."
  echo
  echo "  --create-milestone creates only the next minor's milestone, and --create-pr creates only the PR."
  echo "  Pass both to do both, the milestone first. Without either flag only the PR is created."
  echo
  echo "  Set the DRY_RUN environment var to skip the git push and PR creation."
  echo "  When the milestone is also requested, DRY_RUN additionally skips the milestone creation."
  echo "  When DRY_RUN is set the script will leave you in a branch containing the commits."
  echo
  echo "  The next minor's milestone is created by the /create-milestone ChatOps command. Pass --create-milestone"
  echo "  to create it from this script instead; that needs write access to the Kueue repository."
  echo
  echo "  Without a flag, set CREATE_MILESTONE to also create the milestone, or SKIP_PR to skip the PR."
  echo "  With a flag, CREATE_MILESTONE without --create-milestone, or SKIP_PR with --create-pr, is rejected."
  echo
  echo "  Creating the milestone and pushing the PR branch each ask for confirmation; declining stops the run."
  echo "  For a non-interactive run, pipe 'yes y' into the script."
  echo
  echo "  Set KUBERNETES_TEST_INFRA_UPSTREAM_REMOTE (default: upstream) and KUBERNETES_TEST_INFRA_FORK_REMOTE (default: origin)"
  echo "  to override the default remote names to what you have locally."
  echo
  echo "  Set KUBERNETES_REPOS_PATH (default: ../../kubernetes) and KUBERNETES_TEST_INFRA_PATH (default: ../../kubernetes/test-infra)"
  echo "  to override the default kubernetes paths to what you have locally."
}

# derive_values populates the globals every later phase reads.
# $1 - release version, e.g. v0.20.0
function derive_values() {
  RELEASE_VERSION="$1"

  if [[ ! "${RELEASE_VERSION}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo "!!! Invalid release version \"${RELEASE_VERSION}\". It should be a semantic version like v0.20.0."
    return 2
  fi

  IFS='.' read -r MAJOR MINOR PATCH <<< "${RELEASE_VERSION#v}"

  if [ "${PATCH}" -ne 0 ]; then
    echo "!!! ${RELEASE_VERSION} is a patch release. The milestone step applies only to major and minor releases. Nothing to do."
    return 2
  fi

  RELEASED_MINOR="v${MAJOR}.${MINOR}"
  NEXT_MINOR="v${MAJOR}.$((MINOR + 1))"
  RELEASE_BRANCH="release-${MAJOR}.${MINOR}"
  MILESTONE_TITLE="${NEXT_MINOR}"
  PR_TITLE="Kueue: add milestone for ${MAJOR}.${MINOR}"
  PR_BRANCH="kueue-milestone-${MAJOR}.${MINOR}"
}

# select_phases sets RUN_MILESTONE and RUN_PR, and the summary result of each phase that will not run.
# With a phase flag, an environment variable that contradicts it is rejected rather than ignored, so
# --create-pr can guarantee that no milestone is touched.
# $1 - "yes" when --create-milestone was passed
# $2 - "yes" when --create-pr was passed
function select_phases() {
  local want_milestone="$1" want_pr="$2"

  if [[ -z "${want_milestone}" && -z "${want_pr}" ]]; then
    RUN_MILESTONE="${CREATE_MILESTONE:+yes}"
    RUN_PR="yes"
    if [[ -z "${RUN_MILESTONE}" ]]; then
      MILESTONE_RESULT="skipped (use /create-milestone, or set CREATE_MILESTONE)"
    fi
    if [[ -n "${SKIP_PR:-}" ]]; then
      RUN_PR=""
      PR_RESULT="skipped (SKIP_PR)"
    fi
    return 0
  fi

  if [[ -n "${CREATE_MILESTONE:-}" && -z "${want_milestone}" ]]; then
    echo "!!! CREATE_MILESTONE is set but --create-milestone was not passed. Unset it or add the flag."
    return 2
  fi
  if [[ -n "${SKIP_PR:-}" && -n "${want_pr}" ]]; then
    echo "!!! SKIP_PR is set but --create-pr was passed. Unset it or drop the flag."
    return 2
  fi

  RUN_MILESTONE="${want_milestone}"
  RUN_PR="${want_pr}"
  if [[ -z "${RUN_MILESTONE}" ]]; then
    MILESTONE_RESULT="not requested (--create-pr)"
  fi
  if [[ -z "${RUN_PR}" ]]; then
    PR_RESULT="not requested (--create-milestone)"
  fi
}

# read_mapping_state prints "<main-value> <yes|no>" for the milestone_applier Kueue block.
#
# Scoped to the `milestone_applier` section so that any other section keyed
# `kubernetes-sigs/kueue:` is never read.
# Exits 3 when the section, the block, or its `main` entry cannot be found, so an upstream
# restructure surfaces as a refusal rather than an edit against a guess.
#
# $1 - path to the Kueue supplemental plugin config
# $2 - release branch key, e.g. release-0.20
function read_mapping_state() {
  awk -v branch="$2" '
    /^[A-Za-z_][A-Za-z0-9_]*:/ {
      in_section = ($0 ~ /^milestone_applier:[[:space:]]*$/) ? 1 : 0
      in_kueue = 0
      next
    }
    in_section && /^  [^ #]/ {
      in_kueue = ($0 ~ /^  kubernetes-sigs\/kueue:[[:space:]]*$/) ? 1 : 0
      next
    }
    in_kueue && /^    main:[[:space:]]/ { main_val = $2; next }
    in_kueue && $1 == (branch ":") { has_entry = 1; next }
    END {
      if (main_val == "") exit 3
      printf "%s %s\n", main_val, (has_entry ? "yes" : "no")
    }
  ' "$1"
}

# apply_mapping_edit rewrites the `main` mapping and inserts the new release-branch entry
# directly below it, streaming every other byte through unchanged. Exits 3 when nothing
# matched, so a silent no-op can never become an empty pull request.
#
# $1 - input Kueue supplemental plugin config
# $2 - output path
# $3 - next minor, e.g. v0.21
# $4 - release branch key, e.g. release-0.20
# $5 - released minor, e.g. v0.20
# $6 - "yes" when the release-branch entry is already present, so only `main` is bumped.
#      Inserting it again would produce a duplicate mapping key, which is invalid YAML.
function apply_mapping_edit() {
  awk -v next_minor="$3" -v branch="$4" -v released="$5" -v has_entry="${6:-no}" '
    /^[A-Za-z_][A-Za-z0-9_]*:/ {
      in_section = ($0 ~ /^milestone_applier:[[:space:]]*$/) ? 1 : 0
      in_kueue = 0
      print
      next
    }
    in_section && /^  [^ #]/ {
      in_kueue = ($0 ~ /^  kubernetes-sigs\/kueue:[[:space:]]*$/) ? 1 : 0
      print
      next
    }
    in_kueue && /^    main:[[:space:]]/ {
      printf "    main: %s\n", next_minor
      if (has_entry != "yes") {
        printf "    %s: %s\n", branch, released
      }
      edited = 1
      next
    }
    { print }
    END { if (!edited) exit 3 }
  ' "$1" > "$2"
}

# ensure_milestone creates the milestone when absent and leaves any existing one alone, including a
# closed one — reopening it would be a surprising write to state the release team owns. The lookup
# uses state=all so a closed milestone is found rather than duplicated, which GitHub would reject
# with a 422.
#
# $1 - repository, e.g. kubernetes-sigs/kueue
# $2 - milestone title, e.g. v0.21
function ensure_milestone() {
  local repo="$1" title="$2" state

  # Overwritten on every success path, so an errexit abort in either gh call is summarized as FAILED.
  MILESTONE_RESULT="FAILED"

  state=$(gh api "repos/${repo}/milestones?state=all" --paginate \
    | jq -r --arg t "${title}" 'first(.[] | select(.title == $t) | .state) // empty')

  if [[ -n "${state}" ]]; then
    if [[ "${state}" == "closed" ]]; then
      MILESTONE_RESULT="already present (closed, left as-is)"
    else
      MILESTONE_RESULT="already present"
    fi
    echo "+++ Milestone ${title} ${MILESTONE_RESULT}."
    return 0
  fi

  if [[ -n "${DRY_RUN:-}" ]]; then
    MILESTONE_RESULT="skipped (DRY_RUN)"
    echo "!!! Skipping creation of milestone ${title} because you set DRY_RUN."
    return 0
  fi

  local confirm_rc=0
  confirm "create the next minor's milestone" "gh api --method POST repos/${repo}/milestones -f title=${title}" || confirm_rc=$?
  if [[ "${confirm_rc}" -ne 0 ]]; then
    MILESTONE_RESULT=$(unconfirmed_result "${confirm_rc}")
    exit 1
  fi

  echo "+++ Creating milestone ${title} in ${repo}"
  gh api --method POST "repos/${repo}/milestones" -f title="${title}" > /dev/null
  MILESTONE_RESULT="created"
}

# update_release_issue fills the checklist placeholder with the created pull request.
# Failure here is reported but not fatal: the pull request already exists.
# $1 - kueue repository, $2 - test-infra repository, $3 - pull request url
function update_release_issue() {
  local pr_number="${3##*/}"
  local body new_body

  body=$(gh issue view "${RELEASE_ISSUE_NUMBER}" --repo="$1" --json body | jq -r '.body')
  new_body=${body//<!-- MILESTONE_PULL -->/$2#${pr_number}}
  new_body=$(printf '%s' "${new_body}" | python3 "${KUBERNETES_SIGS_KUEUE_PATH}/hack/releasing/mark_step_done.py" milestone-pull)

  if [[ "${new_body}" == "${body}" ]]; then
    echo "!!! The <!-- MILESTONE_PULL --> placeholder was not found in the release issue; leaving the body unchanged."
    return 0
  fi

  printf '%s' "${new_body}" | gh issue edit "${RELEASE_ISSUE_NUMBER}" --body-file - --repo="$1" || {
    echo "!!! Failed to edit release issue \"${RELEASE_ISSUE_NAME}\": gh issue edit command failed."
  }
}

# confirm shows the command about to run and asks before running it, like the sibling release
# scripts. Returns 0 to proceed, 1 when declined, 2 when no answer arrived (stdin closed, as in a
# non-interactive run without `yes y` piped in).
# $1 - what the command does, $2 - the command
function confirm() {
  local reply=""
  echo
  echo "+++ I'm about to do the following to $1:"
  echo
  echo "  $2"
  echo
  read -r -p "+++ Proceed (anything other than 'y' aborts it)? [y/N] " reply || [[ -n "${reply}" ]] || return 2
  [[ "${reply}" =~ ^[yY]$ ]] || return 1
}

# unconfirmed_result prints the summary result for a prompt that confirm did not get a 'y' for. The
# caller then exits 1, like the sibling scripts: a closed stdin must not let a misconfigured job
# finish green, and nothing may run after a declined prompt.
# $1 - confirm's return code
function unconfirmed_result() {
  if [[ "$1" -eq 2 ]]; then
    echo "!!! No answer at the prompt. For a non-interactive run, pipe 'yes y' into the script." >&2
    echo "FAILED (no answer at the prompt)"
    return 0
  fi
  echo "Aborting." >&2
  echo "aborted (declined)"
}

# submit_mapping_pr runs the whole pull request phase against the local test-infra clone.
# $1 - kueue repository, e.g. kubernetes-sigs/kueue
function submit_mapping_pr() {
  local kueue_repo="$1"

  if [[ -z "${GITHUB_USER:-}" ]]; then
    echo "!!! Please export GITHUB_USER=<your-user> (or GH organization, if that's where your fork lives)"
    PR_RESULT="FAILED"
    exit 2
  fi

  if [[ -n "${KUBERNETES_REPOS_PATH:-}" ]]; then
    KUBERNETES_REPOS_PATH=$(resolve_path "${KUBERNETES_REPOS_PATH}")
    if [[ ! -d "${KUBERNETES_REPOS_PATH}" ]]; then
      echo "!!! Invalid value for KUBERNETES_REPOS_PATH: the path \"${KUBERNETES_REPOS_PATH}\" does not exist."
      PR_RESULT="FAILED"
      exit 2
    fi
  else
    KUBERNETES_REPOS_PATH="$(resolve_path "${KUBERNETES_SIGS_KUEUE_PATH}/../../kubernetes")"
  fi

  if [[ -n "${KUBERNETES_TEST_INFRA_PATH:-}" ]]; then
    KUBERNETES_TEST_INFRA_PATH=$(resolve_path "${KUBERNETES_TEST_INFRA_PATH}")
  else
    KUBERNETES_TEST_INFRA_PATH="${KUBERNETES_REPOS_PATH}/test-infra"
  fi
  if [[ ! -d "${KUBERNETES_TEST_INFRA_PATH}" ]]; then
    echo "!!! The path \"${KUBERNETES_TEST_INFRA_PATH}\" does not exist."
    PR_RESULT="FAILED"
    exit 2
  fi

  local plugins_file="config/prow/plugins/kubernetes-sigs/kueue/kueue_pluginconfig.yaml"

  cd "${KUBERNETES_TEST_INFRA_PATH}"

  if git_status=$(git status --porcelain --untracked=no 2>/dev/null) && [[ -n "${git_status}" ]]; then
    echo "!!! Dirty tree in ${KUBERNETES_TEST_INFRA_PATH}. Clean up and try again."
    PR_RESULT="FAILED"
    exit 2
  fi

  local upstream_remote fork_remote test_infra_url test_infra_repo
  upstream_remote=${KUBERNETES_TEST_INFRA_UPSTREAM_REMOTE:-upstream}
  fork_remote=${KUBERNETES_TEST_INFRA_FORK_REMOTE:-origin}
  test_infra_url=$(git remote get-url "${upstream_remote}")
  test_infra_repo="$(get_repo_org "${test_infra_url}")/$(get_repo_name "${test_infra_url}")"

  echo "+++ Fetching ${upstream_remote}..."
  git fetch "${upstream_remote}"

  # A CI checkout can leave a detached HEAD, so fall back to the commit.
  TEST_INFRA_STARTING_BRANCH=$(git symbolic-ref --short HEAD 2>/dev/null || git rev-parse HEAD)

  local existing_pr
  existing_pr=$(gh pr list --repo="${test_infra_repo}" --search "${PR_TITLE} in:title" --json title,url \
    | jq -r --arg t "${PR_TITLE}" 'first(.[] | select(.title == $t) | .url) // empty')
  if [[ -n "${existing_pr}" ]]; then
    PR_RESULT="already open: ${existing_pr}"
    echo "+++ A pull request for this change is already open: ${existing_pr}"
    return 0
  fi

  TEST_INFRA_WORK_BRANCH="${PR_BRANCH}-$(date +%s)"

  echo "+++ Creating local branch ${TEST_INFRA_WORK_BRANCH}"
  git checkout -b "${TEST_INFRA_WORK_BRANCH}" "${upstream_remote}/master"

  if ! git cat-file -e "${upstream_remote}/master:${plugins_file}" 2>/dev/null; then
    echo "!!! ${plugins_file} does not exist in ${upstream_remote}/master."
    PR_RESULT="FAILED"
    exit 2
  fi

  local state main_val has_entry
  if ! state=$(read_mapping_state "${plugins_file}" "${RELEASE_BRANCH}"); then
    echo "!!! Could not locate milestone_applier -> kubernetes-sigs/kueue -> main in ${plugins_file}."
    echo "!!! The upstream file layout has changed; refusing to edit a guess."
    PR_RESULT="FAILED"
    exit 2
  fi
  read -r main_val has_entry <<< "${state}"

  if [[ "${main_val}" == "${NEXT_MINOR}" && "${has_entry}" == "yes" ]]; then
    PR_RESULT="already applied upstream"
    echo "+++ Mapping is already up to date (main: ${main_val}, ${RELEASE_BRANCH} present). Nothing to do."
    return 0
  fi

  if [[ "${main_val}" != "${RELEASED_MINOR}" ]]; then
    echo "!!! Unexpected mapping state: found main: ${main_val}, expected ${RELEASED_MINOR}."
    echo "!!! Refusing to edit. Check ${test_infra_repo} ${plugins_file} before retrying."
    PR_RESULT="FAILED"
    exit 2
  fi

  local tmp_file
  tmp_file=$(mktemp)
  if ! apply_mapping_edit "${plugins_file}" "${tmp_file}" "${NEXT_MINOR}" "${RELEASE_BRANCH}" "${RELEASED_MINOR}" "${has_entry}"; then
    rm -f "${tmp_file}"
    echo "!!! The milestone_applier edit did not match anything in ${plugins_file}. Refusing to open an empty pull request."
    PR_RESULT="FAILED"
    exit 1
  fi
  mv "${tmp_file}" "${plugins_file}"

  git add "${plugins_file}"
  git commit -m "${PR_TITLE}"

  if [[ -n "${DRY_RUN:-}" ]]; then
    PR_RESULT="skipped (DRY_RUN), branch ${TEST_INFRA_WORK_BRANCH} left in place"
    echo "!!! Skipping git push, PR creation and issue update because you set DRY_RUN."
    return 0
  fi

  git --no-pager show --format= HEAD

  local confirm_rc=0
  confirm "push to GitHub (and I'm assuming ${fork_remote} is your personal fork)" \
    "git push ${fork_remote} -f ${TEST_INFRA_WORK_BRANCH}:${PR_BRANCH}" || confirm_rc=$?
  if [[ "${confirm_rc}" -ne 0 ]]; then
    PR_RESULT=$(unconfirmed_result "${confirm_rc}")
    exit 1
  fi

  echo "+++ Pushing ${TEST_INFRA_WORK_BRANCH} to ${fork_remote} as ${PR_BRANCH}"
  git push "${fork_remote}" -f "${TEST_INFRA_WORK_BRANCH}:${PR_BRANCH}"

  local pr_text pr_url
  pr_text=$(cat <<EOF
#### What this PR does / why we need it:
${PR_TITLE}.

#### Which issue(s) this PR fixes:
Part of ${kueue_repo}#${RELEASE_ISSUE_NUMBER}
EOF
)

  echo "+++ Creating a pull request on GitHub at ${GITHUB_USER}:${PR_BRANCH} for master"
  pr_url=$(gh pr create --title="${PR_TITLE}" --body="${pr_text}" \
    --head "${GITHUB_USER}:${PR_BRANCH}" --base master --repo="${test_infra_repo}")

  PR_RESULT="${pr_url}"

  update_release_issue "${kueue_repo}" "${test_infra_repo}" "${pr_url}"
}

# on_exit restores the test-infra clone to the branch the caller started on, then prints the
# per-phase summary. Both halves are reported separately because they are not transactional:
# a created milestone survives a failed pull request, and a retry is expected to find it.
function on_exit() {
  if [[ -n "${TEST_INFRA_WORK_BRANCH}" && -z "${DRY_RUN:-}" ]]; then
    git checkout -f "${TEST_INFRA_STARTING_BRANCH}" > /dev/null 2>&1 || {
      echo "!!! Failed to return to ${TEST_INFRA_STARTING_BRANCH}. Please check your git status."
    }
    git branch -D "${TEST_INFRA_WORK_BRANCH}" > /dev/null 2>&1 || true
  fi

  echo
  echo "+++ Summary for ${RELEASE_VERSION}"
  echo "    milestone ${MILESTONE_TITLE} ......... ${MILESTONE_RESULT}"
  echo "    mapping pull request .... ${PR_RESULT}"
}

function main() {
  local want_milestone="" want_pr="" version=""

  while [[ "$#" -gt 0 ]]; do
    case "$1" in
      --create-milestone)
        want_milestone="yes"
        ;;
      --create-pr)
        want_pr="yes"
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      -*)
        echo "!!! Unknown option \"$1\"."
        usage
        exit 2
        ;;
      *)
        if [[ -n "${version}" ]]; then
          usage
          exit 2
        fi
        version="$1"
        ;;
    esac
    shift
  done

  if [[ -z "${version}" ]]; then
    usage
    exit 2
  fi

  derive_values "${version}" || exit $?
  select_phases "${want_milestone}" "${want_pr}" || exit $?

  local kueue_repo
  kueue_repo="${KUBERNETES_SIGS_KUEUE_MAIN_REPO_ORG}/${KUBERNETES_SIGS_KUEUE_MAIN_REPO_NAME}"

  if ! command -v gh > /dev/null; then
    echo "!!! Can't find 'gh' tool in PATH, please install from https://github.com/cli/cli"
    exit 2
  fi

  if ! command -v python3 > /dev/null; then
    echo "!!! Can't find 'python3' tool in PATH, please install Python 3"
    exit 2
  fi

  if ! gh auth status; then
    echo "!!! gh is not authenticated. Run 'gh auth login' or export GH_TOKEN."
    exit 2
  fi

  # The pull request phase's checks run before any phase, so a run with both phases cannot create the
  # milestone and then stop on a missing release issue.
  if [[ -n "${RUN_PR}" ]]; then
    if ! gh api "repos/${kueue_repo}/branches/${RELEASE_BRANCH}" > /dev/null 2>&1; then
      echo "!!! Branch ${RELEASE_BRANCH} does not exist in ${kueue_repo}. Create the release branch first."
      exit 2
    fi

    RELEASE_ISSUE_NAME="Release ${RELEASE_VERSION}"
    RELEASE_ISSUE_NUMBER=$(gh issue list --repo="${kueue_repo}" --search "in:title ${RELEASE_ISSUE_NAME}" | awk 'NR==1{print $1}' || true)
    if [ -z "${RELEASE_ISSUE_NUMBER}" ]; then
      echo "!!! No release issue found for version ${RELEASE_VERSION}. Please create '${RELEASE_ISSUE_NAME}' issue first."
      exit 2
    fi
  fi

  trap on_exit EXIT

  if [[ -n "${RUN_MILESTONE}" ]]; then
    ensure_milestone "${kueue_repo}" "${MILESTONE_TITLE}"
  fi

  if [[ -n "${RUN_PR}" ]]; then
    submit_mapping_pr "${kueue_repo}"
  fi
}

if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
  KUBERNETES_SIGS_KUEUE_UPSTREAM_REMOTE=${KUBERNETES_SIGS_KUEUE_UPSTREAM_REMOTE:-upstream}
  KUBERNETES_SIGS_KUEUE_MAIN_REPO_ORG=${KUBERNETES_SIGS_KUEUE_MAIN_REPO_ORG:-$(get_repo_org "$(git -C "${KUBERNETES_SIGS_KUEUE_PATH}" remote get-url "$KUBERNETES_SIGS_KUEUE_UPSTREAM_REMOTE")")}
  KUBERNETES_SIGS_KUEUE_MAIN_REPO_NAME=${KUBERNETES_SIGS_KUEUE_MAIN_REPO_NAME:-$(get_repo_name "$(git -C "${KUBERNETES_SIGS_KUEUE_PATH}" remote get-url "$KUBERNETES_SIGS_KUEUE_UPSTREAM_REMOTE")")}
  main "$@"
fi
