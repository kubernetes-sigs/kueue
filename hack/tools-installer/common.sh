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

# Extract the digest while preserving checksum command failures.
sha256() {
    local output
    if command -v sha256sum >/dev/null 2>&1; then
        output=$(sha256sum "$1") || return 1
    else
        output=$(shasum -a 256 "$1") || return 1
    fi
    printf '%s\n' "${output%% *}"
}
