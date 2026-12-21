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

import { describe, it, expect } from "vitest";
import { formatTaint, formatToleration } from "./taints";
import { type Taint, TaintEffect, type Toleration, TolerationOperator } from "../types";

describe("formatTaint", () => {
  it.each<[name: string, taint: Taint, want: string]>([
    [
      "key, value and effect",
      { key: "gpu", value: "true", effect: TaintEffect.NoSchedule },
      "gpu=true:NoSchedule",
    ],
    [
      "no value",
      { key: "node-role.kubernetes.io/control-plane", effect: TaintEffect.NoSchedule },
      "node-role.kubernetes.io/control-plane:NoSchedule",
    ],
    [
      "empty value from the nodes list",
      { key: "spot", value: "", effect: TaintEffect.NoExecute },
      "spot:NoExecute",
    ],
  ])("%s", (_, taint, want) => {
    expect(formatTaint(taint)).toBe(want);
  });
});

describe("formatToleration", () => {
  it.each<[name: string, toleration: Toleration, want: string]>([
    [
      "Equal with value",
      {
        key: "gpu",
        operator: TolerationOperator.Equal,
        value: "true",
        effect: TaintEffect.NoSchedule,
      },
      "gpu=true:NoSchedule",
    ],
    ["operator omitted", { key: "gpu", value: "true" }, "gpu=true"],
    [
      "Exists with key",
      { key: "spot", operator: TolerationOperator.Exists, effect: TaintEffect.NoSchedule },
      "spot:NoSchedule op=Exists",
    ],
    [
      "Exists without key tolerates everything",
      { operator: TolerationOperator.Exists },
      "op=Exists",
    ],
    [
      "tolerationSeconds",
      {
        key: "node.kubernetes.io/not-ready",
        operator: TolerationOperator.Exists,
        effect: TaintEffect.NoExecute,
        tolerationSeconds: 300,
      },
      "node.kubernetes.io/not-ready:NoExecute op=Exists for 300s",
    ],
  ])("%s", (_, toleration, want) => {
    expect(formatToleration(toleration)).toBe(want);
  });
});
