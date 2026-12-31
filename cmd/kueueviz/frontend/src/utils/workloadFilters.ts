/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

import { getWorkloadStatus, hasTrueCondition } from "./workloadStatus";
import { type Workload, WorkloadConditionType } from "../types";

export const emptyFilters = {
  namespace: "",
  search: "",
  status: "",
  localQueue: "",
  clusterQueue: "",
  preempted: false,
};

export type WorkloadFilterValues = typeof emptyFilters;

export type WorkloadFilterOptions = {
  localQueues: string[];
  clusterQueues: string[];
};

export const workloadFilterOptions = (items: Workload[]): WorkloadFilterOptions => {
  const values = (field: (w: Workload) => string | undefined) =>
    [...new Set(items.map(field).filter((value): value is string => !!value))].sort();
  return {
    localQueues: values((w) => w.spec?.queueName),
    clusterQueues: values((w) => w.status?.admission?.clusterQueue),
  };
};

// Full snapshots (Workloads and older dashboards) can be searched locally.
// Paginated dashboards perform the same selection before slicing on the server.
export const selectWorkloads = (items: Workload[], filters: WorkloadFilterValues) => {
  const search = filters.search.trim().toLowerCase();
  const created = (w: Workload) => Date.parse(w.metadata?.creationTimestamp ?? "") || 0;
  return items
    .filter(
      (w) =>
        (!filters.namespace || w.metadata?.namespace === filters.namespace) &&
        (!filters.status || getWorkloadStatus(w) === filters.status) &&
        (!filters.localQueue || w.spec?.queueName === filters.localQueue) &&
        (!filters.clusterQueue || w.status?.admission?.clusterQueue === filters.clusterQueue) &&
        (!filters.preempted || hasTrueCondition(w, WorkloadConditionType.Preempted)) &&
        (!search ||
          w.metadata?.name.toLowerCase().includes(search) ||
          w.metadata?.ownerReferences?.some((owner) =>
            `${owner.kind}/${owner.name}`.toLowerCase().includes(search)
          ))
    )
    .sort(
      (a, b) =>
        created(b) - created(a) ||
        (a.metadata?.namespace ?? "").localeCompare(b.metadata?.namespace ?? "") ||
        (a.metadata?.name ?? "").localeCompare(b.metadata?.name ?? "")
    );
};
