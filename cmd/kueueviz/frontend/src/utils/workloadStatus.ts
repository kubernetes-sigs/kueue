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

import { ConditionType, type Workload } from "../types";

export const hasTrueCondition = (workload: Workload, type: ConditionType): boolean =>
  (workload?.status?.conditions || []).some(
    (condition) => condition.type === type && condition.status === "True"
  );

// getWorkloadStatus mirrors workload.Status in pkg/workload, which kueuectl
// uses for its STATUS column: Finished, then Admitted, then QuotaReserved,
// otherwise Pending.
export const getWorkloadStatus = (workload: Workload): ConditionType | "Pending" => {
  if (hasTrueCondition(workload, ConditionType.Finished)) {
    return ConditionType.Finished;
  }
  if (hasTrueCondition(workload, ConditionType.Admitted)) {
    return ConditionType.Admitted;
  }
  if (hasTrueCondition(workload, ConditionType.QuotaReserved)) {
    return ConditionType.QuotaReserved;
  }
  return "Pending";
};

export const getPreemptionReason = (workload: Workload): string | undefined =>
  workload.status?.conditions?.find(
    (c) => c.type === ConditionType.Preempted && c.status === "True"
  )?.reason;

// podCount sums the pod counts of all pod sets of a workload.
export const podCount = (workload: Workload): number | undefined =>
  workload?.spec?.podSets?.reduce((sum, podSet) => sum + (podSet.count || 0), 0);
