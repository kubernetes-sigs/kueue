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

import { type Workload, WorkloadConditionType as Type } from "../types";
import { getWorkloadStatus } from "./workloadStatus";

// Eviction can overlap an active reservation during teardown, or remain true after requeue.
export const getOutcomeCondition = (workload: Workload) => {
  const find = (type: Type, status: "True" | "False") =>
    workload.status?.conditions?.find((c) => c.type === type && c.status === status);
  const status = getWorkloadStatus(workload);
  if (status === Type.Finished) return find(Type.Finished, "True");
  const evicted = find(Type.Evicted, "True");
  if (status === "Pending") {
    const quota = find(Type.QuotaReserved, "False");
    // Releasing quota copies the eviction message into PendingEvaluation (formerly Pending).
    // It is only a new scheduling blocker once the scheduler reports its own reason or message.
    if (
      evicted &&
      (quota?.reason === "PendingEvaluation" || quota?.reason === "Pending") &&
      quota.message === evicted.message
    ) {
      return evicted;
    }
    return quota ?? evicted ?? find(Type.Admitted, "False");
  }
  if (evicted) return evicted;
  if (status === Type.QuotaReserved) {
    const admitted = find(Type.Admitted, "False");
    if (
      admitted &&
      admitted.reason !== "NoReservation" &&
      admitted.reason !== "NoReservationUnsatisfiedChecks"
    ) {
      return admitted;
    }

    // Without UnadmittedWorkloadsObservability, Admitted can still describe the old reservation state.
    const blocked = workload.status?.admissionChecks?.filter((check) => check.state !== "Ready");
    if (blocked?.length) {
      return {
        type: Type.Admitted,
        reason: "UnsatisfiedAdmissionChecks",
        message: `Admission checks not ready: ${blocked.map(({ name, state }) => `${name} (${state})`).join(", ")}.`,
      };
    }
    return find(Type.QuotaReserved, "True");
  }
  return find(Type.Admitted, "True");
};
