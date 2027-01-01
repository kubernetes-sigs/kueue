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

import { WorkloadConditionType, type Workload } from "../types";

export const hasTrueCondition = (workload: Workload, type: WorkloadConditionType): boolean =>
  (workload?.status?.conditions || []).some(
    (condition) => condition.type === type && condition.status === "True"
  );

export type WorkloadDisplayStatus = "Finished" | "Admitted" | "QuotaReserved" | "Pending";

// getWorkloadStatus mirrors workload.Status in pkg/workload, which kueuectl
// uses for its STATUS column: Finished, then Admitted, then QuotaReserved,
// otherwise Pending.
export const getWorkloadStatus = (workload: Workload): WorkloadDisplayStatus => {
  if (hasTrueCondition(workload, WorkloadConditionType.Finished)) {
    return "Finished";
  }
  if (hasTrueCondition(workload, WorkloadConditionType.Admitted)) {
    return "Admitted";
  }
  if (hasTrueCondition(workload, WorkloadConditionType.QuotaReserved)) {
    return "QuotaReserved";
  }
  return "Pending";
};

export const getPreemptionReason = (workload: Workload): string | undefined =>
  workload.status?.conditions?.find(
    (c) => c.type === WorkloadConditionType.Preempted && c.status === "True"
  )?.reason;

// podCount sums the pod counts of all pod sets of a workload.
export const podCount = (workload: Workload): number | undefined =>
  workload?.spec?.podSets?.reduce((sum, podSet) => sum + (podSet.count || 0), 0);

export const pendingPodSchedulingCondition = (pod: {
  status?: {
    phase?: string;
    conditions?: { type: string; status: string; reason?: string; message?: string }[];
  };
}) =>
  pod.status?.phase === "Pending"
    ? pod.status.conditions?.find((c) => c.type === "PodScheduled" && c.status === "False")
    : undefined;
