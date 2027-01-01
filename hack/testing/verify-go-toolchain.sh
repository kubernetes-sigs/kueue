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

# Report the Go toolchain in use. When CI is set, fail if cmd/go selected an
# auto-downloaded toolchain from the module cache instead of the image/local
# install. That makes a lagging golang CI image fail loudly instead of silently
# testing an older patch (kubernetes-sigs/kueue#18158).

set -o errexit
set -o nounset
set -o pipefail

GO_CMD=${GO_CMD:-go}
GO_MOD=${GO_MOD:-go.mod}

ci_truthy() {
  case "${CI:-}" in
  1 | true | TRUE | yes | YES | on | ON) return 0 ;;
  *) return 1 ;;
  esac
}

go_mod_version() {
  awk '/^go / { print $2; exit }' "${GO_MOD}"
}

# go1.27.3 / 1.27.0 -> 1.27
go_minor() {
  local v=$1
  v=${v#go}
  awk -F. '{ print $1 "." $2 }' <<<"${v}"
}

# Lexically clean an absolute path: collapse repeated and trailing slashes and
# resolve "." and ".." without touching the filesystem.
clean_path() {
  local part cleaned="" parts
  IFS=/ read -ra parts <<<"$1"
  for part in ${parts[@]+"${parts[@]}"}; do
    case "${part}" in
    "" | .) ;;
    ..) cleaned=${cleaned%/*} ;;
    *) cleaned+="/${part}" ;;
    esac
  done
  printf '%s\n' "${cleaned}"
}

GOVERSION=$("${GO_CMD}" env GOVERSION)
GOTOOLCHAIN=$("${GO_CMD}" env GOTOOLCHAIN)
GOROOT=$("${GO_CMD}" env GOROOT)
GOMODCACHE=$("${GO_CMD}" env GOMODCACHE)

echo "go version: $("${GO_CMD}" version)"
echo "GOVERSION=${GOVERSION} GOTOOLCHAIN=${GOTOOLCHAIN}"
echo "GOROOT=${GOROOT}"

mod_version=$(go_mod_version)
if [[ -z "${mod_version}" ]]; then
  echo "ERROR: no go directive found in ${GO_MOD}" >&2
  exit 1
fi

mod_minor=$(go_minor "${mod_version}")
tool_minor=$(go_minor "${GOVERSION}")
echo "go.mod: go ${mod_version} (minor ${mod_minor}); toolchain minor ${tool_minor}"

# cmd/go joins the toolchain path, which cleans it, while GOMODCACHE keeps the
# raw environment value. Clean it the same way so the prefix match below holds.
GOMODCACHE=$(clean_path "${GOMODCACHE}")
toolchain_root="${GOMODCACHE}/golang.org/toolchain@"
if ci_truthy && [[ "${GOROOT}" == "${toolchain_root}"* ]]; then
  cat >&2 <<EOF
ERROR: CI is using an auto-downloaded Go toolchain at:
  ${GOROOT}
GOTOOLCHAIN=${GOTOOLCHAIN} GOVERSION=${GOVERSION}
go.mod requires go ${mod_version}.

The job image's Go is older than go.mod, so cmd/go fetched a toolchain
(typically the exact go.mod patch, not the latest). Bump the kubernetes/test-infra
golang images for this branch before the go.mod bump.
See DEPENDENCY_LIFECYCLE.md ("Go version bumps").
EOF
  exit 1
fi

if [[ "${tool_minor}" != "${mod_minor}" ]]; then
  echo "WARNING: toolchain minor ${tool_minor} differs from go.mod minor ${mod_minor}" >&2
fi
