#!/bin/bash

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

set -e

SOURCE_DIR="$(cd "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
ROOT_DIR="$SOURCE_DIR/../.."
# shellcheck source=hack/testing/e2e-common.sh
source "${SOURCE_DIR}/e2e-common.sh"
# shellcheck source=hack/testing/e2e-kueueviz-common.sh
source "${SOURCE_DIR}/e2e-kueueviz-common.sh"

mkdir -p "${ARTIFACTS}"

# Function to clean up background processes
cleanup() {
  echo "Cleaning up kueueviz processes"
  # The PIDs may be unset if we exit before the processes start (e.g. while
  # waiting for the Kueue webhook), so guard against empty kill arguments.
  if [[ -n "${BACKEND_PID:-}" ]]; then
    kill "${BACKEND_PID}" 2>/dev/null || true
    wait "${BACKEND_PID}" 2>/dev/null || true
  fi
  if [[ -n "${FRONTEND_PID:-}" ]]; then
    kill "${FRONTEND_PID}" 2>/dev/null || true
    wait "${FRONTEND_PID}" 2>/dev/null || true
  fi
  cluster_collect_artifacts "$KIND_CLUSTER_NAME" ""
  cluster_cleanup "$KIND_CLUSTER_NAME"
}

# Set trap to clean up on exit
trap cleanup EXIT

cluster_create "${KIND_CLUSTER_NAME}" "$SOURCE_DIR/$KIND_CLUSTER_FILE" ""
echo Waiting for kind cluster "${KIND_CLUSTER_NAME}" to start...
prepare_kueue_image
cluster_kind_load_kueue_image "${KIND_CLUSTER_NAME}"
kueue_deploy
kubectl create -f "${ROOT_DIR}/cmd/kueueviz/examples/"
kueueviz_create_pagination_fixtures

# Start kueueviz backend
cd "${ROOT_DIR}/cmd/kueueviz/backend"
go build -o bin/kueueviz
./bin/kueueviz & BACKEND_PID=$!
cd -

# Start kueueviz frontend
cd "${ROOT_DIR}/cmd/kueueviz/frontend"
npm install
npm run dev & FRONTEND_PID=$!
cd -

cd "${ROOT_DIR}/test/e2e/kueueviz/"
npm install

# Run Cypress tests for kueueviz frontend
npm run cypress:run
cd -

# Stop the unauthenticated backend before starting the TokenReview backend, which
# may use the same port. Keep the cluster alive; this script owns its cleanup.
kill "${BACKEND_PID}" 2>/dev/null || true
wait "${BACKEND_PID}" || {
  backend_status=$?
  [[ $backend_status -eq 143 ]] || exit "$backend_status"
}
BACKEND_PID=""
"${SOURCE_DIR}/e2e-kueueviz-rbac-bypass.sh" --use-existing-cluster

# The trap will handle cleanup 
