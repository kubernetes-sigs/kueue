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

import { afterEach, describe, it, expect, vi } from "vitest";
import "@testing-library/jest-dom/vitest";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { cleanup, render, screen, within } from "@testing-library/react";
import { mockWebSocket, renderAtRoute } from "../testing/helpers";

vi.mock("../hooks/useWebSocket", () => ({
  default: vi.fn(),
}));

vi.mock("../components/ViewYamlButton", () => ({
  default: ({ resourceType, resourceName, namespace }) => (
    <span>{`yaml:${resourceType}:${namespace}/${resourceName}`}</span>
  ),
}));

import WorkloadDetail from "./WorkloadDetail";
import { compareEvents, formatEventTimestamp, getEventTimestamp } from "../utils/events";

afterEach(cleanup);

describe("formatEventTimestamp", () => {
  it("formats a valid timestamp in UTC", () => {
    expect(formatEventTimestamp("2026-06-26T10:27:28Z")).toBe("2026-06-26@10:27:28 UTC");
  });

  it.each([
    ["undefined", undefined],
    ["null", null],
    ["an empty string", ""],
    ["an invalid date string", "not-a-timestamp"],
    ["an out-of-range date", "275760-09-13T00:00:00.001Z"],
  ])("returns N/A for %s", (_description, timestamp) => {
    expect(formatEventTimestamp(timestamp)).toBe("N/A");
  });
});

describe("getEventTimestamp", () => {
  it("prefers firstTimestamp for legacy events", () => {
    expect(
      getEventTimestamp({
        firstTimestamp: "2026-06-26T10:27:28Z",
        eventTime: "2026-06-26T11:00:00.000000Z",
        lastTimestamp: "2026-06-26T10:30:00Z",
      })
    ).toBe("2026-06-26T10:27:28Z");
  });

  it("falls back to eventTime for modern events", () => {
    expect(
      getEventTimestamp({
        eventTime: "2026-06-26T11:00:00.000000Z",
      })
    ).toBe("2026-06-26T11:00:00.000000Z");
  });

  it("falls back to lastTimestamp when earlier fields are absent", () => {
    expect(
      getEventTimestamp({
        lastTimestamp: "2026-06-26T10:30:00Z",
      })
    ).toBe("2026-06-26T10:30:00Z");
  });

  it.each([
    ["undefined event", undefined],
    ["empty event", {}],
  ])("returns empty string for %s", (_description, event) => {
    expect(getEventTimestamp(event)).toBe("");
  });
});

describe("compareEvents", () => {
  it("sorts valid timestamps newest first and invalid timestamps last", () => {
    const events = [
      { metadata: { name: "invalid" }, reason: "A", firstTimestamp: "not-a-timestamp" },
      { metadata: { name: "older" }, reason: "C", firstTimestamp: "2026-06-26T10:00:00Z" },
      { metadata: { name: "missing" }, reason: "B" },
      { metadata: { name: "newer" }, reason: "D", eventTime: "2026-06-26T11:00:00Z" },
    ];

    expect([...events].sort(compareEvents).map((event) => event.metadata.name)).toEqual([
      "newer",
      "older",
      "invalid",
      "missing",
    ]);
  });

  it("uses reason and name to order events with equal timestamps", () => {
    const timestamp = "2026-06-26T10:00:00Z";
    const events = [
      { metadata: { name: "b" }, reason: "Same", firstTimestamp: timestamp },
      { metadata: { name: "a" }, reason: "Same", firstTimestamp: timestamp },
      { metadata: { name: "c" }, reason: "Earlier", firstTimestamp: timestamp },
    ];

    expect([...events].sort(compareEvents).map((event) => event.metadata.name)).toEqual([
      "c",
      "a",
      "b",
    ]);
  });
});

const WORKLOAD_URL = "/ws/workload/ns-1/wl-1";
const EVENTS_URL = `${WORKLOAD_URL}/events`;

const workload = (overrides = {}) => ({
  metadata: { name: "wl-1", namespace: "ns-1" },
  spec: {
    queueName: "lq-1",
    priority: 7,
    podSets: [{ count: 2 }, { count: 3 }],
  },
  clusterQueueName: "cq-1",
  ...overrides,
});

const event = (uid, overrides = {}) => ({
  metadata: { uid },
  type: "Normal",
  reason: "Admitted",
  message: `message ${uid}`,
  firstTimestamp: "2026-01-02T03:04:05Z",
  ...overrides,
});

const renderPage = ({ workloadResponse, eventsResponse } = {}) => {
  mockWebSocket({
    [WORKLOAD_URL]: workloadResponse ?? { data: workload(), error: null },
    [EVENTS_URL]: eventsResponse ?? { data: [], error: null },
  });
  return renderAtRoute(
    <WorkloadDetail />,
    "/workload/:namespace/:workloadName",
    "/workload/ns-1/wl-1"
  );
};

describe("WorkloadDetail", () => {
  it("shows the owner reference from metadata", () => {
    renderPage({
      workloadResponse: {
        data: workload({
          metadata: {
            name: "wl-1",
            namespace: "ns-1",
            ownerReferences: [
              { apiVersion: "batch/v1", kind: "Job", name: "job-1", uid: "job-uid-1" },
            ],
          },
        }),
        error: null,
      },
    });

    expect(screen.getByText("API Version: batch/v1")).toBeInTheDocument();
    expect(screen.getByText("Kind: Job")).toBeInTheDocument();
    expect(screen.getByText("Name: job-1")).toBeInTheDocument();
    expect(screen.getByText("UID: job-uid-1")).toBeInTheDocument();
  });

  it("shows a spinner until the workload arrives", () => {
    renderPage({ workloadResponse: { data: null, error: null } });

    expect(screen.getByRole("progressbar")).toBeInTheDocument();
  });

  it("shows the workload error instead of the page", () => {
    renderPage({ workloadResponse: { data: null, error: "workload failed" } });

    expect(screen.getByText("workload failed")).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: /Workload Detail/ })).not.toBeInTheDocument();
  });

  it("renders the queues, priority and pod counts", () => {
    renderPage();

    expect(screen.getByRole("heading", { name: "Workload Detail: ns-1/wl-1" })).toBeInTheDocument();
    expect(screen.getByText("yaml:workload:ns-1/wl-1")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "lq-1" })).toHaveAttribute(
      "href",
      "/local-queue/ns-1/lq-1"
    );
    expect(screen.getByRole("link", { name: "cq-1" })).toHaveAttribute(
      "href",
      "/cluster-queue/cq-1"
    );
    expect(screen.getByText(/^Priority:/).parentElement).toHaveTextContent("Priority: 7");
    expect(screen.getByText(/Pod Sets Count:/).parentElement).toHaveTextContent(
      "Pod Sets Count: 2"
    );
    expect(screen.getByText(/Pod Count:/).parentElement).toHaveTextContent("Pod Count: 5");
  });

  it.each([undefined, "Unknown"])(
    "does not link an unknown cluster queue (%s)",
    (clusterQueueName) => {
      renderPage({ workloadResponse: { data: workload({ clusterQueueName }), error: null } });

      const queueField = screen.getByText(/Queue Name:/).parentElement;
      expect(queueField).toHaveTextContent("lq-1 → Unknown");
      // Only the local queue is a link, the unknown cluster queue is plain text.
      const links = within(queueField).getAllByRole("link");
      expect(links).toHaveLength(1);
      expect(links[0]).toHaveAttribute("href", "/local-queue/ns-1/lq-1");
    }
  );

  it("shows N/A for fields the workload does not have", () => {
    renderPage({ workloadResponse: { data: { metadata: {}, spec: {} }, error: null } });

    expect(screen.getByText(/^Priority:/).parentElement).toHaveTextContent("Priority: N/A");
    expect(screen.getByText(/Pod Sets Count:/).parentElement).toHaveTextContent("N/A");
    expect(screen.getByText("API Version: N/A")).toBeInTheDocument();
  });

  it("explains a finished workload even when its pods are still marked ready and its events expired", () => {
    renderPage({
      workloadResponse: {
        data: workload({
          status: {
            conditions: [
              { type: "PodsReady", status: "True", reason: "Started" },
              { type: "Admitted", status: "True", reason: "Admitted" },
              {
                type: "Finished",
                status: "True",
                reason: "Succeeded",
                message: "Job finished successfully.",
                lastTransitionTime: "2026-01-03T10:20:30Z",
              },
            ],
          },
        }),
        error: null,
      },
    });

    const summary = within(screen.getByRole("region", { name: "Workload status" }));
    expect(summary.getByRole("heading")).toHaveTextContent("Finished · Succeeded");
    expect(summary.getByText("Job finished successfully.")).toBeInTheDocument();
    expect(summary.getByText("Last transition: 2026-01-03@10:20:30 UTC")).toBeInTheDocument();
    expect(screen.getByText(/Older events may have expired/)).toBeInTheDocument();
  });

  it.each([
    [
      [
        {
          type: "QuotaReserved",
          status: "False",
          reason: "WaitingForQuota",
          message: "Waiting for CPU.",
        },
      ],
      "Pending · WaitingForQuota",
      "Waiting for CPU.",
    ],
    [
      [
        { type: "QuotaReserved", status: "True" },
        {
          type: "Admitted",
          status: "False",
          reason: "UnsatisfiedAdmissionChecks",
          message: "Waiting for checks.",
        },
      ],
      "QuotaReserved · UnsatisfiedAdmissionChecks",
      "Waiting for checks.",
    ],
    [
      [
        {
          type: "Evicted",
          status: "True",
          reason: "Preempted",
          message: "Preempted by another workload.",
        },
        { type: "Admitted", status: "False", reason: "NoReservation" },
      ],
      "Evicted · Preempted",
      "Preempted by another workload.",
    ],
  ])("explains the current admission or eviction condition: %s", (conditions, heading, message) => {
    renderPage({ workloadResponse: { data: workload({ status: { conditions } }), error: null } });
    const summary = within(screen.getByRole("region", { name: "Workload status" }));
    expect(summary.getByRole("heading")).toHaveTextContent(heading);
    expect(summary.getByText(message)).toBeInTheDocument();
  });

  it.each([
    [
      [
        { type: "Admitted", status: "True" },
        { type: "QuotaReserved", status: "True" },
      ],
      "Evicted · Preempted",
    ],
    [
      [{ type: "QuotaReserved", status: "False", reason: "WaitingForQuota" }],
      "Pending · WaitingForQuota",
    ],
    [[{ type: "Finished", status: "True", reason: "Succeeded" }], "Finished · Succeeded"],
  ])("explains the current outcome when Evicted remains true (%j)", (other, title) => {
    const conditions = [...other, { type: "Evicted", status: "True", reason: "Preempted" }];
    renderPage({ workloadResponse: { data: workload({ status: { conditions } }) } });
    const summary = within(screen.getByRole("region", { name: "Workload status" }));
    expect(summary.getByRole("heading", { name: title })).toBeVisible();
    if (!title.startsWith("Evicted"))
      expect(summary.getByText(/Previously evicted: Preempted/)).toBeVisible();
  });

  it.each([
    ["PodsReadyTimeout", "PendingEvaluation", "False"],
    ["Deactivated", "Pending", "False"],
    ["Preempted", "PendingEvaluation", "True"],
  ])(
    "shows the eviction once when quota release copies its message (%s, %s, Requeued=%s)",
    (reason, quotaReason, requeued) => {
      const message = "Workload evicted.";
      const conditions = [
        { type: "Evicted", status: "True", reason, message },
        { type: "Requeued", status: requeued, reason, message },
        { type: "QuotaReserved", status: "False", reason: quotaReason, message },
      ];
      renderPage({ workloadResponse: { data: workload({ status: { conditions } }) } });
      const summary = within(screen.getByRole("region", { name: "Workload status" }));
      expect(summary.getByRole("heading", { name: `Evicted · ${reason}` })).toBeVisible();
      expect(summary.getByText(message)).toBeVisible();
      expect(summary.queryByText(/Previously evicted/)).not.toBeInTheDocument();
    }
  );

  it("shows a new quota blocker after requeue even when the legacy reason is still Pending", () => {
    const conditions = [
      { type: "Evicted", status: "True", reason: "PodsReadyTimeout", message: "Pods timed out." },
      { type: "Requeued", status: "True", reason: "BackoffFinished" },
      { type: "QuotaReserved", status: "False", reason: "Pending", message: "Waiting for CPU." },
    ];
    renderPage({ workloadResponse: { data: workload({ status: { conditions } }) } });
    const summary = within(screen.getByRole("region", { name: "Workload status" }));
    expect(summary.getByRole("heading", { name: "Pending" })).toBeVisible();
    expect(summary.getByText("Waiting for CPU.")).toBeVisible();
    expect(
      summary.getByText("Previously evicted: PodsReadyTimeout · Pods timed out.")
    ).toBeVisible();
  });

  it.each([undefined, "NoReservation", "NoReservationUnsatisfiedChecks"])(
    "shows outstanding checks when quota is reserved and Admitted is absent or stale (%s)",
    (reason) => {
      const conditions = [
        {
          type: "QuotaReserved",
          status: "True",
          reason: "QuotaReserved",
          message: "Quota reserved.",
        },
      ];
      if (reason)
        conditions.push({ type: "Admitted", status: "False", reason, message: "No reservation." });
      renderPage({
        workloadResponse: {
          data: workload({
            status: {
              conditions,
              admissionChecks: [
                { name: "provision", state: "Pending" },
                { name: "approval", state: "Ready" },
                { name: "dispatch", state: "Retry" },
              ],
            },
          }),
        },
      });
      const summary = within(screen.getByRole("region", { name: "Workload status" }));
      expect(summary.getByRole("heading")).toHaveTextContent(
        "QuotaReserved · UnsatisfiedAdmissionChecks"
      );
      expect(
        summary.getByText("Admission checks not ready: provision (Pending), dispatch (Retry).")
      ).toBeVisible();
      expect(summary.queryByText("No reservation.")).not.toBeInTheDocument();
    }
  );

  it("shows the reservation when the only admission condition contradicts it and all checks are ready", () => {
    const conditions = [
      {
        type: "QuotaReserved",
        status: "True",
        reason: "QuotaReserved",
        message: "Quota reserved.",
      },
      { type: "Admitted", status: "False", reason: "NoReservation", message: "No reservation." },
    ];
    renderPage({
      workloadResponse: {
        data: workload({
          status: { conditions, admissionChecks: [{ name: "dispatch", state: "Ready" }] },
        }),
      },
    });
    const summary = within(screen.getByRole("region", { name: "Workload status" }));
    expect(summary.getByRole("heading", { name: "QuotaReserved" })).toBeVisible();
    expect(summary.getByText("Quota reserved.")).toBeVisible();
  });

  it("keeps recorded evictions visible after readmission and completion, without retained events", () => {
    renderPage({
      workloadResponse: {
        data: workload({
          status: {
            conditions: [
              { type: "Finished", status: "True", reason: "Succeeded" },
              { type: "Evicted", status: "False", reason: "QuotaReserved" },
            ],
            requeueState: { count: 2 },
            schedulingStats: {
              evictions: [
                { reason: "Preempted", underlyingCause: "", count: 1 },
                { reason: "PodsReadyTimeout", underlyingCause: "WaitForStart", count: 10 },
                { reason: "PodsReadyTimeout", underlyingCause: "WaitForRecovery", count: 2 },
              ],
            },
          },
        }),
      },
    });
    expect(screen.getByRole("heading", { name: "Finished · Succeeded" })).toBeInTheDocument();
    const history = within(screen.getByRole("region", { name: "Recorded evictions" }));
    expect(history.getByRole("heading")).toHaveTextContent("13 recorded evictions");
    const rows = history.getAllByRole("listitem");
    expect(rows[0]).toHaveTextContent(
      "10 × PodsReadyTimeout / WaitForStart — Not all pods became ready before the startup timeout."
    );
    expect(rows[1]).toHaveTextContent("2 × PodsReadyTimeout / WaitForRecovery");
    expect(rows[2]).toHaveTextContent(/^1 × Preempted$/);
    expect(screen.getByText(/No Kubernetes events are currently available/)).toBeInTheDocument();
  });

  it("does not infer eviction counts from requeues when the statistics are absent", () => {
    renderPage({
      workloadResponse: { data: workload({ status: { requeueState: { count: 10 } } }) },
    });
    expect(screen.queryByRole("region", { name: "Recorded evictions" })).not.toBeInTheDocument();
  });

  it("identifies a summary condition from an earlier workload generation", () => {
    renderPage({
      workloadResponse: {
        data: workload({
          metadata: { generation: 2 },
          status: { conditions: [{ type: "Admitted", status: "True", observedGeneration: 1 }] },
        }),
        error: null,
      },
    });
    expect(
      screen.getByText("Reported for generation 1; current generation is 2.")
    ).toBeInTheDocument();
  });

  it("pairs each reserved quantity with its flavor and matches requested counts by pod set name", () => {
    renderPage({
      workloadResponse: {
        data: workload({
          spec: {
            podSets: [
              { name: "head", count: 1 },
              { name: "workers", count: 5 },
            ],
          },
          status: {
            admission: {
              clusterQueue: "training",
              podSetAssignments: [
                {
                  name: "workers",
                  count: 2,
                  resourceUsage: { cpu: "3", "nvidia.com/gpu": "2" },
                  flavors: { "nvidia.com/gpu": "accelerated", cpu: "standard" },
                },
                { name: "head", resourceUsage: { cpu: "1200m" } },
              ],
            },
          },
        }),
        error: null,
      },
    });

    expect(screen.getByRole("link", { name: "training" })).toHaveAttribute(
      "href",
      "/cluster-queue/training"
    );
    const table = within(screen.getByRole("table", { name: "Quota at admission by pod set" }));
    const workers = within(table.getByRole("row", { name: /^workers/ }));
    expect(
      workers
        .getAllByRole("cell")
        .slice(0, 2)
        .map((cell) => cell.textContent)
    ).toEqual(["5", "2"]);
    expect(workers.getByRole("link", { name: "standard" }).parentElement).toHaveTextContent(
      "cpu: 3 · standard"
    );
    expect(workers.getByRole("link", { name: "accelerated" }).parentElement).toHaveTextContent(
      "nvidia.com/gpu: 2 · accelerated"
    );
    const head = within(table.getByRole("row", { name: /^head/ }));
    expect(head.getAllByRole("cell").map((cell) => cell.textContent)).toEqual([
      "1",
      "1",
      "cpu: 1200m",
    ]);
  });

  it("explains when quota and events are absent", () => {
    renderPage();

    expect(screen.getByText("No quota reservation is recorded.")).toBeInTheDocument();
    expect(screen.getByText(/No Kubernetes events are currently available/)).toBeInTheDocument();
    expect(screen.queryByRole("table")).not.toBeInTheDocument();
  });

  it("waits for the first event list before reporting that events are absent", () => {
    renderPage({ eventsResponse: { data: null, error: null } });

    expect(screen.getByRole("status")).toHaveTextContent("Loading events");
    expect(screen.queryByText(/Older events may have expired/)).not.toBeInTheDocument();
  });

  it("renders events newest first with a UTC timestamp", () => {
    renderPage({
      eventsResponse: {
        data: [
          event("old", { firstTimestamp: "2026-01-01T00:00:00Z" }),
          event("new", {
            firstTimestamp: "2026-01-03T10:20:30Z",
            type: "Warning",
            reason: "Evicted",
          }),
        ],
        error: null,
      },
    });

    const rows = screen.getAllByRole("row").slice(1);
    expect(
      rows.map((row) =>
        within(row)
          .getAllByRole("cell")
          .map((cell) => cell.textContent)
      )
    ).toEqual([
      ["2026-01-03@10:20:30 UTC", "Warning", "Evicted", "message new"],
      ["2026-01-01@00:00:00 UTC", "Normal", "Admitted", "message old"],
    ]);
  });

  it("shows an events error without hiding the workload", () => {
    renderPage({ eventsResponse: { data: null, error: "events failed" } });

    expect(screen.getByText("events failed")).toBeInTheDocument();
    expect(screen.queryByText(/Older events may have expired/)).not.toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "Workload Detail: ns-1/wl-1" })).toBeInTheDocument();
    expect(screen.queryByRole("table")).not.toBeInTheDocument();
  });

  it("ignores event data that is not a list and keeps the events shown before", () => {
    // A new element per render: rerendering the identical element object would
    // let React skip the update and the second response would never be seen.
    const page = () => (
      <MemoryRouter initialEntries={["/workload/ns-1/wl-1"]}>
        <Routes>
          <Route path="/workload/:namespace/:workloadName" element={<WorkloadDetail />} />
        </Routes>
      </MemoryRouter>
    );
    const workloadResponse = { data: workload(), error: null };
    mockWebSocket({
      [WORKLOAD_URL]: workloadResponse,
      [EVENTS_URL]: { data: [event("kept")], error: null },
    });
    const { rerender } = render(page());
    expect(screen.getByText("message kept")).toBeInTheDocument();

    mockWebSocket({
      [WORKLOAD_URL]: workloadResponse,
      [EVENTS_URL]: { data: { not: "a list" }, error: null },
    });
    rerender(page());

    expect(screen.getByText("message kept")).toBeInTheDocument();
    expect(screen.getAllByRole("row")).toHaveLength(2);
  });
});
