#!/bin/bash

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

# Usage: shard-integration-tests.sh <shard_index> <total_shards> [target_pattern]
# Assign longest suites first to the lightest shard. Break duration ties by
# package path and load ties by shard index. New packages use the lower median
# measured duration. Stdout contains Ginkgo paths; diagnostics go to stderr.

# Temporary CI control: use the original assignment for a matched runtime sample.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
bash "$SCRIPT_DIR/shard_test_packages.sh" "$1" "$2" "${3:-./test/integration/singlecluster/...}" \
    | sed 's|^sigs.k8s.io/kueue/|./|'
exit

set -o errexit
set -o nounset
set -o pipefail

SHARD_INDEX=${1:-}
TOTAL_SHARDS=${2:-}
TARGET_PATTERN=${3:-./test/integration/singlecluster/...}
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DURATIONS_FILE=${INTEGRATION_TEST_PACKAGE_DURATIONS:-${SCRIPT_DIR}/integration_test_package_durations.txt}

# Bound input length before decimal conversion to avoid octal parsing and overflow.
if [[ ! "$SHARD_INDEX" =~ ^[0-9]{1,2}$ || ! "$TOTAL_SHARDS" =~ ^[0-9]{1,2}$ ]]; then
    echo "Error: SHARD_INDEX and TOTAL_SHARDS must be integers between 0 and 16." >&2
    exit 1
fi
SHARD_INDEX=$((10#$SHARD_INDEX))
TOTAL_SHARDS=$((10#$TOTAL_SHARDS))
if (( TOTAL_SHARDS < 1 || TOTAL_SHARDS > 16 || SHARD_INDEX >= TOTAL_SHARDS )); then
    echo "Error: require 1 <= TOTAL_SHARDS <= 16 and 0 <= SHARD_INDEX < TOTAL_SHARDS." >&2
    exit 1
fi

TMP_DIR=$(mktemp -d)
trap 'rm -r "$TMP_DIR"' EXIT

# Reject corrupt weights instead of silently changing assignments. Stale entries
# for deleted packages are harmless: discovery remains the source of membership.
awk '
    /^[[:space:]]*#/ || NF == 0 { next }
    NF != 2 || $1 !~ /^sigs[.]k8s[.]io\/kueue\// || $2 !~ /^[0-9]+$/ || $2 <= 0 || $2 > 86400000 || seen[$1]++ {
        print "Error: invalid or duplicate package duration at line " NR > "/dev/stderr"
        failed = 1
        next
    }
    { print $1, $2; count++ }
    END { if (failed || count == 0) exit 1 }
' "$DURATIONS_FILE" > "$TMP_DIR/durations"
DEFAULT_MS=$(sort -k2,2n "$TMP_DIR/durations" | awk '{ a[NR] = $2 } END { print a[int((NR + 1) / 2)] }')

# Check discovery before consuming output: a failed go list may emit partial results.
go list "$TARGET_PATTERN" > "$TMP_DIR/discovered"
sed '/^[[:space:]]*$/d' "$TMP_DIR/discovered" > "$TMP_DIR/packages"
if [[ ! -s "$TMP_DIR/packages" ]]; then
    echo "Error: discovered 0 packages for $TARGET_PATTERN." >&2
    exit 1
fi
awk -v default_ms="$DEFAULT_MS" '
    NR == FNR { weight[$1] = $2; next }
    { print (($1 in weight) ? weight[$1] : default_ms), $1 }
' "$TMP_DIR/durations" "$TMP_DIR/packages" | LC_ALL=C sort -k1,1nr -k2,2 > "$TMP_DIR/ranked"

load=()
count=()
for ((i = 0; i < TOTAL_SHARDS; i++)); do
    load[i]=0
    count[i]=0
done

while read -r weight pkg; do
    best=0
    for ((i = 1; i < TOTAL_SHARDS; i++)); do
        if (( load[i] < load[best] )); then
            best=$i
        fi
    done
    load[best]=$((load[best] + 10#$weight))
    count[best]=$((count[best] + 1))
    marker=" "
    if (( best == SHARD_INDEX )); then
        marker="*"
        printf '%s\n' "${pkg/#sigs.k8s.io\/kueue\//./}"
    fi
    printf '[%s] [Shard %d] %s (%sms)\n' "$marker" "$best" "$pkg" "$weight" >&2
done < "$TMP_DIR/ranked"

for ((i = 0; i < TOTAL_SHARDS; i++)); do
    printf 'Shard %d: %d packages, estimated suite time %dms\n' "$i" "${count[i]}" "${load[i]}" >&2
done
