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

# get_repo_org extracts the repository organization from a Git URL.
# $1 - URL
get_repo_org() {
  local url="$1"
  echo "$url" | awk -F'[:/]' '{sub(/\.git$/, "", $NF); print $(NF-1)}'
}

# get_repo_name extracts the repository name from a Git URL.
# $1 - URL
get_repo_name() {
  local url="$1"
  echo "$url" | awk -F'[:/]' '{sub(/\.git$/, "", $NF); print $NF}'
}

resolve_path() {
  local path="$1"
  local -a stack
  local IFS='/'

  # Make relative paths absolute
  [[ "$path" != /* ]] && path="$PWD/$path"

  read -ra parts <<< "$path"
  for part in "${parts[@]}"; do
    case "$part" in
      '' | '.') continue ;;         # skip empty and '.'
      '..') [[ "${#stack[@]}" -gt 0 ]] && unset 'stack[${#stack[@]}-1]' ;; # pop
      *) stack+=("$part") ;;        # push
    esac
  done

  # Join the stack to form the resolved path
  local resolved="/${stack[*]}"
  echo "${resolved// /\/}"
}

# Returns 0 if version $1 is strictly less than version $2, else 1
function version_less_than() {
  local v1="${1#v}"; v1="${v1%-*}"
  local v2="${2#v}"; v2="${v2%-*}"

  local major1 minor1 patch1
  IFS='.' read -r major1 minor1 patch1 <<< "${v1}"

  local major2 minor2 patch2
  IFS='.' read -r major2 minor2 patch2 <<< "${v2}"

  if (( ${major1:-0} == ${major2:-0} && ${minor1:-0} == ${minor2:-0} )); then
    (( ${patch1:-0} < ${patch2:-0} ))
    return
  fi
  if (( ${major1:-0} == ${major2:-0} )); then
    (( ${minor1:-0} < ${minor2:-0} ))
    return
  fi
  (( ${major1:-0} < ${major2:-0} ))
}

# Prints the first release version that no longer ships the image,
# or nothing if Kueue still releases it.
# The kueue-populator and kueue-priority-booster moved to
# kubernetes-sigs/kueue-addons after v0.21.
# $1 - image name
function image_removed_version() {
  case "$1" in
    kueue-populator | charts/kueue-populator) echo "0.22.0" ;;
    kueue-priority-booster | charts/kueue-priority-booster) echo "0.22.0" ;;
  esac
}

# Returns 0 if the image should be skipped, else 1
# Skips the image if the release version is older than
# the image's initial release version.
# E.g. skip 0.17.7 (< 0.18.0) for kueue-priority-booster.
# Also skips the image if Kueue no longer releases it at the release
# version, see image_removed_version.
# If the image is new (does not have a minimum version defined)
# it will not be skipped.
# $1 - image name
# $2 - release version
# $3 - images file path
function should_skip_image() {
  local name="$1"
  local release_version="$2"
  local images_file_path="$3"

  local removed_version
  removed_version=$(image_removed_version "${name}")
  if [[ -n "${removed_version}" ]] && ! version_less_than "${release_version}" "${removed_version}"; then
    return 0 # Skip, Kueue no longer releases it
  fi

  if [[ ! -f "${images_file_path}" ]]; then
    return 1 # Do not skip if file is missing (failsafe)
  fi

  local min_version
  min_version=$(awk -v name="${name}" '
    $0 ~ "^-[[:space:]]*name:[[:space:]]*" {
      current_name = $3
    }
    current_name == name && match($0, /\[[^\]]*\]/) {
      arr = substr($0, RSTART+1, RLENGTH-2)
      n = split(arr, versions, /,[[:space:]]*/)
      for (i = 1; i <= n; i++) {
        v = versions[i]
        gsub(/^[[:space:]]*"|"[[:space:]]*$/, "", v)
        if (v != "") print v
      }
    }
  ' "${images_file_path}" | sed 's/^v//' | sort -t. -k 1,1n -k 2,2n -k 3,3n | head -n 1)

  if [[ -z "${min_version}" ]]; then
    return 1 # Do not skip if no historical promotions exist (e.g. brand new image)
  fi

  if version_less_than "${release_version}" "${min_version}"; then
    return 0 # Skip
  fi

  return 1 # Do not skip
}

