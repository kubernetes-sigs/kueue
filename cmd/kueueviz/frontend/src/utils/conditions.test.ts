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
import { hasTrueCondition } from "./conditions";

const target = "Ready";

describe("hasTrueCondition", () => {
  it("returns false if status or conditions are absent", () => {
    expect(hasTrueCondition({}, target)).toBe(false);
    expect(hasTrueCondition({ status: {} }, target)).toBe(false);
    expect(hasTrueCondition(undefined, target)).toBe(false);
  });

  it("matches the condition type and requires True", () => {
    const conditions = [
      { type: "Ready", status: "False" as const },
      { type: "Pending", status: "Unknown" as const },
      { type: "Finished", status: "True" as const },
    ];
    const resource = { status: { conditions } };
    expect(hasTrueCondition(resource, "Ready")).toBe(false);
    expect(hasTrueCondition(resource, "Pending")).toBe(false);
    expect(hasTrueCondition(resource, "Finished")).toBe(true);
    expect(hasTrueCondition(resource, "Missing")).toBe(false);
  });
});
