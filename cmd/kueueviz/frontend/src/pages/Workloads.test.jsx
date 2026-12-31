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
import { cleanup, fireEvent, screen, within } from "@testing-library/react";
import { useState } from "react";
import { MemoryRouter } from "react-router-dom";
import Workloads from "./Workloads";
import useWebSocket from "../hooks/useWebSocket";
import { mockWebSocket, renderWithRouter } from "../testing/helpers";

vi.mock("../hooks/useWebSocket", () => ({
  default: vi.fn(),
}));

// ViewYamlButton needs an AuthProvider and is not under test here.
vi.mock("../components/ViewYamlButton", () => ({
  default: ({ resourceType, resourceName, namespace }) => (
    <span>{`yaml:${resourceType}:${namespace}/${resourceName}`}</span>
  ),
}));

afterEach(cleanup);

const namespaceList = { data: { namespaces: ["ns-1", "ns-2"] }, error: null };

const wl = (namespace, name, extra = {}) => ({
  metadata: { namespace, name },
  spec: { queueName: "lq", priority: 10, podSets: [{ count: 2 }, { count: 3 }] },
  status: {},
  ...extra,
});

const renderPage = (workloads, extra = {}) => {
  mockWebSocket({
    "/ws/namespaces": namespaceList,
    "/ws/workloads": workloads,
    ...extra,
  });
  return renderWithRouter(<Workloads />);
};

describe("Workloads", () => {
  it("shows the owner reference from metadata in a tooltip", async () => {
    renderPage({
      data: {
        workloads: {
          items: [
            wl("ns-1", "wl-1", {
              metadata: {
                name: "wl-1",
                namespace: "ns-1",
                ownerReferences: [
                  { apiVersion: "batch/v1", kind: "Job", name: "job-1", uid: "job-uid-1" },
                ],
              },
            }),
          ],
        },
      },
      error: null,
    });
    fireEvent.mouseOver(screen.getByText("wl-1"));

    expect(await screen.findByText("Owner Reference: job-uid-1")).toBeInTheDocument();
    expect(screen.getByText("API Version: batch/v1")).toBeInTheDocument();
    expect(screen.getByText("Kind: Job")).toBeInTheDocument();
    expect(screen.getByText("Name: job-1")).toBeInTheDocument();
  });

  it("shows a spinner until the first message arrives", () => {
    renderPage({ data: null, error: null });

    expect(screen.getByRole("progressbar")).toBeInTheDocument();
  });

  it.each([
    ["workloads", { data: null, error: "workloads failed" }, undefined, "workloads failed"],
    [
      "namespaces",
      { data: null, error: null },
      { "/ws/namespaces": { data: null, error: "ns failed" } },
      "ns failed",
    ],
  ])("shows the %s error but keeps the filter", (_, workloads, extra, message) => {
    renderPage(workloads, extra);

    expect(screen.getByText(message)).toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: /Filter by namespace/i })).toBeInTheDocument();
  });

  it("shows an empty message for all namespaces", () => {
    renderPage({ data: { workloads: { items: [] } }, error: null });

    expect(screen.getByText("No workloads found in any namespace.")).toBeInTheDocument();
  });

  it("renders the details of a workload", () => {
    renderPage({
      data: {
        workloads: {
          items: [
            wl("ns-1", "wl-1", {
              status: { conditions: [{ type: "Admitted", status: "True" }] },
            }),
          ],
        },
      },
      error: null,
    });

    const row = screen.getByRole("link", { name: "wl-1" }).closest("tr");
    expect(screen.getByRole("link", { name: "wl-1" })).toHaveAttribute(
      "href",
      "/workload/ns-1/wl-1"
    );
    expect(within(row).getByRole("link", { name: "lq" })).toHaveAttribute(
      "href",
      "/local-queue/ns-1/lq"
    );
    ["Admitted", "10"].forEach((text) => expect(within(row).getByText(text)).toBeInTheDocument());
    expect(within(row).getByText("yaml:workload:ns-1/wl-1")).toBeInTheDocument();
  });

  it('shows "No" and "N/A" for a workload that was not preempted', () => {
    renderPage({ data: { workloads: { items: [wl("ns-1", "wl-1")] } }, error: null });

    const row = screen.getByRole("link", { name: "wl-1" }).closest("tr");
    expect(within(row).getByText("No")).toBeInTheDocument();
    expect(within(row).getByText("N/A")).toBeInTheDocument();
    expect(within(row).getByText("Pending")).toBeInTheDocument();
  });

  it.each([
    [
      "preempted",
      { type: "Preempted", status: "True", reason: "InClusterQueue" },
      "Yes",
      "InClusterQueue",
    ],
    [
      "readmitted after preemption",
      { type: "Preempted", status: "False", reason: "QuotaReserved" },
      "No",
      "N/A",
    ],
  ])("shows the preemption of a %s workload", (_, condition, preempted, reason) => {
    renderPage({
      data: { workloads: { items: [wl("ns-1", "wl-1", { status: { conditions: [condition] } })] } },
      error: null,
    });

    const row = screen.getByRole("link", { name: "wl-1" }).closest("tr");
    expect(within(row).getByText(preempted)).toBeInTheDocument();
    expect(within(row).getByText(reason)).toBeInTheDocument();
  });

  it("puts recent pending workloads ahead of older admissions across namespaces", () => {
    const first = wl("ns-1", "a");
    first.metadata.creationTimestamp = "2026-02-01T10:00:00Z";
    first.status.conditions = [
      { type: "Admitted", status: "True", lastTransitionTime: "2026-02-01T10:05:00Z" },
    ];
    const newest = wl("ns-2", "z");
    newest.metadata.creationTimestamp = "2026-02-02T10:00:00Z";
    newest.status.conditions = [
      { type: "Admitted", status: "False", lastTransitionTime: "2026-02-02T10:05:00Z" },
    ];
    renderPage({ data: { workloads: { items: [first, newest] } }, error: null });
    const links = screen.getAllByRole("link", { name: /^[az]$/ });
    expect(links.map((link) => link.textContent)).toEqual(["z", "a"]);
    expect(links[0].closest("tr").querySelectorAll("time")).toHaveLength(1);
    expect(links[1].closest("tr").querySelectorAll("time")[1]).toHaveAttribute(
      "datetime",
      "2026-02-01T10:05:00.000Z"
    );
  });

  it("combines owner search with status and resets an empty selection", () => {
    const owned = wl("ns-1", "workload-a");
    owned.metadata.ownerReferences = [{ kind: "RayJob", name: "training" }];
    renderPage({ data: { workloads: { items: [owned, wl("ns-2", "unrelated")] } }, error: null });
    fireEvent.change(screen.getByRole("searchbox"), { target: { value: "RAYJOB/TRAIN" } });
    fireEvent.click(screen.getByRole("button", { name: "Search" }));
    expect(screen.getByRole("link", { name: "workload-a" })).toBeVisible();
    expect(screen.queryByRole("link", { name: "unrelated" })).not.toBeInTheDocument();
    fireEvent.mouseDown(screen.getByRole("combobox", { name: /^Status/ }));
    fireEvent.click(screen.getByRole("option", { name: "Admitted" }));
    expect(screen.getByText("No workloads match these filters.")).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Clear filters" }));
    expect(screen.getByRole("link", { name: "unrelated" })).toBeVisible();
  });

  it("offers every namespace and requests the selected one", () => {
    renderPage({ data: { workloads: { items: [wl("ns-1", "a")] } }, error: null });

    fireEvent.mouseDown(screen.getByRole("combobox", { name: /Filter by namespace/i }));
    expect(screen.getAllByRole("option").map((option) => option.textContent)).toEqual([
      "All namespaces",
      "ns-1",
      "ns-2",
    ]);
    fireEvent.click(screen.getByRole("option", { name: "ns-2" }));

    expect(vi.mocked(useWebSocket)).toHaveBeenLastCalledWith("/ws/workloads?namespace=ns-2");
  });

  it.each([
    ["lq", true],
    ["other", false],
  ])(
    "waits for the new namespace before validating its local queue (%s)",
    (destinationQueue, keep) => {
      const responses = {
        "/ws/namespaces": namespaceList.data,
        "/ws/workloads": { workloads: { items: [wl("ns-1", "source")] } },
      };
      // The hook retains the last response until the new socket receives a message.
      vi.mocked(useWebSocket).mockImplementation(function useRetainedResponse(url) {
        const [previous, setPrevious] = useState(null);
        const data = responses[url] ?? previous;
        if (data !== previous) setPrevious(data);
        return { data, error: null };
      });
      const { rerender } = renderWithRouter(<Workloads />);
      fireEvent.mouseDown(screen.getByRole("combobox", { name: "Local queue" }));
      fireEvent.click(screen.getByRole("option", { name: "lq" }));
      fireEvent.mouseDown(screen.getByRole("combobox", { name: "Filter by namespace" }));
      fireEvent.click(screen.getByRole("option", { name: "ns-2" }));

      expect(screen.getByRole("progressbar")).toBeVisible();
      expect(screen.queryByText(/No workloads/)).not.toBeInTheDocument();
      responses["/ws/workloads?namespace=ns-2"] = {
        workloads: {
          items: [wl("ns-2", "destination", { spec: { queueName: destinationQueue } })],
        },
      };
      rerender(
        <MemoryRouter>
          <Workloads />
        </MemoryRouter>
      );
      expect(screen.getByRole("link", { name: "destination" })).toBeVisible();
      expect(screen.getByRole("combobox", { name: "Local queue" })).toHaveTextContent(
        keep ? "lq" : "All"
      );
    }
  );

  it("names the namespace in the empty message of a filtered view", () => {
    renderPage(
      { data: { workloads: { items: [wl("ns-1", "a")] } }, error: null },
      { "/ws/workloads?namespace=ns-2": { data: { workloads: { items: [] } }, error: null } }
    );

    fireEvent.mouseDown(screen.getByRole("combobox", { name: /Filter by namespace/i }));
    fireEvent.click(screen.getByRole("option", { name: "ns-2" }));

    expect(screen.getByText(/No workloads found in namespace "ns-2"/)).toBeInTheDocument();
  });
});
