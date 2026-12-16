#!/bin/bash

# Copyright The Kubernetes Authors.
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

# Shared fixtures for the container and local KueueViz e2e runners.
kueueviz_create_pagination_fixtures() {
  local namespace count workload_name i
  # Seed stable, ownerless Workloads for dashboard pagination against the real API.
  # LocalQueues make the namespaces discoverable by the dashboard. A missing
  # ClusterQueue keeps these fixtures pending without creating job pods.
  for namespace in kueueviz-pagination-a kueueviz-pagination-b; do
    kubectl create namespace "${namespace}"
    kubectl create -f - <<EOF
apiVersion: kueue.x-k8s.io/v1beta2
kind: LocalQueue
metadata:
  name: pagination-queue
  namespace: ${namespace}
spec:
  clusterQueue: pagination-missing-cluster-queue
EOF
    count=31
    if [[ "${namespace}" == kueueviz-pagination-b ]]; then
      count=30
    fi
    for ((i=0; i<count; i++)); do
      printf -v workload_name 'wl-%03d' "${i}"
      cat <<EOF
---
apiVersion: kueue.x-k8s.io/v1beta2
kind: Workload
metadata:
  name: ${workload_name}
  namespace: ${namespace}
spec:
  queueName: pagination-queue
  podSets:
  - name: main
    count: 1
    template:
      spec:
        containers:
        - name: main
          image: registry.k8s.io/pause:3.10
EOF
    done | kubectl create -f -
  done
}
