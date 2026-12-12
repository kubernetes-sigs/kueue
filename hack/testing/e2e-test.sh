#!/usr/bin/env bash

# Copyright 2022 The Kubernetes Authors.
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

SOURCE_DIR="$(cd "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
ROOT_DIR="$SOURCE_DIR/../.."

# shellcheck source=hack/testing/e2e-common.sh
source "${SOURCE_DIR}/e2e-common.sh"

function cleanup {
    local exit_code=$?
    e2e_timed_log_unfinished "${exit_code}"

    # Deleting the cluster under an in-flight "kind create" SIGKILLs "kubeadm join",
    # which surfaces as "exit status 137" and hides the real failure (#14673).
    # Waiting is the only option: "timeout" escapes our process group and
    # "kubeadm" runs inside the node container.
    if [ -n "${STARTUP_PID:-}" ] && kill -0 "$STARTUP_PID" 2>/dev/null; then
        echo "Exiting (code ${exit_code}) while the cluster bring-up is still running; waiting for it to finish before teardown."
        wait "$STARTUP_PID" || true
    fi

    if [ ! -d "$ARTIFACTS" ]; then
        mkdir -p "$ARTIFACTS"
    fi

    cluster_collect_artifacts "$KIND_CLUSTER_NAME" ""

    if [[ "${E2E_COVERAGE:-false}" == true ]]; then
        if e2e_coverage_collect "$KIND_CLUSTER_NAME" ""; then
            e2e_coverage_profile || { ((exit_code != 0)) || exit_code=1; }
        else
            ((exit_code != 0)) || exit_code=1
        fi
    fi

    if e2e_should_delete_cluster; then
        cluster_cleanup "$KIND_CLUSTER_NAME" || echo "WARNING: failed to delete kind cluster '$KIND_CLUSTER_NAME'" >&2
    else
        echo "Keeping kind cluster '$KIND_CLUSTER_NAME' (E2E_MODE=${E2E_MODE})."
        echo "To delete it:"
        echo "  kind delete clusters $KIND_CLUSTER_NAME"
    fi
    exit "$exit_code"
}

function startup {
    if [ ! -d "$ARTIFACTS" ]; then
        mkdir -p "$ARTIFACTS"
    fi
    ensure_kind_cluster "$KIND_CLUSTER_NAME" "$SOURCE_DIR/$KIND_CLUSTER_FILE" ""
}

trap cleanup EXIT
# Compiling the suite is CPU-bound while cluster bring-up leaves most of the CPU
# idle, so compile in the background and run the compiled binary afterwards.
e2e_timed compile_e2e "$GINKGO" build -r ./test/e2e/"${E2E_TARGET_FOLDER}" &
COMPILE_PID=$!
e2e_timed build_kind_node_image build_kind_node_image
# Cluster creation and image pulls run in parallel; "wait_for_cluster" shows how
# long the pulls left the run waiting for the cluster.
e2e_timed create_cluster startup &
STARTUP_PID=$!
e2e_timed prepare_docker_images prepare_docker_images
# A bare "wait" reports success no matter how the background job exited, which
# would let the run continue without a cluster.
e2e_timed wait_for_cluster wait "$STARTUP_PID"
STARTUP_PID=""
kind_load "$KIND_CLUSTER_NAME" ""
e2e_timed kueue_deploy kueue_deploy

if [[ -n ${PROMETHEUS_OPERATOR_VERSION:-} && ("$GINKGO_ARGS" =~ feature:prometheus || ! "$GINKGO_ARGS" =~ "--label-filter") ]]; then
    deploy_kueue_prometheus_config ""
fi

# "wait_for_compile" shows how long the run waited for the suite to compile.
e2e_timed wait_for_compile wait "$COMPILE_PID"
# Ginkgo runs a compiled suite from the binary's directory, so the binary stays in
# the package directory for the suite's relative paths to resolve.
mapfile -t E2E_TEST_BINARIES < <(find ./test/e2e/"${E2E_TARGET_FOLDER}" -name '*.test' | sort)
e2e_timed ginkgo run_e2e_ginkgo --json-report=e2e.json --output-dir="$ARTIFACTS" -v \
    "${E2E_TEST_BINARIES[@]}"
"${E2E_BIN_DIR}/ginkgo-top" -i "$ARTIFACTS/e2e.json" > "$ARTIFACTS/e2e-top.yaml"

# Runs after the main suite so the two cannot interfere, and only with the policies
# installed, which is what it asserts. Label filters select main-suite specs, so drop them.
if [[ -n ${E2E_EXTRA_TARGET_FOLDER:-} ]] && e2e_is_truthy "${E2E_NETWORK_POLICIES:-}"; then
    GINKGO_ARGS="" run_e2e_ginkgo --json-report="${E2E_EXTRA_TARGET_FOLDER}.json" \
        --output-dir="$ARTIFACTS" -v ./test/e2e/"${E2E_EXTRA_TARGET_FOLDER}"/...
fi
