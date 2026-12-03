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
TEST_DIR=$(mktemp -d)
trap 'rm -r "$TEST_DIR"' EXIT
export TEST_DIR

# The fake sleep records each delay instead of waiting.
cat > "$TEST_DIR/sleep" <<'EOF'
#!/usr/bin/env bash
printf '%s ' "$1" >> "$TEST_DIR/delays"
EOF
# The fake command fails until call number OK_ON, then prints "ok".
cat > "$TEST_DIR/flaky" <<'EOF'
#!/usr/bin/env bash
echo x >> "$TEST_DIR/calls"
[[ $(wc -l < "$TEST_DIR/calls") -ge $OK_ON ]] || exit 1
echo ok
EOF
chmod +x "$TEST_DIR/sleep" "$TEST_DIR/flaky"

# Usage: expect_retries NAME OK_ON WANT_STATUS WANT_STDOUT WANT_CALLS WANT_DELAYS [retry.sh flags...]
expect_retries() {
  local name=$1 ok_on=$2 want_status=$3 want_stdout=$4 want_calls=$5 want_delays=$6
  shift 6
  : > "$TEST_DIR/calls"
  : > "$TEST_DIR/delays"

  local got_stdout got_status=0
  got_stdout=$(OK_ON=$ok_on PATH="$TEST_DIR:$PATH" "$PROJECT_DIR/hack/testing/retry.sh" "$@" -- flaky 2>/dev/null) || got_status=$?

  local got_calls got_delays
  got_calls=$(wc -l < "$TEST_DIR/calls" | tr -d ' ')
  got_delays=$(cat "$TEST_DIR/delays")
  if [[ "$got_status" != "$want_status" || "$got_stdout" != "$want_stdout" || "$got_calls" != "$want_calls" || "$got_delays" != "$want_delays" ]]; then
    printf '%s: want status=%s stdout=%q calls=%s delays=%q; got status=%s stdout=%q calls=%s delays=%q\n' \
      "$name" "$want_status" "$want_stdout" "$want_calls" "$want_delays" \
      "$got_status" "$got_stdout" "$got_calls" "$got_delays" >&2
    exit 1
  fi
}

never=100
expect_retries "defaults" "$never" 1 "" 7 "2 4 8 16 32 64 "
expect_retries "success stops retrying" 3 0 "ok" 3 "2 4 "
expect_retries "attempts and delay overrides keep the backoff" "$never" 1 "" 3 "5 10 " --attempts 3 --delay 5
expect_retries "no-exponential keeps the delay constant" "$never" 1 "" 4 "3 3 3 " --attempts 4 --delay 3 --no-exponential
expect_retries "fractional delay keeps the backoff" "$never" 1 "" 4 "0.5 1 2 " --attempts 4 --delay 0.5
expect_retries "max-delay caps exponential backoff" "$never" 1 "" 8 "2 4 8 16 32 60 60 " --attempts 8 --delay 2 --max-delay 60
expect_retries "max-delay supports equals syntax" "$never" 1 "" 5 "2 4 5 5 " --attempts 5 --delay 2 --max-delay=5

# Verify --jitter stays within [delay, next_delay) and respects --max-delay.
: > "$TEST_DIR/calls"
: > "$TEST_DIR/delays"
jitter_status=0
OK_ON=$never PATH="$TEST_DIR:$PATH" "$PROJECT_DIR/hack/testing/retry.sh" --attempts 5 --delay 2 --max-delay 10 --jitter -- flaky 2>/dev/null || jitter_status=$?
if [[ "$jitter_status" != 1 ]]; then
  echo "jitter: want status=1; got $jitter_status" >&2
  exit 1
fi
read -r -a jitter_delays <<< "$(cat "$TEST_DIR/delays")"
if [[ "${#jitter_delays[@]}" -ne 4 ]]; then
  echo "jitter: want 4 delays; got ${#jitter_delays[@]} (${jitter_delays[*]})" >&2
  exit 1
fi
awk -v d0="${jitter_delays[0]}" -v d1="${jitter_delays[1]}" -v d2="${jitter_delays[2]}" -v d3="${jitter_delays[3]}" 'BEGIN {
  if (!(d0 >= 2 && d0 < 4))   { printf "jitter[0]=%s not in [2, 4)\n", d0 > "/dev/stderr"; exit 1 }
  if (!(d1 >= 4 && d1 < 8))   { printf "jitter[1]=%s not in [4, 8)\n", d1 > "/dev/stderr"; exit 1 }
  if (!(d2 >= 8 && d2 < 10))  { printf "jitter[2]=%s not in [8, 10)\n", d2 > "/dev/stderr"; exit 1 }
  if (!(d3 == 10))            { printf "jitter[3]=%s want 10\n", d3 > "/dev/stderr"; exit 1 }
}'

echo "retry.sh tests passed"
