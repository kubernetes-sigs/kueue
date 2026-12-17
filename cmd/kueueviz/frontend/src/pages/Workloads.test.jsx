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
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import Workloads from "./Workloads";
import * as useWebSocketModule from "../hooks/useWebSocket";
import { mockWebSocket, renderWithRouter } from "../testing/helpers";

vi.mock("../hooks/useWebSocket", () => ({
  default: vi.fn(),
}));

// ViewYamlButton needs an AuthProvider and is not under test here.
vi.mock("../components/ViewYamlButton", () => ({
  default: () => null,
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

describe("Workloads owner reference tooltip", () => {
  it("shows the owner reference from metadata", async () => {
    // Return the same objects on every render, as the real hook does.
    const namespaces = { data: { namespaces: ["ns-1"] }, error: null };
    const workloads = {
      data: {
        workloads: {
          items: [
            {
              metadata: {
                name: "wl-1",
                namespace: "ns-1",
                ownerReferences: [
                  { apiVersion: "batch/v1", kind: "Job", name: "job-1", uid: "job-uid-1" },
                ],
              },
              spec: { queueName: "lq-1", podSets: [{ count: 1 }] },
              status: {},
            },
          ],
        },
      },
      error: null,
    };
    vi.mocked(useWebSocketModule.default).mockImplementation((url) =>
      url === "/ws/namespaces" ? namespaces : workloads
    );

    render(
      <MemoryRouter>
        <Workloads />
      </MemoryRouter>
    );
    fireEvent.mouseOver(screen.getByText("wl-1"));

    expect(await screen.findByText("Owner Reference: job-uid-1")).toBeInTheDocument();
    expect(screen.getByText("API Version: batch/v1")).toBeInTheDocument();
    expect(screen.getByText("Kind: Job")).toBeInTheDocument();
    expect(screen.getByText("Name: job-1")).toBeInTheDocument();
  });
});

describe("Workloads", () => {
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
});
