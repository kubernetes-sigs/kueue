// @vitest-environment jsdom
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

import { afterEach, describe, expect, it } from "vitest";
import "@testing-library/jest-dom/vitest";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import type { KubernetesEvent, Workload } from "../types";
import WorkloadEvictions from "./WorkloadEvictions";

afterEach(cleanup);

const workload = {
  metadata: { uid: "workload-uid" },
  status: {
    schedulingStats: {
      evictions: [{ reason: "PodsReadyTimeout", count: 10, underlyingCause: "WaitForStart" }],
    },
  },
} satisfies Workload;
const eviction = (uid: string, fields: Partial<KubernetesEvent>): KubernetesEvent => ({
  metadata: { uid },
  involvedObject: { uid: workload.metadata.uid },
  reason: "EvictedDueToPodsReadyTimeout",
  ...fields,
});

describe("Eviction timeline", () => {
  it("expands to show only this Workload's eviction Events in chronological order", () => {
    render(
      <WorkloadEvictions
        workload={workload}
        events={[
          eviction("legacy", {
            firstTimestamp: "2026-01-03T04:00:00Z",
            lastTimestamp: "2026-01-03T05:00:00Z",
            count: 2,
          }),
          eviction("series", {
            eventTime: "2026-01-03T02:00:00Z",
            series: { count: 3, lastObservedTime: "2026-01-03T03:00:00Z" },
          }),
          eviction("single", { eventTime: "2026-01-03T01:00:00Z" }),
          eviction("other-workload", { involvedObject: { uid: "earlier-uid" } }),
          eviction("no-uid", { involvedObject: {} }),
          eviction("companion-event", { reason: "Preempted" }),
        ]}
      />
    );
    const summary = screen.getByText("Eviction timeline");
    expect(summary.closest("details")).not.toHaveAttribute("open");
    fireEvent.click(summary);
    expect(summary.closest("details")).toHaveAttribute("open");
    const table = within(screen.getByRole("table", { name: "Eviction timeline" }));
    const cells = table
      .getAllByRole("row")
      .slice(1)
      .map((row) =>
        within(row)
          .getAllByRole("cell")
          .map((c) => c.textContent)
      );
    expect(cells).toEqual([
      ["2026-01-03@01:00:00 UTC", "—", "1", "EvictedDueToPodsReadyTimeout"],
      ["2026-01-03@02:00:00 UTC", "2026-01-03@03:00:00 UTC", "3", "EvictedDueToPodsReadyTimeout"],
      ["2026-01-03@04:00:00 UTC", "2026-01-03@05:00:00 UTC", "2", "EvictedDueToPodsReadyTimeout"],
    ]);
    expect(screen.getByText("10 recorded evictions")).toBeInTheDocument();
  });

  it("can show retained events without statistics and does not invent a missing first observation", () => {
    render(
      <WorkloadEvictions
        workload={{ metadata: workload.metadata }}
        events={[
          eviction("last-only", {
            reason: "Evicted",
            count: 3,
            lastTimestamp: "2026-01-03T05:00:00Z",
          }),
        ]}
      />
    );
    fireEvent.click(screen.getByText("Eviction timeline"));
    const row = within(screen.getByRole("table")).getByRole("row", { name: /Evicted/ });
    expect(
      within(row)
        .getAllByRole("cell")
        .map((c) => c.textContent)
    ).toEqual(["N/A", "2026-01-03@05:00:00 UTC", "3", "Evicted"]);
    expect(screen.queryByText(/3 recorded evictions/)).not.toBeInTheDocument();
  });

  it("distinguishes loading and read errors from a count with no retained events", () => {
    const { rerender } = render(<WorkloadEvictions workload={workload} events={null} />);
    fireEvent.click(screen.getByText("Eviction timeline"));
    expect(screen.getByText("Loading eviction events…")).toBeVisible();
    rerender(<WorkloadEvictions workload={workload} events={null} eventError="Forbidden" />);
    expect(screen.getByText(/Could not load eviction events: Forbidden/)).toBeVisible();
    expect(screen.queryByText(/No matching Kubernetes Events/)).not.toBeInTheDocument();
    rerender(<WorkloadEvictions workload={workload} events={[]} />);
    expect(screen.getByText(/Individual eviction timestamps are unavailable/)).toBeVisible();
    expect(screen.getByRole("heading")).toHaveTextContent("10 recorded evictions");
  });
});
