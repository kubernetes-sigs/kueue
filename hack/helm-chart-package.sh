#!/bin/bash

# Copyright 2024 The Kubernetes Authors.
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

DEST_CHART_DIR=${DEST_CHART_DIR:-bin/}

GIT_TAG=${GIT_TAG:-$(git describe --tags --dirty --always)}

STAGING_IMAGE_REGISTRY=${STAGING_IMAGE_REGISTRY:-us-central1-docker.pkg.dev/k8s-staging-images/kueue}
IMAGE_REGISTRY=${IMAGE_REGISTRY:-${STAGING_IMAGE_REGISTRY}}
HELM_CHART_REPO=${HELM_CHART_REPO:-${STAGING_IMAGE_REGISTRY}/charts}

HELM=${HELM:-./bin/helm}
YQ=${YQ:-./bin/yq}
RETRY=${RETRY:-./hack/testing/retry.sh}

readonly k8s_registry="registry.k8s.io/kueue"
# This regex matches only Kueue versions for which the images are
# going to be promoted to registry.k8s.io.
readonly promoted_version_regex='^v([0-9]+)(\.[0-9]+){1,2}$'

if [[ ${GIT_TAG} =~ ${promoted_version_regex} ]]
then
	IMAGE_REGISTRY=${k8s_registry}
fi
# Strip leading v from version
chart_version="${GIT_TAG/#v/}"

WORK_DIR=$(mktemp -d)
readonly WORK_DIR
trap 'rm -rf "$WORK_DIR"' EXIT

KUEUE_CHART_DIR="${WORK_DIR}/charts/kueue"
POPULATOR_CHART_DIR="${WORK_DIR}/cmd/experimental/kueue-populator/charts/kueue-populator"
PRIORITY_BOOSTER_CHART_DIR="${WORK_DIR}/cmd/experimental/kueue-priority-booster/charts/kueue-priority-booster"
readonly KUEUE_CHART_DIR POPULATOR_CHART_DIR PRIORITY_BOOSTER_CHART_DIR

mkdir -p "${WORK_DIR}/charts" "${WORK_DIR}/cmd/experimental/kueue-populator/charts" "${WORK_DIR}/cmd/experimental/kueue-priority-booster/charts"
cp -R charts/kueue "${KUEUE_CHART_DIR}"
cp -R cmd/experimental/kueue-populator/charts/kueue-populator "${POPULATOR_CHART_DIR}"
cp -R cmd/experimental/kueue-priority-booster/charts/kueue-priority-booster "${PRIORITY_BOOSTER_CHART_DIR}"

# Update the image repo, tag and policy
${YQ}  e  ".controllerManager.manager.image.repository = \"${IMAGE_REGISTRY}/kueue\" | .controllerManager.manager.image.tag = \"\" | .controllerManager.manager.image.pullPolicy = \"IfNotPresent\"" -i "${KUEUE_CHART_DIR}/values.yaml"

# Update the KueueViz images repo, tag and policy in values.yaml
${YQ}  e  ".kueueViz.backend.image.repository = \"${IMAGE_REGISTRY}/kueueviz-backend\" | .kueueViz.backend.image.tag = \"\" | .kueueViz.backend.image.pullPolicy = \"IfNotPresent\"" -i "${KUEUE_CHART_DIR}/values.yaml"
${YQ}  e  ".kueueViz.frontend.image.repository = \"${IMAGE_REGISTRY}/kueueviz-frontend\" | .kueueViz.frontend.image.tag = \"\" | .kueueViz.frontend.image.pullPolicy = \"IfNotPresent\"" -i "${KUEUE_CHART_DIR}/values.yaml"

# Update the KueuePopulator repo, tag and policy
${YQ}  e  ".kueuePopulator.image.repository = \"${IMAGE_REGISTRY}/kueue-populator\" | .kueuePopulator.image.tag = \"\" | .kueuePopulator.image.pullPolicy = \"IfNotPresent\"" -i "${POPULATOR_CHART_DIR}/values.yaml"

# Update the kueue-priority-booster repo, tag and policy
${YQ}  e  ".kueuePriorityBooster.image.repository = \"${IMAGE_REGISTRY}/kueue-priority-booster\" | .kueuePriorityBooster.image.tag = \"\" | .kueuePriorityBooster.image.pullPolicy = \"IfNotPresent\"" -i "${PRIORITY_BOOSTER_CHART_DIR}/values.yaml"

# TODO: consider signing it
rm -Rf "${POPULATOR_CHART_DIR}/charts"
rm -f "${POPULATOR_CHART_DIR}/Chart.lock"
rm -Rf "${PRIORITY_BOOSTER_CHART_DIR}/charts"
rm -f "${PRIORITY_BOOSTER_CHART_DIR}/Chart.lock"
${HELM} package --version "${chart_version}" --app-version "${GIT_TAG}" "${KUEUE_CHART_DIR}" -d "${DEST_CHART_DIR}"
${HELM} dependency build "${POPULATOR_CHART_DIR}"
${HELM} package --app-version "${GIT_TAG}" "${KUEUE_CHART_DIR}" -d "${POPULATOR_CHART_DIR}/charts"
${HELM} package --version "${chart_version}" --app-version "${GIT_TAG}" "${POPULATOR_CHART_DIR}" -d "${DEST_CHART_DIR}"
${HELM} dependency build "${PRIORITY_BOOSTER_CHART_DIR}"
${HELM} package --app-version "${GIT_TAG}" "${KUEUE_CHART_DIR}" -d "${PRIORITY_BOOSTER_CHART_DIR}/charts"
${HELM} package --version "${chart_version}" --app-version "${GIT_TAG}" "${PRIORITY_BOOSTER_CHART_DIR}" -d "${DEST_CHART_DIR}"

if [ "$HELM_CHART_PUSH" = "true" ]; then
  readonly helm_push_retriable_errors="503:? Service Unavailable|502:? Bad Gateway|500:? Internal Server Error|too ?many ?requests|connection reset by peer|tls handshake timeout|context deadline exceeded|i/o timeout"
  for chart in kueue kueue-populator kueue-priority-booster; do
    "${RETRY}" \
      --stream \
      --continue-if "grep -qiE '(${helm_push_retriable_errors})' {output}" \
      -- "${HELM}" push "${DEST_CHART_DIR}/${chart}-${chart_version}.tgz" "oci://${HELM_CHART_REPO}"
  done
fi
