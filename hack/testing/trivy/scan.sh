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

# Scans a locally built image with Trivy and fails on any fixed OS or Go
# library vulnerability. Usage: scan.sh <image>

set -o errexit
set -o nounset
set -o pipefail

DOCKER="${DOCKER:-docker}"
SOURCE_DIR="$(cd "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
ROOT_DIR="$(cd "${SOURCE_DIR}/../../.." && pwd -P)"

if [[ "$#" -ne 1 ]]; then
  echo "Usage: $0 <image>" >&2
  exit 1
fi
IMAGE="$1"

TRIVY_IMAGE=$(grep '^FROM' "${SOURCE_DIR}/Dockerfile" | awk '{print $2}')

if ! "${DOCKER}" image inspect "${TRIVY_IMAGE}" >/dev/null 2>&1; then
  echo "Downloading Trivy Docker image..."
  "${ROOT_DIR}/hack/testing/retry.sh" --stream -- "${DOCKER}" pull "${TRIVY_IMAGE}"
fi

# Trivy reads the image from a tarball, so this works with any DOCKER that
# supports "save" and does not need the Docker socket. The work dir is under
# the gitignored bin/ in the repo, not the system temp dir, so it is also
# visible to the container on setups that share only $HOME with a VM (Colima).
mkdir -p "${ROOT_DIR}/bin"
WORK_DIR=$(mktemp -d "${ROOT_DIR}/bin/trivy.XXXXXX")
trap 'rm -rf "${WORK_DIR}"' EXIT
# Run Trivy as the current user, so the files it writes in WORK_DIR can be
# removed on exit.
DOCKER_USER="$(id -u):$(id -g)"
echo "Saving ${IMAGE}..."
"${DOCKER}" save -o "${WORK_DIR}/image.tar" "${IMAGE}"

# Download the vulnerability DB first, with retries, so a network error is not
# reported as a failed scan: Trivy exits 1 for both.
echo "Downloading the Trivy vulnerability DB..."
"${ROOT_DIR}/hack/testing/retry.sh" --stream -- \
  "${DOCKER}" run --rm --user "${DOCKER_USER}" -v "${WORK_DIR}":/work "${TRIVY_IMAGE}" \
  image --download-db-only --no-progress --cache-dir=/work/cache

trivy_args=(
  image
  --input=/work/image.tar
  --cache-dir=/work/cache
  --skip-db-update
  --quiet
  --exit-code=1
  --ignore-unfixed
  "--pkg-types=os,library"
  "--severity=CRITICAL,HIGH,MEDIUM,LOW,UNKNOWN"
)

# A .trivyignore at the repository root silences CVEs that cannot be fixed yet.
if [[ -f "${ROOT_DIR}/.trivyignore" ]]; then
  cp "${ROOT_DIR}/.trivyignore" "${WORK_DIR}/.trivyignore"
  trivy_args+=(--ignorefile=/work/.trivyignore)
fi

echo "Scanning ${IMAGE} with ${TRIVY_IMAGE}..."
# Not retried: exit code 1 also means "vulnerabilities found".
"${DOCKER}" run --rm --user "${DOCKER_USER}" -v "${WORK_DIR}":/work "${TRIVY_IMAGE}" "${trivy_args[@]}"

echo "Trivy scan passed"
