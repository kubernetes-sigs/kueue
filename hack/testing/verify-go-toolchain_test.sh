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
SCRIPT="${PROJECT_DIR}/hack/testing/verify-go-toolchain.sh"
TEST_DIR=$(mktemp -d)
trap 'rm -r "$TEST_DIR"' EXIT

mkdir -p "${TEST_DIR}/mod" "${TEST_DIR}/local/go"
cat >"${TEST_DIR}/go.mod" <<'EOF'
module example.com/kueue-toolchain-test

go 1.27.0
EOF

# Usage: install_fake_go GOVERSION GOROOT [GOTOOLCHAIN] [GOMODCACHE]
install_fake_go() {
  local goversion=$1 goroot=$2 gotoolchain=${3:-auto} gomodcache=${4:-${TEST_DIR}/mod}
  cat >"${TEST_DIR}/go" <<EOF
#!/usr/bin/env bash
set -o errexit
set -o nounset
set -o pipefail
case "\${1:-}" in
version)
  echo "go version ${goversion} linux/amd64"
  ;;
env)
  shift
  for key in "\$@"; do
    case "\$key" in
    GOVERSION) printf '%s\n' "${goversion}" ;;
    GOTOOLCHAIN) printf '%s\n' "${gotoolchain}" ;;
    GOROOT) printf '%s\n' "${goroot}" ;;
    GOMODCACHE) printf '%s\n' "${gomodcache}" ;;
    *) printf '\n' ;;
    esac
  done
  ;;
*)
  echo "unexpected go args: \$*" >&2
  exit 2
  ;;
esac
EOF
  chmod +x "${TEST_DIR}/go"
}

# Usage: run_check NAME EXPECT_STATUS CI_VALUE
run_check() {
  local name=$1 expect=$2 ci_value=$3
  local status=0
  local out
  out=$(CI="${ci_value}" GO_CMD="${TEST_DIR}/go" GO_MOD="${TEST_DIR}/go.mod" \
    bash "${SCRIPT}" 2>&1) || status=$?
  if [[ "${status}" -ne "${expect}" ]]; then
    printf '%s: want status=%s; got %s\n%s\n' "${name}" "${expect}" "${status}" "${out}" >&2
    exit 1
  fi
  printf '%s\n' "${out}"
}

downloaded_root="${TEST_DIR}/mod/golang.org/toolchain@v0.0.1-go1.27.0.linux-amd64"
local_root="${TEST_DIR}/local/go"

install_fake_go go1.27.3 "${local_root}"
out=$(run_check "local toolchain in CI" 0 true)
grep -q "go version: go version go1.27.3" <<<"${out}"
grep -q "GOVERSION=go1.27.3 GOTOOLCHAIN=auto" <<<"${out}"
grep -q "go.mod: go 1.27.0" <<<"${out}"

install_fake_go go1.27.0 "${downloaded_root}"
run_check "downloaded toolchain outside CI is allowed" 0 "" >/dev/null
out=$(run_check "downloaded toolchain in CI fails" 1 true)
grep -q "auto-downloaded Go toolchain" <<<"${out}"
grep -q "DEPENDENCY_LIFECYCLE.md" <<<"${out}"

install_fake_go go1.28.1 "${local_root}"
out=$(run_check "newer minor warns but passes" 0 true)
grep -q "WARNING: toolchain minor 1.28 differs from go.mod minor 1.27" <<<"${out}"

# Truthy CI values used elsewhere in the Makefile.
install_fake_go go1.27.0 "${downloaded_root}"
run_check "CI=1 fails on download" 1 1 >/dev/null
run_check "CI=YES fails on download" 1 YES >/dev/null

# A trailing slash in GOMODCACHE must not hide an auto-downloaded toolchain.
install_fake_go go1.27.0 "${downloaded_root}" auto "${TEST_DIR}/mod/"
run_check "GOMODCACHE with trailing slash fails on download" 1 true >/dev/null
install_fake_go go1.27.0 "${downloaded_root}" auto "${TEST_DIR}/mod//"
run_check "GOMODCACHE with repeated trailing slashes fails on download" 1 true >/dev/null

# Go cleans the toolchain path, so GOMODCACHE with repeated separators or
# dot components must still match it.
install_fake_go go1.27.0 "${downloaded_root}" auto "${TEST_DIR}//mod"
run_check "GOMODCACHE with repeated separators fails on download" 1 true >/dev/null
install_fake_go go1.27.0 "${downloaded_root}" auto "${TEST_DIR}/mod/../mod"
run_check "GOMODCACHE with .. fails on download" 1 true >/dev/null
install_fake_go go1.27.0 "${downloaded_root}" auto "${TEST_DIR}/./mod/."
run_check "GOMODCACHE with . fails on download" 1 true >/dev/null
install_fake_go go1.27.3 "${local_root}" auto "${TEST_DIR}//mod/"
run_check "GOMODCACHE with repeated separators passes for local toolchain" 0 true >/dev/null

# GO_CMD paths with spaces must stay a single executable (see installers).
spaced_go="${TEST_DIR}/Go SDK"
mkdir -p "${spaced_go}"
install_fake_go go1.27.3 "${local_root}"
mv "${TEST_DIR}/go" "${spaced_go}/go"
status=0
out=$(CI=true GO_CMD="${spaced_go}/go" GO_MOD="${TEST_DIR}/go.mod" bash "${SCRIPT}" 2>&1) || status=$?
if [[ "${status}" -ne 0 ]]; then
  printf 'GO_CMD with spaces: want status=0; got %s\n%s\n' "${status}" "${out}" >&2
  exit 1
fi
grep -q "GOVERSION=go1.27.3" <<<"${out}"

echo "verify-go-toolchain tests passed"
