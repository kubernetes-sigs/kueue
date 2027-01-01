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
import {
  emptyFilters,
  selectWorkloads,
  workloadFilterOptions,
  type WorkloadFilterValues,
} from "./workloadFilters";
import type { Workload } from "../types";

const items = [
  {
    metadata: { namespace: "ops", name: "report", creationTimestamp: "2026-02-01T00:00:00Z" },
    spec: { queueName: "interactive" },
    status: {
      conditions: [{ type: "Preempted", status: "True", reason: "Preempted", message: "" }],
    },
  },
  {
    metadata: {
      namespace: "science",
      name: "train-gpu",
      creationTimestamp: "2026-02-02T00:00:00Z",
      ownerReferences: [{ kind: "RayJob", name: "resnet" }],
    },
    spec: { queueName: "batch" },
    status: {
      admission: { clusterQueue: "gpu" },
      conditions: [
        { type: "QuotaReserved", status: "True", reason: "QuotaReserved", message: "" },
        { type: "Admitted", status: "True", reason: "Admitted", message: "" },
        { type: "Finished", status: "True", reason: "Succeeded", message: "" },
      ],
    },
  },
  {
    metadata: { namespace: "ops", name: "load", creationTimestamp: "2026-02-01T00:00:00Z" },
    spec: { queueName: "batch" },
  },
] satisfies Workload[];

describe("selectWorkloads", () => {
  it.each<[string, Partial<WorkloadFilterValues>, string[]]>([
    ["newest first with deterministic ties", {}, ["train-gpu", "load", "report"]],
    ["namespace", { namespace: "ops" }, ["load", "report"]],
    ["local queue", { localQueue: "batch" }, ["train-gpu", "load"]],
    ["admitted cluster queue", { clusterQueue: "gpu" }, ["train-gpu"]],
    ["preempted", { preempted: true }, ["report"]],
    ["workload name", { search: "  IN-GpU  " }, ["train-gpu"]],
    ["owner kind/name", { search: "RAYjob/res" }, ["train-gpu"]],
    [
      "finished takes precedence over admission and reservation",
      { status: "Finished" },
      ["train-gpu"],
    ],
  ])("filters and orders by %s", (_, filters, want) => {
    expect(
      selectWorkloads(items, { ...emptyFilters, ...filters }).map((w) => w.metadata?.name)
    ).toEqual(want);
  });
});

describe("workloadFilterOptions", () => {
  it("lists distinct nonempty queue names in sorted order", () => {
    expect(workloadFilterOptions(items)).toEqual({
      localQueues: ["batch", "interactive"],
      clusterQueues: ["gpu"],
    });
  });
});
