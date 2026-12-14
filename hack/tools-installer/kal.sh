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

# shellcheck source=hack/tools-installer/common.sh
source "$(dirname "${BASH_SOURCE[0]}")/common.sh"

binary=$1
linter=$2
version=$3
shift 3
go_cmd=${GO_CMD:-go}
config_dir=hack/testing/kal-linter
identity=$({
    "$go_cmd" env GOVERSION GOHOSTOS GOHOSTARCH
    echo "$version"
    cat "$config_dir/.custom-gcl.yaml"
    "$linter" version
} | cksum)
marker="$binary.source-version"

if [[ -x "$binary" && -f "$marker" ]]; then
    digest=$(sha256 "$binary") || digest=
    if [[ -n "$digest" && "$(sed -n '1p' "$marker")" == "$identity" && "$(sed -n '2p' "$marker")" == "$digest" ]]; then
        exit 0
    fi
fi

# The custom builder runs in golangci-lint's module; keep Kueue's selected Go toolchain.
toolchain=$("$go_cmd" env GOVERSION)
(cd "$config_dir" && GOTOOLCHAIN="$toolchain" "$@" "$linter" custom --version "$version")
# Another worktree can replace the shared binary as soon as it is moved.
staged_binary="$config_dir/bin/golangci-lint-kube-api-linter"
digest=$(sha256 "$staged_binary") || { echo "Could not calculate SHA-256 for $staged_binary" >&2; exit 1; }
mv "$staged_binary" "$binary"
printf '%s\n%s\n' "$identity" "$digest" > "$marker"
