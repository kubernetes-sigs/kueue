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
    if [[ -z "${UNIT_COVERAGE_EXCLUDE:-}" ]]; then
        echo "UNIT_COVERAGE_EXCLUDE must use the shared exclusions from hack/make/test.mk" >&2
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
        - name: E2E_COVERAGE_POD_UID
          valueFrom:
            fieldRef:
              fieldPath: metadata.uid
        volumeMounts:
        - name: e2e-coverage
          mountPath: ${E2E_COVERAGE_NODE_DIR}
          subPathExpr: \$(E2E_COVERAGE_POD_UID)
      volumes:
      - name: e2e-coverage
        hostPath:
          path: ${E2E_COVERAGE_NODE_DIR}
          type: Directory" || return 1
    kubectl --kubeconfig="$1" -n "${KUEUE_NAMESPACE}" rollout status \
        "deployment/${KUEUE_DEPLOYMENT_NAME}" --timeout=5m
}

# Save the UIDs and restart counts of manager processes, including replacements
# observed during scale-down. A counter file is written once per normal Go exit.
function e2e_coverage_manager_pods {
    # shellcheck disable=SC2016 # These variables belong to the Go template.
    kubectl --kubeconfig="$1" -n "${KUEUE_NAMESPACE}" get pods -l "$2" \
        --request-timeout="$3" -o go-template='{{range .items}}{{.metadata.uid}} {{range .status.containerStatuses}}{{if eq .name "manager"}}{{if or (ne .state.running nil) (ne .state.terminated nil) (ne .lastState.terminated nil)}}{{.restartCount}}{{end}}{{end}}{{end}}{{"\n"}}{{end}}'
}

# Wait for the controllers to observe zero replicas as well as an empty pod
# selector. A one-time list or kubectl wait --for=delete misses late creations.
function e2e_coverage_stop {
    local kubeconfig=$1 selector=$2 expected=$3 pods replicasets remaining
    pods=$(e2e_coverage_manager_pods "${kubeconfig}" "${selector}" 30s) || return 1
    printf '%s\n' "${pods}" >> "${expected}" || return 1
    kubectl --kubeconfig="${kubeconfig}" -n "${KUEUE_NAMESPACE}" \
        scale deployment "${KUEUE_DEPLOYMENT_NAME}" --replicas=0 --request-timeout=30s || return 1
    local deadline=$((SECONDS + 120))
    while ((SECONDS < deadline)); do
        remaining=$((deadline - SECONDS))
        # ReplicaSets must finish reconciling the scale-down before an empty
        # pod list is conclusive; an earlier create may still be in flight.
        # shellcheck disable=SC2016 # These variables belong to the Go template.
        replicasets=$(kubectl --kubeconfig="${kubeconfig}" -n "${KUEUE_NAMESPACE}" \
            get replicasets -l "${selector}" --request-timeout="${remaining}s" \
            -o go-template='{{range .items}}{{if or .spec.replicas .status.replicas (not .status.observedGeneration)}}{{.metadata.name}}{{"\n"}}{{else if lt .status.observedGeneration .metadata.generation}}{{.metadata.name}}{{"\n"}}{{end}}{{end}}') || return 1
        remaining=$((deadline - SECONDS))
        ((remaining > 0)) || break
        pods=$(e2e_coverage_manager_pods "${kubeconfig}" "${selector}" "${remaining}s") || return 1
        printf '%s\n' "${pods}" >> "${expected}" || return 1
        if [[ -z "${pods}" && -z "${replicasets}" ]]; then
            return 0
        fi
        sleep 1
    done
    echo "Timed out stopping all manager pods and ReplicaSets" >&2
    return 1
}

# $1 kind cluster, $2 kubeconfig. Stop all replicas and wait for their processes
# to exit before copying. Keep raw data even if graceful shutdown fails, but do
# not publish an apparently successful, incomplete profile in that case.
function e2e_coverage_collect {
    local cluster=$1 kubeconfig=$2 selector="" nodes node pod_dirs pod_dir uid restarts counters failed=0
    local cluster_dir="${E2E_COVERAGE_DIR}/$1"
    mkdir -p "${cluster_dir}" || return 1
    # shellcheck disable=SC2016 # These variables belong to the Go template.
    selector=$(kubectl --kubeconfig="${kubeconfig}" -n "${KUEUE_NAMESPACE}" \
        get deployment "${KUEUE_DEPLOYMENT_NAME}" --request-timeout=30s \
        -o go-template='{{range $key, $value := .spec.selector.matchLabels}}{{$key}}={{$value}},{{end}}') || failed=1
    selector=${selector%,}
    if ((failed == 0)) && [[ -n "${selector}" ]]; then
        e2e_coverage_stop "${kubeconfig}" "${selector}" "${cluster_dir}/manager-pods" || failed=1
    else
        echo "Missing manager selector in ${cluster}" >&2
        failed=1
    fi
    if ((failed != 0)); then
        echo "Could not stop all managers in ${cluster}; copying counters flushed so far" >&2
    fi
    nodes=$("${KIND}" get nodes --name "${cluster}") || return 1
    [[ -n "${nodes}" ]] || return 1
    while IFS= read -r node; do
        mkdir -p "${cluster_dir}/${node}" || { failed=1; continue; }
        docker cp "${node}:${E2E_COVERAGE_NODE_DIR}/." \
            "${cluster_dir}/${node}/" || failed=1
    done <<<"${nodes}"
    # Kubelet creates each UID subdirectory with the prepared parent's writable
    # mode. Empty directories or metadata alone cannot confirm a process flush.
    pod_dirs=$(find "${cluster_dir}" -mindepth 2 -maxdepth 2 -type d) || return 1
    [[ -n "${pod_dirs}" ]] || { echo "Missing per-pod manager coverage in ${cluster}" >&2; return 1; }
    while IFS= read -r pod_dir; do
        if [[ -z "$(find "${pod_dir}" -maxdepth 1 -name 'covcounters.*' -type f -print -quit)" || \
              -z "$(find "${pod_dir}" -maxdepth 1 -name 'covmeta.*' -type f -print -quit)" ]]; then
            echo "Missing manager coverage counters or metadata in ${pod_dir}; manager did not flush coverage" >&2
            failed=1
        fi
    done <<<"${pod_dirs}"
    if [[ -f "${cluster_dir}/manager-pods" ]]; then
        while read -r uid restarts; do
            [[ -n "${uid}" && -n "${restarts}" ]] || continue
            counters=$(find "${cluster_dir}" -mindepth 3 -maxdepth 3 -type f \
                -path "*/${uid}/covcounters.*" | wc -l) || { failed=1; continue; }
            if ((counters < restarts + 1)); then
                echo "Missing coverage flush for manager pod ${uid}: ${counters} counters for $((restarts + 1)) processes" >&2
                failed=1
            fi
        done < "${cluster_dir}/manager-pods"
    fi
    return "${failed}"
}

# Merge every process, replica, node and (for MultiKueue) cluster in this run.
function e2e_coverage_profile {
    local metadata inputs="" raw="${E2E_COVERAGE_DIR}/cover.out"
    local -a dirs=()
    if [[ -z "${UNIT_COVERAGE_EXCLUDE:-}" ]]; then
        echo "UNIT_COVERAGE_EXCLUDE must use the shared exclusions from hack/make/test.mk" >&2
        return 1
    fi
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
