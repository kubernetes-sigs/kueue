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

import { describe, expect, it } from "vitest";
import { getWorkloadStatus, podCount } from "./workloadStatus";
import {
  type Condition,
  type ConditionStatus,
  WorkloadConditionType,
  type Workload,
} from "../types";

const condition = (type: WorkloadConditionType, status: ConditionStatus): Condition => ({
  type,
  status,
  reason: "",
  message: "",
});
const withConditions = (...conditions: Condition[]): Workload => ({
  status: { conditions },
});

describe("getWorkloadStatus", () => {
  it.each<[name: string, workload: Workload, want: string]>([
    ["no status", {}, "Pending"],
    ["no conditions", withConditions(), "Pending"],
    [
      "quota not reserved yet",
      withConditions(condition(WorkloadConditionType.QuotaReserved, "False")),
      "Pending",
    ],
    [
      "quota reserved",
      withConditions(condition(WorkloadConditionType.QuotaReserved, "True")),
      "QuotaReserved",
    ],
    [
      "admitted",
      withConditions(
        condition(WorkloadConditionType.QuotaReserved, "True"),
        condition(WorkloadConditionType.Admitted, "True")
      ),
      "Admitted",
    ],
    [
      "finished after admission",
      withConditions(
        condition(WorkloadConditionType.QuotaReserved, "True"),
        condition(WorkloadConditionType.Admitted, "True"),
        condition(WorkloadConditionType.Finished, "True")
      ),
      "Finished",
    ],
    [
      "evicted and back to pending",
      withConditions(
        condition(WorkloadConditionType.QuotaReserved, "False"),
        condition(WorkloadConditionType.Admitted, "False"),
        condition(WorkloadConditionType.Evicted, "True")
      ),
      "Pending",
    ],
  ])("%s", (_, workload, want) => {
    expect(getWorkloadStatus(workload)).toBe(want);
  });
});

describe("podCount", () => {
  it.each([
    ["no pod sets", { spec: {} }, undefined],
    ["one pod set", { spec: { podSets: [{ count: 3 }] } }, 3],
    ["several pod sets", { spec: { podSets: [{ count: 1 }, { count: 4 }] } }, 5],
  ])("%s", (_description, workload, want) => {
    expect(podCount(workload)).toBe(want);
  });
});
