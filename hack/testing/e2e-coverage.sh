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

# Sourced by e2e-common.sh. The node directory survives manager pod restarts;
# docker cp also works with the shell-free, nonroot distroless manager image.
E2E_COVERAGE_NODE_DIR=/var/lib/kueue-e2e-coverage

function e2e_coverage_init {
    case "${E2E_COVERAGE:-false}" in
        false) return 0 ;;
        true) ;;
        *) echo "E2E_COVERAGE must be true or false" >&2; return 1 ;;
    esac
    if [[ "${E2E_MODE}" != ci ]]; then
        echo "E2E_COVERAGE requires E2E_MODE=ci: collection stops the manager" >&2
        return 1
    fi
    mkdir -p "${ARTIFACTS}" || return 1
    # Never merge a previous local run's counters or leave its profile on failure.
    E2E_COVERAGE_DIR=$(mktemp -d "${ARTIFACTS}/e2e-coverage.XXXXXX") || return 1
    export E2E_COVERAGE_DIR
    rm -f "${ARTIFACTS}/filtered.cov" "${ARTIFACTS}/filtered.html" "${ARTIFACTS}/junit_coverage.xml"
}

# $1 kind cluster. Prepare every node, including nodes used after a reschedule.
function e2e_coverage_prepare {
    local nodes node
    nodes=$("${KIND}" get nodes --name "$1") || return 1
    [[ -n "${nodes}" ]] || { echo "No kind nodes for coverage in $1" >&2; return 1; }
    while IFS= read -r node; do
        # hostPath does not apply fsGroup ownership. Only this disposable test
        # directory is writable; the manager's root filesystem stays read-only.
        docker exec "${node}" mkdir -p "${E2E_COVERAGE_NODE_DIR}" || return 1
        docker exec "${node}" chmod 0777 "${E2E_COVERAGE_NODE_DIR}" || return 1
    done <<<"${nodes}"
}

# $1 kubeconfig. Both Helm and kustomize installations use this test-only patch.
function e2e_coverage_patch {
    kubectl --kubeconfig="$1" -n "${KUEUE_NAMESPACE}" patch deployment "${KUEUE_DEPLOYMENT_NAME}" \
        --type=strategic --patch "
spec:
  template:
    spec:
      terminationGracePeriodSeconds: 60
      containers:
      - name: manager
        env:
        - name: GOCOVERDIR
          value: ${E2E_COVERAGE_NODE_DIR}
        volumeMounts:
        - name: e2e-coverage
          mountPath: ${E2E_COVERAGE_NODE_DIR}
      volumes:
      - name: e2e-coverage
        hostPath:
          path: ${E2E_COVERAGE_NODE_DIR}
          type: Directory" || return 1
    kubectl --kubeconfig="$1" -n "${KUEUE_NAMESPACE}" rollout status \
        "deployment/${KUEUE_DEPLOYMENT_NAME}" --timeout=5m
}

# $1 kind cluster, $2 kubeconfig. Stop all replicas and wait for their processes
# to exit before copying. Keep raw data even if graceful shutdown fails, but do
# not publish an apparently successful, incomplete profile in that case.
function e2e_coverage_collect {
    local cluster=$1 kubeconfig=$2 selector pods nodes node failed=0
    local -a pod_names=()
    # shellcheck disable=SC2016 # These variables belong to the Go template.
    selector=$(kubectl --kubeconfig="${kubeconfig}" -n "${KUEUE_NAMESPACE}" \
        get deployment "${KUEUE_DEPLOYMENT_NAME}" --request-timeout=30s \
        -o go-template='{{range $key, $value := .spec.selector.matchLabels}}{{$key}}={{$value}},{{end}}') || return 1
    selector=${selector%,}
    [[ -n "${selector}" ]] || { echo "Missing manager selector in ${cluster}" >&2; return 1; }
    kubectl --kubeconfig="${kubeconfig}" -n "${KUEUE_NAMESPACE}" \
        scale deployment "${KUEUE_DEPLOYMENT_NAME}" --replicas=0 --request-timeout=30s || return 1
    pods=$(kubectl --kubeconfig="${kubeconfig}" -n "${KUEUE_NAMESPACE}" \
        get pods -l "${selector}" -o name --request-timeout=30s) || return 1
    if [[ -n "${pods}" ]]; then
        mapfile -t pod_names <<<"${pods}"
        kubectl --kubeconfig="${kubeconfig}" -n "${KUEUE_NAMESPACE}" \
            wait --for=delete "${pod_names[@]}" --timeout=120s || failed=1
    fi
    nodes=$("${KIND}" get nodes --name "${cluster}") || return 1
    [[ -n "${nodes}" ]] || return 1
    while IFS= read -r node; do
        mkdir -p "${E2E_COVERAGE_DIR}/${cluster}/${node}" || return 1
        docker cp "${node}:${E2E_COVERAGE_NODE_DIR}/." \
            "${E2E_COVERAGE_DIR}/${cluster}/${node}/" || failed=1
    done <<<"${nodes}"
    if [[ -z "$(find "${E2E_COVERAGE_DIR}/${cluster}" -name 'covcounters.*' -print -quit)" || \
          -z "$(find "${E2E_COVERAGE_DIR}/${cluster}" -name 'covmeta.*' -print -quit)" ]]; then
        echo "Missing manager coverage counters or metadata in ${cluster}; build the image with E2E_COVERAGE=true" >&2
        return 1
    fi
    return "${failed}"
}

# Merge every process, replica, node and (for MultiKueue) cluster in this run.
function e2e_coverage_profile {
    local metadata inputs="" raw="${E2E_COVERAGE_DIR}/cover.out"
    local -a dirs=()
    : "${UNIT_COVERAGE_EXCLUDE:?use the shared exclusions from hack/make/test.mk}"
    while IFS= read -r metadata; do
        dirs+=("$(dirname "${metadata}")")
    done < <(find "${E2E_COVERAGE_DIR}" -name 'covmeta.*' -type f | sort)
    ((${#dirs[@]} > 0)) || { echo "No manager coverage metadata" >&2; return 1; }
    # A node may contain metadata for several manager builds after a rollout.
    inputs=$(printf '%s\n' "${dirs[@]}" | sort -u | paste -sd, -) || return 1
    "${GO_CMD:-go}" tool covdata textfmt -i="${inputs}" -o="${raw}" || return 1
    grep -Ev "${UNIT_COVERAGE_EXCLUDE}" "${raw}" > "${E2E_COVERAGE_DIR}/filtered.cov" || return 1
    if ! awk 'NR == 1 { if ($0 != "mode: atomic") exit 1; next } END { if (NR < 2) exit 1 }' \
        "${E2E_COVERAGE_DIR}/filtered.cov"; then
        echo "Empty or non-atomic manager coverage profile" >&2
        return 1
    fi
    "${GOPHERAGE:-gopherage}" junit --threshold 0 "${E2E_COVERAGE_DIR}/filtered.cov" \
        > "${E2E_COVERAGE_DIR}/junit.xml" || return 1
    # The aggregate job also publishes unit JUnit; keep their TestGrid rows distinct.
    sed 's/class_name="go_coverage" name="/class_name="e2e_coverage" name="E2E /g' \
        "${E2E_COVERAGE_DIR}/junit.xml" > "${ARTIFACTS}/junit_coverage.xml" || return 1
    mv "${E2E_COVERAGE_DIR}/filtered.cov" "${ARTIFACTS}/filtered.cov" || return 1
    "${GO_CMD:-go}" tool cover -html="${ARTIFACTS}/filtered.cov" -o="${ARTIFACTS}/filtered.html" \
        || echo "WARNING: filtered.html not written" >&2
}
